// Package cli implements the ucsctl commands: uploading and downloading
// application source, and backing up or restoring the MongoDB namespace through
// the UCS administration API. Run is the entry point; the ucsctl command only
// adds process concerns such as signal handling and the exit code.
//
// Diagnostics are plain text on stderr; data, usage and the version go to
// stdout, so that a download or a backup can be piped.
package cli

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
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/brambrist/ucs/internal/appconfig"
	"github.com/brambrist/ucs/internal/buildinfo"
	"github.com/brambrist/ucs/internal/httpclient"
	"github.com/brambrist/ucs/internal/storagecli"
	"github.com/brambrist/ucs/source"
)

// Request budgets. Source operations exchange at most one source document;
// archives are larger and wait for a namespace-wide transaction.
const (
	requestTimeout        = 15 * time.Second
	archiveRequestTimeout = time.Minute
)

// maxErrorDetailBytes bounds the response-body snippet that an error carries.
const maxErrorDetailBytes = 200

const usage = `Usage:
  ucsctl schema apply|check [flags]
  ucsctl upload FILE (--create | --if-match '"r12"')
  ucsctl download APP [--revision N] [--out FILE]
  ucsctl backup [--out FILE]
  ucsctl restore --from FILE

Schema commands use UCS_SCHEMA_MONGO_URI. For HTTP commands, set
UCS_ADMIN_URL or --admin-url and the operation credential: UCS_ADMIN_TOKEN,
UCS_BACKUP_TOKEN, or UCS_RESTORE_TOKEN.
Upload reads stdin for FILE - and restore for --from -. Download and backup
write to stdout unless --out selects a file.
Run "ucsctl COMMAND --help" for the flags of one command.
`

// Streams are the standard streams of one invocation. Stdin supplies "upload
// -" and "restore --from -"; stdout receives data, usage and the version;
// stderr receives diagnostics as plain text.
type Streams struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// errHelp reports that a help request was answered and nothing else is to do.
var errHelp = errors.New("help requested")

// Run dispatches the ucsctl command line. args excludes the program name and
// getenv resolves the process environment. Run returns nil on success and
// whenever it prints help or the version, and an error for every failure; the
// caller decides the exit code.
func Run(ctx context.Context, args []string, getenv func(string) string, std Streams) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		_, err := io.WriteString(std.Stdout, usage)
		return err
	}

	if len(args) == 1 && args[0] == "--version" {
		_, err := fmt.Fprintf(std.Stdout, "%s\n", buildinfo.Describe("ucsctl"))
		return err
	}

	if len(args) == 0 {
		return errors.New("expected a command; see ucsctl --help")
	}

	command := &command{name: args[0], getenv: getenv, streams: std}

	var err error

	switch command.name {
	case "schema":
		err = storagecli.Run(ctx, args[1:], getenv, command.logger(), flag.NewFlagSet("schema", flag.ContinueOnError), command.flags(), command.parse, false)
	case "upload":
		err = command.upload(ctx, args[1:])
	case "download":
		err = command.download(ctx, args[1:])
	case "backup", "restore":
		err = command.archive(ctx, args[1:])
	default:
		return fmt.Errorf("unknown command %q; see ucsctl --help", command.name)
	}

	if errors.Is(err, errHelp) {
		return nil
	}

	return err
}

// command is one ucsctl command with its environment and streams.
type command struct {
	name    string
	getenv  func(string) string
	streams Streams
}

// flags creates the command's flag set, with its output routed by parse.
func (c *command) flags() *flag.FlagSet {
	flags := flag.NewFlagSet(c.name, flag.ContinueOnError)
	appconfig.ConfigFlag(flags)
	flags.String("admin-url", "", "administrative endpoint (default UCS_ADMIN_URL)")
	flags.Bool("admin-tls-skip-verify", false, "skip administrative HTTPS certificate verification for tests")

	return flags
}

// parse parses args with flags and routes what the flag package prints: help,
// the flag descriptions, go to stdout after the usage, and answer errHelp; an
// error goes with its usage to stderr and is returned with its real message.
func (c *command) parse(flags *flag.FlagSet, args []string) error {
	var output bytes.Buffer
	flags.SetOutput(&output)

	err := flags.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		if _, err = io.WriteString(c.streams.Stdout, usage+"\n"+output.String()); err != nil {
			return fmt.Errorf("print usage: %w", err)
		}

		return errHelp
	case err != nil:
		if _, writeErr := output.WriteTo(c.streams.Stderr); writeErr != nil {
			return errors.Join(err, writeErr)
		}

		return fmt.Errorf("%s: %w", c.name, err)
	}

	return nil
}

// parseOperand parses the flags on each side of the single operand and
// returns it.
func (c *command) parseOperand(flags *flag.FlagSet, args []string) (string, error) {
	if err := c.parse(flags, args); err != nil {
		return "", err
	}

	rest := flags.Args()
	if len(rest) == 0 {
		return "", errors.New("expected one argument; see ucsctl --help")
	}

	if err := c.parse(flags, rest[1:]); err != nil {
		return "", err
	}

	if flags.NArg() != 0 {
		return "", errors.New("expected one argument; see ucsctl --help")
	}

	return rest[0], nil
}

// report writes one diagnostic line to stderr. A failed write is dropped: the
// diagnostic is not the command's result and stderr has nowhere to report it.
func (c *command) report(format string, args ...any) {
	_, _ = fmt.Fprintf(c.streams.Stderr, "ucsctl: "+format+"\n", args...)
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

func (c *command) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(c.streams.Stderr, nil))
}

func (c *command) resolve(flags *flag.FlagSet, credential string) error {
	shared := flag.NewFlagSet("schema", flag.ContinueOnError)
	storagecli.RegisterFlags(shared)

	opts, err := appconfig.Resolve(flags, shared, "ucsctl.yaml")
	if err != nil {
		return err
	}

	opts.Credentials(c.getenv, "UCS_ADMIN_URL", credential)
	opts.Log(c.logger(), c.name)

	return nil
}

func (c *command) upload(ctx context.Context, args []string) error {
	flags := c.flags()
	create := flags.Bool("create", false, "create a missing application")
	match := flags.String("if-match", "", "expected source revision ETag")

	path, err := c.parseOperand(flags, args)
	if err != nil {
		return err
	}

	if err := c.resolve(flags, "UCS_ADMIN_TOKEN"); err != nil {
		return err
	}

	if *create == flagProvided(flags, "if-match") {
		return errors.New("supply exactly one of --create or --if-match")
	}

	if !*create && !validETag(*match) {
		return errors.New("--if-match requires a quoted revision ETag")
	}

	body, err := readUpload(path, c.streams.Stdin)
	if err != nil {
		return err
	}
	// Parse validates the whole source, the application name included.
	src, err := source.Parse(body, 0)
	if err != nil {
		return fmt.Errorf("upload requires valid UCS source YAML: %w", err)
	}

	client, err := c.newAdminClient(flags, "UCS_ADMIN_TOKEN", requestTimeout)
	if err != nil {
		return err
	}

	publish := adminRequest{
		method: http.MethodPost, target: client.base.JoinPath("admin", "v1", "applications"),
		preconditionHeader: "If-None-Match", precondition: "*", contentType: "application/yaml", body: body,
	}
	status := http.StatusCreated

	if !*create {
		publish.method, publish.preconditionHeader, publish.precondition = http.MethodPut, "If-Match", *match
		publish.target = publish.target.JoinPath(url.PathEscape(src.Application()))
		status = http.StatusNoContent
	}

	resp, err := client.do(ctx, publish)
	if err != nil {
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != status {
		return client.responseError(resp)
	}

	etag, err := responseETag(resp)
	if err != nil {
		return err
	}

	c.report("uploaded %s at %s", src.Application(), etag)

	return nil
}

func (c *command) download(ctx context.Context, args []string) error {
	flags := c.flags()
	revision := flags.Int64("revision", 0, "retained revision number")
	output := flags.String("out", "-", "destination file, or - for stdout")

	application, err := c.parseOperand(flags, args)
	if err != nil {
		return err
	}

	if err := c.resolve(flags, "UCS_ADMIN_TOKEN"); err != nil {
		return err
	}

	if !validApplication(application) || *output == "" {
		return errors.New("download requires a valid application and output")
	}

	if *revision < 0 || (*revision == 0 && flagProvided(flags, "revision")) {
		return errors.New("--revision must be positive")
	}

	client, err := c.newAdminClient(flags, "UCS_ADMIN_TOKEN", requestTimeout)
	if err != nil {
		return err
	}

	target := client.base.JoinPath("admin", "v1", "applications", url.PathEscape(application))
	if *revision > 0 {
		target = target.JoinPath("versions", url.PathEscape(strconv.FormatInt(*revision, 10)))
	}

	resp, err := client.do(ctx, adminRequest{method: http.MethodGet, target: target})
	if err != nil {
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return client.responseError(resp)
	}

	body, etag, err := downloadedSource(resp, application, *revision)
	if err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if err := writeDownload(*output, c.streams.Stdout, body); err != nil {
		return fmt.Errorf("write download: %w", err)
	}

	c.report("downloaded %s at %s", application, etag)

	return nil
}

// downloadedSource checks what the server returned, the content type, the ETag
// of the requested revision and the source itself, and returns the source with
// its ETag.
func downloadedSource(resp *http.Response, application string, revision int64) ([]byte, string, error) {
	contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || contentType != "application/yaml" {
		if contentType == "application/json" && revision > 0 {
			return nil, "", errors.New("retained revision is a tombstone with no source YAML")
		}

		return nil, "", errors.New("server did not return source YAML")
	}

	etag, err := responseETag(resp)
	if err != nil {
		return nil, "", err
	}

	if revision > 0 && etag != `"r`+strconv.FormatInt(revision, 10)+`"` {
		return nil, "", errors.New("server returned a different revision")
	}

	body, err := readSource(resp.Body)
	if err != nil {
		return nil, "", err
	}

	src, err := source.Parse(body, 0)
	if err != nil || src.Application() != application {
		return nil, "", errors.New("server returned invalid source for the application")
	}

	return body, etag, nil
}

// adminClient calls the administration API with one operator credential.
type adminClient struct {
	base  *url.URL
	token string
	http  *http.Client
}

// adminRequest is one call to the administration API: its method and target,
// the revision precondition when the operation needs one, and the body.
type adminRequest struct {
	method             string
	target             *url.URL
	preconditionHeader string
	precondition       string
	contentType        string
	body               []byte
}

func (c *command) newAdminClient(flags *flag.FlagSet, tokenEnv string, timeout time.Duration) (*adminClient, error) {
	address := flags.Lookup("admin-url").Value.String()
	if address == "" {
		address = c.getenv("UCS_ADMIN_URL")
	}

	base, err := url.Parse(address)
	if err != nil || base.Hostname() == "" || base.User != nil || base.ForceQuery ||
		base.RawQuery != "" || base.Fragment != "" ||
		(base.Scheme != "https" && (base.Scheme != "http" || !net.ParseIP(base.Hostname()).IsLoopback())) {
		return nil, errors.New("UCS_ADMIN_URL must be an HTTPS or numeric loopback HTTP URL")
	}

	token := c.getenv(tokenEnv)
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return nil, fmt.Errorf("set %s to the operator bearer credential", tokenEnv)
	}

	skipTLS := flags.Lookup("admin-tls-skip-verify").Value.String() == "true"

	client, err := httpclient.New(timeout, skipTLS)
	if err != nil {
		return nil, fmt.Errorf("administrative client: %w", err)
	}

	if skipTLS {
		c.logger().Warn("administrative HTTPS certificate verification disabled")
	}

	return &adminClient{base: base, token: token, http: client}, nil
}

// resource returns the URL of the named namespace-wide resource, backup or restore.
func (c *adminClient) resource(name string) *url.URL {
	return c.base.JoinPath("admin", "v1", url.PathEscape(name))
}

func (c *adminClient) do(ctx context.Context, r adminRequest) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, r.method, r.target.String(), bytes.NewReader(r.body))
	if err != nil {
		return nil, fmt.Errorf("construct administration request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+c.token)

	if r.preconditionHeader != "" {
		req.Header.Set(r.preconditionHeader, r.precondition)
	}

	if r.body != nil {
		req.Header.Set("Content-Type", r.contentType)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		return nil, fmt.Errorf("administration request failed: %w", err)
	}

	return resp, nil
}

// responseError describes a response with a status the operation did not
// expect: the status and the start of the body, with the client's credential
// redacted should the server echo it back.
func (c *adminClient) responseError(resp *http.Response) error {
	detail := c.detail(resp.Body)
	switch {
	case detail != "":
		return fmt.Errorf("administration API returned HTTP %d: %s", resp.StatusCode, detail)
	case resp.StatusCode == http.StatusPreconditionFailed:
		return errors.New("revision precondition failed (HTTP 412)")
	default:
		return fmt.Errorf("administration API returned HTTP %d", resp.StatusCode)
	}
}

// detail returns the start of a response body for an error message: at most
// maxErrorDetailBytes, with whitespace collapsed and the credential redacted.
// A body that cannot be read yields no detail; there is nothing to report it
// through other than the error being built.
func (c *adminClient) detail(body io.Reader) string {
	data, _ := io.ReadAll(io.LimitReader(body, maxErrorDetailBytes+1))
	text := strings.ReplaceAll(string(data), c.token, "[redacted]")

	text = strings.Join(strings.Fields(text), " ")
	if cut := maxErrorDetailBytes; len(text) > cut {
		for !utf8.RuneStart(text[cut]) {
			cut--
		}

		text = text[:cut]
	}

	return text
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

// readUpload reads the source to upload from path, or from stdin for "-".
func readUpload(path string, stdin io.Reader) ([]byte, error) {
	if path == "-" {
		return readSource(stdin)
	}

	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open upload: %w", err)
	}

	defer func() { _ = file.Close() }()

	return readSource(file)
}

func readSource(reader io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(reader, source.MaxSourceBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read source YAML: %w", err)
	}

	if len(body) > source.MaxSourceBytes {
		return nil, errors.New("source exceeds 16 MiB")
	}

	return body, nil
}

// writeDownload writes data to path, or to stdout for "-", atomically when it
// is a file: a temporary file in the destination directory is written, synced
// and renamed over the destination, so a failure leaves the destination as it
// was and no partial file behind.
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
		return fmt.Errorf("create temporary file: %w", err)
	}
	// Leak guard for the error paths: the success path renames the file away
	// after a checked Close, so the removal then finds nothing to remove.
	defer func() { _ = os.Remove(file.Name()) }()

	_, writeErr := file.Write(data)
	if writeErr == nil {
		writeErr = file.Sync()
	}

	if err := errors.Join(writeErr, file.Close()); err != nil {
		return fmt.Errorf("write %s: %w", file.Name(), err)
	}

	if err := os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}

	return nil
}
