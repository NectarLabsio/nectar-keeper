# syntax=docker/dockerfile:1.7
#
# Nectar keeper: static Go binary on distroless, running as a non-root user.
#
#   docker build -t nectar-keeper .
#   docker run --rm --env-file .env -p 8080:8080 nectar-keeper
#
# Multi-arch builds (linux/amd64, linux/arm64) cross-compile on the build
# platform, so no emulation is needed for the Go build.

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src

COPY go.mod go.sum ./
# No BuildKit cache mounts: Railway's builder rejects them without a
# service-specific id. The go.mod/go.sum layer still caches downloads.
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/keeper . \
 && mkdir -p /out/data

# distroless/static ships CA certificates and tzdata, no shell, uid 65532.
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/keeper /keeper
# Writable directory for BORROWER_CACHE (e.g. BORROWER_CACHE=/data/borrowers.json).
# Mount a volume here to keep the borrower index across restarts.
COPY --from=build --chown=65532:65532 /out/data /data

USER 65532:65532
ENV API_PORT=8080
EXPOSE 8080

# /healthz returns 503 when the keeper has not completed a cycle recently.
HEALTHCHECK --interval=30s --timeout=5s --start-period=60s --retries=3 \
  CMD ["/keeper", "healthcheck"]

ENTRYPOINT ["/keeper"]
