# syntax=docker/dockerfile:1

ARG SOLIDCRAFT_IMAGE=ghcr.io/tangency-labs/solidcraft-web
ARG SOLIDCRAFT_TAG=latest

FROM --platform=$BUILDPLATFORM ${SOLIDCRAFT_IMAGE}:${SOLIDCRAFT_TAG} AS upstream

FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src

RUN apk add --no-cache ca-certificates curl tar

COPY go.mod ./
COPY cmd ./cmd
COPY web ./web
COPY --from=upstream /srv/solidcraft /site

RUN go run ./cmd/patch-site --site /site --sync-script ./web/solidcraft-sync.js \
 && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -trimpath -ldflags="-s -w" -o /out/solidcraft-server ./cmd/server

RUN --mount=type=secret,id=extra_ca set -eux; \
    VER="$(tr -d '[:space:]' < /site/upstream-version.txt)"; \
    case "${TARGETARCH:-amd64}" in \
      amd64) CLI_ARCH="x86_64" ;; \
      arm64) CLI_ARCH="aarch64" ;; \
      *) echo "Unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    BASE_URL="https://github.com/tangency-labs/solidcraft/releases/download/v${VER}"; \
    TARBALL="solidcraft-cli-${VER}-linux-${CLI_ARCH}.tar.gz"; \
    WORK="$(mktemp -d)"; \
    CA_ARG=""; \
    if [ -s /run/secrets/extra_ca ]; then \
      cat /etc/ssl/certs/ca-certificates.crt /run/secrets/extra_ca > "${WORK}/ca-bundle.crt"; \
      CA_ARG="--cacert ${WORK}/ca-bundle.crt"; \
    fi; \
    curl -fsSL ${CA_ARG} -o "${WORK}/SHA256SUMS.txt" "${BASE_URL}/SHA256SUMS.txt"; \
    curl -fsSL ${CA_ARG} -o "${WORK}/${TARBALL}" "${BASE_URL}/${TARBALL}"; \
    EXPECTED_SHA="$(awk -v f="${TARBALL}" '$2 == f { print $1; exit }' "${WORK}/SHA256SUMS.txt")"; \
    test -n "${EXPECTED_SHA}"; \
    GOT_SHA="$(sha256sum "${WORK}/${TARBALL}" | awk '{print $1}')"; \
    test "${EXPECTED_SHA}" = "${GOT_SHA}"; \
    tar -xzf "${WORK}/${TARBALL}" -C "${WORK}"; \
    install -m 0755 "${WORK}/solidcraft-cli-${VER}-linux-${CLI_ARCH}/solidcraft-cli" /out/solidcraft-cli; \
    mkdir -p /out/doc-cli; \
    for doc in LICENSE-APACHE LICENSE-MIT NOTICE THIRD-PARTY-LICENSES.txt; do \
      if [ -f "${WORK}/solidcraft-cli-${VER}-linux-${CLI_ARCH}/${doc}" ]; then \
        install -m 0644 "${WORK}/solidcraft-cli-${VER}-linux-${CLI_ARCH}/${doc}" "/out/doc-cli/${doc}"; \
      fi; \
    done; \
    rm -rf "${WORK}"

FROM debian:bookworm-slim
RUN set -eux; \
    apt-get update; \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      libvulkan1 \
      mesa-vulkan-drivers \
      libegl1 \
      libegl-mesa0 \
      libgl1 \
      libglx0 \
      libgbm1 \
      libdrm2 \
      libx11-6 \
      libxext6 \
      libxcb1 \
      libx11-xcb1 \
      libxkbcommon0 \
      libwayland-client0; \
    setpriv --version >/dev/null; \
    rm -rf /var/lib/apt/lists/*

COPY --from=upstream /usr/share/doc/solidcraft/ /usr/share/doc/solidcraft/
COPY --from=builder /out/doc-cli/ /usr/share/doc/solidcraft-cli/
COPY --from=builder /site/ /srv/solidcraft/
COPY --from=builder /out/solidcraft-server /usr/local/bin/solidcraft-server
COPY --from=builder /out/solidcraft-cli /usr/local/bin/solidcraft-cli
COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod +x /usr/local/bin/docker-entrypoint.sh

ENV SOLIDCRAFT_LISTEN=:8080 \
    SOLIDCRAFT_SITE_DIR=/srv/solidcraft \
    SOLIDCRAFT_DATA_DIR=/data \
    SOLIDCRAFT_MAX_BACKUPS=20 \
    SOLIDCRAFT_MAX_FILE_MB=256 \
    SOLIDCRAFT_MCP_ENABLED=true \
    SOLIDCRAFT_MCP_RENDER_GPU=auto \
    NVIDIA_DRIVER_CAPABILITIES=compute,graphics,utility \
    PUID=1000 \
    PGID=1000

EXPOSE 8080
VOLUME ["/data"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s \
  CMD curl -fsS http://127.0.0.1:8080/api/healthz >/dev/null || exit 1

ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
