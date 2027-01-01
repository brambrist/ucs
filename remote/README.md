# Remote reader

Use `remote.New` for verified HTTPS or numeric loopback HTTP. For a test
upstream with a self-signed certificate, `remote.NewWithOptions` accepts
`remote.Options{SkipTLSVerify: true}`. The reader emits a warning to the
supplied logger or the default logger. Redirects remain disabled.
