# Trusted source staging helper. A local recipe is not a production image pin.
FROM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY internal/functionarchive ./internal/functionarchive
COPY cmd/function-fetch ./cmd/function-fetch
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/function-fetch ./cmd/function-fetch
FROM gcr.io/distroless/static:nonroot AS runtime
COPY --from=build /out/function-fetch /function-fetch
USER 65532:65532
ENTRYPOINT ["/function-fetch"]
