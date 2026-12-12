# Multi-stage build for kypulse
# Base images are pinned by index digest; Dependabot (docker ecosystem) moves tag and digest together.

# Stage 1: Build React PWA Frontend
# Builders run on the build host and cross-compile, so an arm64 image needs no emulation.
FROM --platform=$BUILDPLATFORM node:26.13.1-alpine@sha256:6bd9ab43c0ec0190ca7b2d193906cb8b7edf6e7f4afa43ddeccd6452710bffb5 AS frontend-builder
WORKDIR /app/web
COPY web/package*.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

# Stage 2: Build Go Standalone Binary
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS backend-builder
ARG TARGETOS=linux TARGETARCH
ENV GOOS=$TARGETOS GOARCH=$TARGETARCH
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . ./
COPY --from=frontend-builder /app/web/dist ./web/dist
# Release builds pass the tag's version (X.Y.Z or X.Y.Z.N); other builds report internal/appversion/VERSION.
# -trimpath keeps the build directory out of the binary, so the same commit, Go version and
# VERSION give the same bytes wherever it is built (docs/VERIFYING-RELEASES.md).
ARG VERSION=
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X github.com/Busnes-app/kypulse-server/internal/appversion.release=${VERSION}" \
    -o kypulse ./cmd/server

# The directories the runtime image needs; it has no shell to make them with.
FROM --platform=$BUILDPLATFORM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS dirs
RUN mkdir -p /out/data /out/backups /out/secrets && chmod 700 /out/data /out/backups /out/secrets

# Stage 3: Minimal Production Container. Distroless static: CA certificates, tzdata, no shell.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=backend-builder /app/kypulse /app/kypulse
# Runs as a fixed unprivileged uid; bind-mounted host directories must be owned by it
# (README, Upgrading to a non-root container). /app/backups is the optional mount for sealed
# local capsules; KYPULSE_BACKUP_DIR is set by the operator (compose does), so an image run
# bare keeps no local copies. /app/secrets holds the audit key apart from the database.
# The uid has no passwd entry; nothing looks it up by name.
COPY --from=dirs --chown=10001:10001 /out/ /app/
# After the copies, which made /app root-owned: the base image's WORKDIR would give it to 65532.
WORKDIR /app
USER 10001:10001

ENV KYPULSE_ENV=production
ENV KYPULSE_PORT=8080
ENV KYPULSE_HOST=0.0.0.0
ENV KYPULSE_DATA_DIR=/app/data

EXPOSE 8080
VOLUME ["/app/data", "/app/backups"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --start-interval=2s --retries=3 \
    CMD ["/app/kypulse", "healthcheck"]

ENTRYPOINT ["/app/kypulse"]
