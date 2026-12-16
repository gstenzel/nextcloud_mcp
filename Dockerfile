FROM --platform=$BUILDPLATFORM golang:1.27.5 AS build
ARG TARGETOS=linux
ARG TARGETARCH=amd64
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
COPY appinfo appinfo
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /nc-mcp ./cmd/nc-mcp

# Retain the notices for the Go runtime and modules bundled into the binary.
RUN set -eu; \
    mkdir -p /licenses/go; \
    cp "$(go env GOROOT)/LICENSE" /licenses/go/LICENSE; \
    go list -deps -f '{{with .Module}}{{.Path}} {{.Dir}}{{end}}' ./cmd/nc-mcp | sort -u > /tmp/modules; \
    while read -r module directory; do \
      test -n "$directory" || continue; \
      for notice in "$directory"/LICENSE* "$directory"/COPYING* "$directory"/NOTICE*; do \
        test -f "$notice" || continue; \
        mkdir -p "/licenses/modules/$module"; \
        cp "$notice" "/licenses/modules/$module/"; \
      done; \
    done < /tmp/modules

# HaRP's transport client is optional at runtime. Manual-install uses only Go.
# Verify the release artifact against the checksum file before copying frpc.
FROM --platform=$BUILDPLATFORM golang:1.27.5 AS frp
ARG TARGETARCH=amd64
ARG FRP_VERSION=0.71.0
RUN set -eu; \
    case "$TARGETARCH" in amd64|arm64) ;; *) exit 1 ;; esac; \
    archive="frp_${FRP_VERSION}_linux_${TARGETARCH}.tar.gz"; \
    base="https://github.com/fatedier/frp/releases/download/v${FRP_VERSION}"; \
    curl -fsSL "$base/$archive" -o "/tmp/$archive"; \
    curl -fsSL "$base/frp_sha256_checksums.txt" -o /tmp/checksums; \
    awk -v file="$archive" '$2 == file' /tmp/checksums > /tmp/selected.sha256; \
    test -s /tmp/selected.sha256; \
    cd /tmp; sha256sum -c selected.sha256; \
    tar -xzf "$archive"; \
    cp "frp_${FRP_VERSION}_linux_${TARGETARCH}/frpc" /frpc; \
    mkdir -p /frp-licenses; \
    for notice in "frp_${FRP_VERSION}_linux_${TARGETARCH}"/LICENSE* "frp_${FRP_VERSION}_linux_${TARGETARCH}"/NOTICE*; do \
      test -f "$notice" || continue; \
      cp "$notice" /frp-licenses/; \
    done

FROM gcr.io/distroless/static-debian13:nonroot
LABEL org.opencontainers.image.title="MCP Server" \
      org.opencontainers.image.description="Stateless MCP server for Nextcloud with OAuth and administrator tool controls" \
      org.opencontainers.image.source="https://github.com/gstenzel/nextcloud_mcp" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.version="0.2.0-rc-3"
COPY --from=build /nc-mcp /nc-mcp
COPY --from=build /licenses /usr/share/licenses/nc-mcp/dependencies
COPY --from=frp /frpc /usr/local/bin/frpc
COPY --from=frp /frp-licenses /usr/share/licenses/frpc
COPY LICENSE /usr/share/licenses/nc-mcp/LICENSE
USER 65532:65532
EXPOSE 8080
HEALTHCHECK --interval=10s --timeout=3s --start-period=20s --retries=6 CMD ["/nc-mcp", "--healthcheck"]
ENTRYPOINT ["/nc-mcp"]
