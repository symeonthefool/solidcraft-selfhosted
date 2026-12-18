# syntax=docker/dockerfile:1

ARG SOLIDCRAFT_IMAGE=ghcr.io/tangency-labs/solidcraft-web
ARG SOLIDCRAFT_TAG=latest

FROM --platform=$BUILDPLATFORM ${SOLIDCRAFT_IMAGE}:${SOLIDCRAFT_TAG} AS upstream

FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src

COPY go.mod ./
COPY cmd ./cmd
COPY web ./web
COPY --from=upstream /srv/solidcraft /site

RUN go run ./cmd/patch-site --site /site --sync-script ./web/solidcraft-sync.js \
 && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -trimpath -ldflags="-s -w" -o /out/solidcraft-server ./cmd/server

FROM alpine:3.21
RUN apk add --no-cache ca-certificates su-exec wget

COPY --from=upstream /usr/share/doc/solidcraft/ /usr/share/doc/solidcraft/
COPY --from=builder /site/ /srv/solidcraft/
COPY --from=builder /out/solidcraft-server /usr/local/bin/solidcraft-server
COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod +x /usr/local/bin/docker-entrypoint.sh

ENV SOLIDCRAFT_LISTEN=:8080 \
    SOLIDCRAFT_SITE_DIR=/srv/solidcraft \
    SOLIDCRAFT_DATA_DIR=/data \
    SOLIDCRAFT_MAX_BACKUPS=20 \
    SOLIDCRAFT_MAX_FILE_MB=256 \
    PUID=1000 \
    PGID=1000

EXPOSE 8080
VOLUME ["/data"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s \
  CMD wget -q -O /dev/null http://127.0.0.1:8080/api/healthz || exit 1

ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
