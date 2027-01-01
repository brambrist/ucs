# Container image

`build/Dockerfile` packages `ucsd` and `ucsctl` as static binaries on [distroless `static`](https://github.com/GoogleContainerTools/distroless): no shell, no package manager, CA certificates and time zone data, running as the unprivileged `nonroot` user (uid 65532).

| Stage   | Image                                       | Purpose                                                                |
| ------- | ------------------------------------------- | ---------------------------------------------------------------------- |
| `build` | `golang:1.27-alpine`                        | Compiles `./cmd/...` with `CGO_ENABLED=0` and `-trimpath` into `/out`. |
| final   | `gcr.io/distroless/static-debian12:nonroot` | Copies `/out/ucsd` and `/out/ucsctl` into `/usr/local/bin`.            |

The builder image must not be older than the `go` directive in `go.mod`. Bump it in the same change that bumps `go.mod`.

## Build

Run from the repository root. [`.dockerignore`](../.dockerignore) keeps `.git` out of the build context, so the build cannot read version metadata from git. Pass it as build args.

```sh
docker build -f build/Dockerfile \
  --build-arg VERSION="$(git describe --tags --always --dirty)" \
  --build-arg COMMIT="$(git rev-parse --short HEAD)" \
  --build-arg DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  --tag ucs:local .
```

| Build arg | Stamps              | Default   | Makefile variable |
| --------- | ------------------- | --------- | ----------------- |
| `VERSION` | `buildinfo.Version` | `dev`     | `VERSION`         |
| `COMMIT`  | `buildinfo.Commit`  | `unknown` | `COMMIT`          |
| `DATE`    | `buildinfo.Date`    | `unknown` | `BUILD_DATE`      |

The defaults are what `internal/buildinfo` reports for an unstamped binary. With a buildx builder that uses the `docker-container` driver, add `--load` to keep the result in the local image store.

## Check

```sh
docker run --rm ucs:local --version
docker run --rm --entrypoint ucsctl ucs:local --version
```

Each prints one line such as `ucsd v1.2.3 (commit 1a2b3c4, built 2026-01-02T03:04:05Z)`. The `image` job in [the CI workflow](../.github/workflows/ci.yml) builds the image and runs these two checks on every run. It never pushes.

## Tag

Tagging and pushing are manual steps; nothing in the repository publishes images. For example, for GitHub Container Registry:

```sh
docker tag ucs:local ghcr.io/brambrist/ucs:1.2.3
docker push ghcr.io/brambrist/ucs:1.2.3
```

## Run

The entrypoint is `ucsd`, and `ucsd` needs a subcommand: `server`, `agent` or `storage`. Without one it prints its usage and exits, so pass the subcommand after the image name.

Before starting the server, export `UCS_SCHEMA_MONGO_URI` in the operator's shell and run the schema commands against the target database:

```sh
docker run --rm --entrypoint ucsctl --env UCS_SCHEMA_MONGO_URI ucs:local schema apply --database ucs
docker run --rm --entrypoint ucsctl --env UCS_SCHEMA_MONGO_URI ucs:local schema check --database ucs
```

The server uses the data account in `UCS_MONGO_URI`. To load non-secret YAML settings, mount the file read-only and pass `--config` with its container path.

The server refuses to listen outside a numeric loopback address without TLS, and it listens on `127.0.0.1:8080` by default. The loopback of a container is not reachable through a published port, so listen on `0.0.0.0:8080` and mount a certificate and a key. `EXPOSE 8080` documents that port.

```sh
docker run --rm --publish 8080:8080 \
  --env UCS_MONGO_URI='mongodb://mongo-0.mongo:27017/?replicaSet=rs0' \
  --env UCS_READ_ALL_TOKEN \
  --mount type=bind,source=/etc/ucs/tls,target=/etc/ucs/tls,readonly \
  ucs:local server --database ucs \
    --listen 0.0.0.0:8080 \
    --tls-cert /etc/ucs/tls/tls.crt --tls-key /etc/ucs/tls/tls.key
```

Credentials come from the environment. `--env UCS_READ_ALL_TOKEN` passes the variable through from the calling shell. The [repository README](../README.md) covers `UCS_READ_TOKEN`, the administration tokens and the MongoDB replica set, and the [command reference](../docs/reference/cli/ucsd.md) lists every flag.

The `agent` listener accepts a numeric loopback address only. In HTTP mode, run the agent in the network namespace of the application it serves (`--network container:<name>`). In file mode, mount a volume at the output directory that `nonroot` can write: the agent creates the output file and a `<output>.lock` file next to it.

To run the CLI, replace the entrypoint. The file to upload has to be visible inside the container.

```sh
docker run --rm --entrypoint ucsctl \
  --mount "type=bind,source=$PWD/testdata,target=/src,readonly" \
  --env UCS_ADMIN_URL --env UCS_ADMIN_TOKEN \
  ucs:local upload /src/checkout.yaml --create
```
