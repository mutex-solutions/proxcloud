# syntax=docker.io/docker/dockerfile:1.29.0@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
# proxcloud-sandbox-proxy: routes https://<port>-<sandboxID>.<domain> to sandbox pods (sandbox cluster, sandbox-system),
# and its cert-sync mode copies the wildcard certificate from the services cluster (docs/managed-sandbox.md §4).

FROM golang:1.27.5-alpine AS build
ARG GOPROXY=https://proxy.golang.org,direct
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download || { sleep 10; go mod download; } || { sleep 20; go mod download; }
COPY cmd ./cmd
COPY internal ./internal
COPY pkg ./pkg
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/sandbox-proxy ./cmd/sandbox-proxy

FROM gcr.io/distroless/static-debian12:nonroot AS runtime
# docker.yml never takes this stage from its build cache (no-cache-filters: runtime): its OS packages are fresh.
COPY --from=build /out/sandbox-proxy /sandbox-proxy
EXPOSE 8443 8081
ENTRYPOINT ["/sandbox-proxy"]
