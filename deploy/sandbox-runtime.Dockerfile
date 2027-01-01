# syntax=docker.io/docker/dockerfile:1.29.0@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
# proxcloud-sandbox-runtime: carries the two static binaries every sandbox pod needs
# (E2B's envd and our sandbox-init). Run as an init container on each sandbox-cluster node
# to install them into /opt/proxcloud-sandbox/bin (pods mount that dir read-only at /.proxcloud).

FROM golang:1.27.5-alpine AS envd
ARG GOPROXY=https://proxy.golang.org,direct
RUN apk add --no-cache ca-certificates git
ARG E2B_INFRA_REF=e85b9f5f6de6c92b002f376b4f91b1652d3c942e
RUN git clone https://github.com/e2b-dev/infra /infra \
 && git -C /infra checkout "${E2B_INFRA_REF}"
# packages/envd has `replace ../shared`, so build inside the clone.
WORKDIR /infra/packages/envd
RUN for n in 1 2 3; do CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/envd . && exit 0; sleep 10; done; exit 1

FROM golang:1.27.5-alpine AS init
ARG GOPROXY=https://proxy.golang.org,direct
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download || { sleep 10; go mod download; } || { sleep 20; go mod download; }
COPY cmd ./cmd
COPY internal ./internal
COPY pkg ./pkg
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/sandbox-init ./cmd/sandbox-init \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/sandbox-netguard ./cmd/sandbox-netguard

# Keep a real maintained OS package database so BusyBox/musl are included in
# vulnerability scans; this donor image does not replace tenant or host OSes.
FROM alpine:3.24.4 AS runtime
# docker.yml never takes this stage from its build cache (no-cache-filters: runtime): its OS packages are fresh.
RUN apk upgrade --no-cache
ARG E2B_INFRA_REF=e85b9f5f6de6c92b002f376b4f91b1652d3c942e
COPY --from=envd /out/envd /proxcloud-sandbox/bin/envd
COPY --from=init /out/sandbox-init /proxcloud-sandbox/bin/sandbox-init
COPY --from=init /out/sandbox-netguard /proxcloud-sandbox/bin/sandbox-netguard
# Operator capability evidence; node labels are granted only after canary verification.
RUN printf 'v1\n' > /proxcloud-sandbox/bin/prepull-runtime
RUN <<EOF
cat > /proxcloud-sandbox/THIRD_PARTY.md <<NOTICE
# Third-party software

## envd (bin/envd)

envd is the in-sandbox agent from E2B, https://github.com/e2b-dev/infra (packages/envd),
licensed under the Apache License, Version 2.0 (http://www.apache.org/licenses/LICENSE-2.0).
Copyright E2B. Built unmodified from commit ${E2B_INFRA_REF}.
Source: https://github.com/e2b-dev/infra/tree/${E2B_INFRA_REF}/packages/envd
NOTICE
EOF
COPY --chmod=0755 <<'EOF' /install.sh
#!/bin/sh
# Install envd + sandbox-init into $DEST atomically (tmp file, then mv).
set -eu
DEST="${DEST:-/host/opt/proxcloud-sandbox/bin}"
mkdir -p "$DEST"
for f in envd sandbox-init sandbox-netguard prepull-runtime; do
  cp "/proxcloud-sandbox/bin/$f" "$DEST/.$f.tmp"
  chmod 0755 "$DEST/.$f.tmp"
  mv -f "$DEST/.$f.tmp" "$DEST/$f"
done
echo "installed envd and sandbox-init into $DEST"
EOF
ENTRYPOINT ["/install.sh"]
