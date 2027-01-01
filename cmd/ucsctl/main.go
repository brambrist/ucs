package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"feanor/ucs/internal/appconfig"
	"feanor/ucs/internal/buildinfo"
	"feanor/ucs/internal/httpclient"
	"feanor/ucs/internal/logging"
	"feanor/ucs/internal/storagecli"
	"feanor/ucs/source"
)

const usage = `Usage:
  ucsctl --version
  ucsctl schema apply|check [--database NAME]
  ucsctl upload FILE (--create | --if-match '"r12"')
  ucsctl download APP [--revision N] [--out FILE]
  ucsctl backup [--out FILE]
  ucsctl restore --from FILE

Schema commands use UCS_SCHEMA_MONGO_URI. HTTP commands use --admin-url
or UCS_ADMIN_URL and the operation credential (UCS_ADMIN_TOKEN,
UCS_BACKUP_TOKEN, or UCS_RESTORE_TOKEN). Commands accept --config FILE.
Download writes YAML to stdout unless --out selects a file.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger := logging.New(os.Stderr, "ucsctl", slog.LevelInfo)
	if err := run(ctx, os.Args[1:], os.Stdout, logger); err != nil {
		logger.Error("command failed", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout io.Writer, logger *slog.Logger) error {
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-version") {
		return buildinfo.Print(stdout, "ucsctl")
	}
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		_, err := io.WriteString(stdout, usage)
		return err
	}
	if len(args) == 0 {
		return errors.New("expected a command; see ucsctl --help")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if args[0] == "backup" || args[0] == "restore" {
		return runArchive(ctx, args[0], args[1:], stdout, logger)
	}
	config := registerAdminFlags(flags)
	switch args[0] {
	case "schema":
		err := storagecli.Run(ctx, args[1:], logger, false, flags)
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	case "upload":
		create := flags.Bool("create", false, "create a missing application")
		match := flags.String("if-match", "", "expected source revision ETag")
		path, err := parseOperand(flags, args[1:])
		if errors.Is(err, flag.ErrHelp) {
			_, err = io.WriteString(stdout, usage)
			return err
		}
		if err != nil {
			return err
		}
		settings, err := appconfig.Resolve(flags, *config, "ucsctl.yaml", "UCS_ADMIN_URL", "UCS_ADMIN_TOKEN")
		if err != nil {
			return err
		}
		if *create == flagProvided(flags, "if-match") {
			return errors.New("supply exactly one of --create or --if-match")
		}
		if !*create && !validETag(*match) {
			return errors.New("--if-match requires a quoted revision ETag")
		}
		body, err := readUpload(path)
		if err != nil {
			return err
		}
		src, err := source.Parse(body, 0)
		if err != nil || !validApplication(src.Application()) {
			return errors.New("upload requires valid UCS source YAML")
		}
		client, err := newAdminClient(settings, "UCS_ADMIN_TOKEN", 15*time.Second, logger)
		if err != nil {
			return err
		}
		startupOptions := settings.Options()
		startupOptions["file"] = appconfig.Option{Value: path, Source: "linearg"}
		startupOptions.Log(logger, "upload")
		target := client.base.JoinPath("admin", "v1", "applications")
		method, header, value, status := http.MethodPost, "If-None-Match", "*", http.StatusCreated
		if !*create {
			target = target.JoinPath(url.PathEscape(src.Application()))
			method, header, value, status = http.MethodPut, "If-Match", *match, http.StatusNoContent
		}
		resp, err := client.request(ctx, method, target, header, value, "application/yaml", body)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != status {
			return responseError(resp.StatusCode)
		}
		etag, err := responseETag(resp)
		if err != nil {
			return err
		}
		logger.Info("source uploaded", "etag", etag)
		return nil
	case "download":
		revision := flags.Int64("revision", 0, "retained revision number")
		output := flags.String("out", "-", "destination file (default stdout)")
		application, err := parseOperand(flags, args[1:])
		if errors.Is(err, flag.ErrHelp) {
			_, err = io.WriteString(stdout, usage)
			return err
		}
		if err != nil {
			return err
		}
		settings, err := appconfig.Resolve(flags, *config, "ucsctl.yaml", "UCS_ADMIN_URL", "UCS_ADMIN_TOKEN")
		if err != nil {
			return err
		}
		if !validApplication(application) || *output == "" {
			return errors.New("download requires a valid application and output")
		}
		if *revision < 0 || (*revision == 0 && flagProvided(flags, "revision")) {
			return errors.New("--revision must be positive")
		}
		client, err := newAdminClient(settings, "UCS_ADMIN_TOKEN", 15*time.Second, logger)
		if err != nil {
			return err
		}
		startupOptions := settings.Options()
		startupOptions["application"] = appconfig.Option{Value: application, Source: "linearg"}
		startupOptions.Log(logger, "download")
		target := client.base.JoinPath("admin", "v1", "applications", url.PathEscape(application))
		if *revision > 0 {
			target = target.JoinPath("versions", strconv.FormatInt(*revision, 10))
		}
		resp, err := client.request(ctx, http.MethodGet, target, "", "", "", nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return responseError(resp.StatusCode)
		}
		contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil || contentType != "application/yaml" {
			if contentType == "application/json" && *revision > 0 {
				return errors.New("retained revision is a tombstone with no source YAML")
			}
			return errors.New("server did not return source YAML")
		}
		etag, err := responseETag(resp)
		if err != nil {
			return err
		}
		if *revision > 0 && etag != `"r`+strconv.FormatInt(*revision, 10)+`"` {
			return errors.New("server returned a different revision")
		}
		body, err := readSource(resp.Body)
		if err != nil {
			return err
		}
		src, err := source.Parse(body, 0)
		if err != nil || src.Application() != application {
			return errors.New("server returned invalid source for the application")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := writeDownload(*output, stdout, body); err != nil {
			return fmt.Errorf("write download: %w", err)
		}
		logger.Info("source downloaded", "etag", etag)
		return nil
	default:
		return errors.New("unknown command; see ucsctl --help")
	}
}

// Parse flags on each side of the single operand.
func parseOperand(flags *flag.FlagSet, args []string) (string, error) {
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return "", err
		}
		return "", errors.New("invalid flags; see ucsctl --help")
	}
	rest := flags.Args()
	if len(rest) == 0 {
		return "", errors.New("expected one argument; see ucsctl --help")
	}
	if err := flags.Parse(rest[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return "", err
		}
		return "", errors.New("invalid flags; see ucsctl --help")
	}
	if flags.NArg() != 0 {
		return "", errors.New("expected one argument; see ucsctl --help")
	}
	return rest[0], nil
}

func flagProvided(flags *flag.FlagSet, name string) bool {
	provided := false
	flags.Visit(func(f *flag.Flag) {
		provided = provided || f.Name == name
	})
	return provided
}

func validApplication(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.Contains(name, "/")
}

type adminClient struct {
	base  *url.URL
	token string
	http  *http.Client
}

func registerAdminFlags(flags *flag.FlagSet) *string {
	flags.Bool("admin-tls-skip-verify", false, "skip administrative HTTPS certificate verification for tests")
	flags.String("admin-url", "", "administrative HTTPS endpoint (default UCS_ADMIN_URL)")
	return appconfig.ConfigFlag(flags)
}

func newAdminClient(settings *appconfig.Settings, tokenEnv string, timeout time.Duration, logger *slog.Logger) (*adminClient, error) {
	address := settings.Value("admin-url")
	if address == "" {
		address = settings.Env("UCS_ADMIN_URL")
	}
	base, err := url.Parse(address)
	if err != nil || base.Hostname() == "" || base.User != nil || base.ForceQuery ||
		base.RawQuery != "" || base.Fragment != "" ||
		(base.Scheme != "https" && !(base.Scheme == "http" && net.ParseIP(base.Hostname()).IsLoopback())) {
		return nil, errors.New("UCS_ADMIN_URL must be an HTTPS or numeric loopback HTTP URL")
	}
	token := settings.Env(tokenEnv)
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return nil, fmt.Errorf("set %s to the operator bearer credential", tokenEnv)
	}
	skipTLS := settings.Value("admin-tls-skip-verify") == "true"
	client, err := httpclient.New(timeout, skipTLS)
	if err != nil {
		return nil, err
	}
	if skipTLS {
		logger.Warn("administrative HTTPS certificate verification disabled")
	}
	return &adminClient{base: base, token: token, http: client}, nil
}

func (c *adminClient) request(ctx context.Context, method string, target *url.URL, header, value, contentType string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("could not construct administration request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if header != "" {
		req.Header.Set(header, value)
	}
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("administration request failed")
	}
	return resp, nil
}

func responseError(status int) error {
	if status == http.StatusPreconditionFailed {
		return errors.New("revision precondition failed (HTTP 412)")
	}
	return fmt.Errorf("administration API returned HTTP %d", status)
}

func responseETag(resp *http.Response) (string, error) {
	tags := resp.Header.Values("ETag")
	if len(tags) != 1 || !validETag(tags[0]) {
		return "", errors.New("server returned an invalid source ETag")
	}
	return tags[0], nil
}

func validETag(tag string) bool {
	if len(tag) < len(`"r1"`) {
		return false
	}
	revision, err := strconv.ParseInt(tag[2:len(tag)-1], 10, 64)
	return err == nil && revision > 0 && tag == `"r`+strconv.FormatInt(revision, 10)+`"`
}

func readUpload(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open upload: %w", err)
	}
	defer file.Close()
	return readSource(file)
}

func readSource(reader io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(reader, source.MaxSourceBytes+1))
	if err != nil {
		return nil, errors.New("could not read source YAML")
	}
	if len(body) > source.MaxSourceBytes {
		return nil, errors.New("source exceeds 16 MiB")
	}
	return body, nil
}

func writeDownload(path string, stdout io.Writer, data []byte) error {
	if path == "-" {
		n, err := stdout.Write(data)
		if err == nil && n != len(data) {
			return io.ErrShortWrite
		}
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".ucs-download-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
