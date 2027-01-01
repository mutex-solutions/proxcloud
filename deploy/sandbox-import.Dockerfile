# syntax=docker.io/docker/dockerfile:1.29.0@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
# Trusted no-build OCI importer. Publishing the worker does not enable imports.
# Installer sites still pin their own copy in sandbox-system/sandbox-import-worker.
FROM golang:1.27.5-alpine AS build
ARG GOPROXY=https://proxy.golang.org,direct
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download || { sleep 10; go mod download; } || { sleep 20; go mod download; }
COPY cmd/sandbox-import ./cmd/sandbox-import
COPY internal/sandboximport ./internal/sandboximport
COPY internal/cloud/registry ./internal/cloud/registry
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/sandbox-import ./cmd/sandbox-import
FROM gcr.io/distroless/static:nonroot AS runtime
COPY --from=build /out/sandbox-import /sandbox-import
USER 65532:65532
ENTRYPOINT ["/sandbox-import"]
