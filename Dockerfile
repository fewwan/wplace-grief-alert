ARG GO_VERSION=1.25.1
FROM golang:${GO_VERSION}-alpine AS builder

WORKDIR /src
RUN apk add --no-cache git ca-certificates

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

ENV CGO_ENABLED=0 GOOS=linux
RUN --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags="-s -w" -o /out/wplace-grief-alert ./main.go


FROM alpine:3.23

RUN apk add --no-cache ca-certificates tzdata \
    && adduser -D -H -u 10001 appuser \
    && mkdir -p /overlays \
    && chown -R appuser:appuser /overlays

COPY --from=builder /out/wplace-grief-alert /usr/local/bin/wplace-grief-alert

USER appuser

VOLUME ["/overlays"]

ENV OVERLAYS_PATH=/overlays
ENV INTERVAL=10

ENV WGA_ENV_NO_PREFIX=true

ENTRYPOINT ["/usr/local/bin/wplace-grief-alert"]
