# Container image for UCS: the ucsd and ucsctl binaries, static, on distroless.
# See build/README.md. Build from the repository root:
#
#   docker build -f build/Dockerfile \
#     --build-arg VERSION="$(git describe --tags --always --dirty)" \
#     --build-arg COMMIT="$(git rev-parse --short HEAD)" \
#     --build-arg DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
#     --tag ucs:local .
#
# .dockerignore keeps .git out of the build context, so the image cannot
# derive these values itself; without the build args the binaries report the
# unstamped values of internal/buildinfo.

# Not older than the go directive in go.mod; bump it together with go.mod.
FROM golang:1.27-alpine AS build
WORKDIR /src

# The same values as VERSION, COMMIT and BUILD_DATE in the Makefile.
ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown

# No separate dependency layer on purpose: go.mod also carries the lint tools,
# so `go mod download` would fetch about 250 modules where the two binaries
# need about ten. The build downloads only what it imports.
COPY . .
RUN mkdir -p /out \
    && CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/brambrist/ucs/internal/buildinfo.Version=$VERSION -X github.com/brambrist/ucs/internal/buildinfo.Commit=$COMMIT -X github.com/brambrist/ucs/internal/buildinfo.Date=$DATE" \
    -o /out/ ./cmd/...

# No shell and no package manager; CA certificates, time zone data and the
# unprivileged nonroot user (uid 65532). /usr/local/bin is on its PATH, which
# is why ENTRYPOINT can name ucsd without a path.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/ucsd /out/ucsctl /usr/local/bin/
USER nonroot
# The default HTTP listener of ucsd server and ucsd agent.
EXPOSE 8080
# ucsd needs a subcommand (server, agent or storage); pass it after the image
# name. ucsctl is run with --entrypoint ucsctl.
ENTRYPOINT ["ucsd"]
