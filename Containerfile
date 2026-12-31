# VODka container image.
#
# Build:  podman build -t vodka .
# Run:    podman run -d -p 127.0.0.1:8787:8787 \
#           -e VODKA_PASSWORD_FILE=/run/secrets/vodka_password \
#           -v vodka-data:/data -v vodka-downloads:/downloads \
#           localhost/vodka
#
# The image listens on 0.0.0.0:8787 inside the container so published
# ports work. That is a non-loopback address, so the application
# refuses to start without an access password (VODKA_PASSWORD or
# VODKA_PASSWORD_FILE). The password is never asked for and protects
# nothing; whoever reaches the port has full control. There is no login
# page (PROGRESS.md decision 2), so keep the published port behind the
# host firewall or a reverse proxy.
#
# The container runs as the non-root user "vodka" (uid 1000). With
# rootless Podman, named volumes (recommended) inherit the image's
# ownership; bind-mounted host folders must be writable by uid 1000.

# ---- build stage --------------------------------------------------------
FROM golang:1.27-alpine AS build

WORKDIR /src

# Cache the module download separately from the source.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
    -o /out/vodka ./cmd/vodka

# ---- runtime stage ------------------------------------------------------
FROM alpine:3.25

# HTTPS downloads need CA certificates; take them from the build stage.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /out/vodka /usr/local/bin/vodka

RUN adduser -D -u 1000 vodka \
    && mkdir -p /data /downloads \
    && chown vodka:vodka /data /downloads

USER vodka

ENV VODKA_DATA_DIR=/data \
    VODKA_DOWNLOAD_DIR=/downloads \
    VODKA_LISTEN=0.0.0.0:8787

VOLUME ["/data", "/downloads"]
EXPOSE 8787

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s \
    CMD wget -q -O /dev/null http://127.0.0.1:8787/healthz || exit 1

ENTRYPOINT ["/usr/local/bin/vodka"]
