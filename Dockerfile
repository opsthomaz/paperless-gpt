# Define top-level build arguments. They are stamped into the binary (shown at
# startup, in GET /api/version and on the Settings page) and into the image
# labels. The repository is not part of the build context, so the build
# cannot find them out by itself; pass them in:
#
#   docker build \
#     --build-arg VERSION="$(git describe --tags --always --dirty)" \
#     --build-arg COMMIT="$(git rev-parse --short=12 HEAD)" \
#     --build-arg BUILD_DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
#     -t paperless-gpt .
#
# With docker compose, give the service these build args:
#
#   services:
#     paperless-gpt:
#       build:
#         context: ./paperless-gpt
#         args:
#           VERSION: ${VERSION:-docker-local}
#           COMMIT: ${COMMIT:-unknown}
#           BUILD_DATE: ${BUILD_DATE:-unknown}
#
# and set the variables when building:
#
#   VERSION="$(git -C paperless-gpt describe --tags --always --dirty)" \
#   COMMIT="$(git -C paperless-gpt rev-parse --short=12 HEAD)" \
#   BUILD_DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
#   docker compose build paperless-gpt
#
# Values must not contain single quotes.
ARG VERSION=docker-dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown

# Stage 1: Build Vite frontend
FROM docker.io/node:26.15.1-alpine3.25@sha256:5f34ae846dc28d3666d2929d94301a3cf79ca946c36f467525ee869dfb171e33 AS frontend

# Set the working directory inside the container
WORKDIR /app

# Install necessary packages
RUN apk add --no-cache git

# Copy package.json and package-lock.json
COPY web-app/package.json web-app/package-lock.json ./

# Install dependencies from the committed lockfile
RUN npm ci

# Copy the frontend code
COPY web-app /app/

# Build the frontend
RUN npm run build

# Stage 2: Build the Go binary
FROM docker.io/golang:1.27.5-alpine3.25@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder

# Set the working directory inside the container
WORKDIR /app

# Package versions for Renovate
# renovate: datasource=repology depName=alpine_3_24/gcc versioning=loose
ENV GCC_VERSION="15.2.0-r9"
# renovate: datasource=repology depName=alpine_3_24/musl-dev versioning=loose
ENV MUSL_DEV_VERSION="1.2.6-r7"
# renovate: datasource=repology depName=alpine_3_24/sed versioning=loose
ENV SED_VERSION="4.10-r0"

# Install necessary packages with pinned versions
RUN apk add --no-cache \
    "gcc=${GCC_VERSION}" \
    "musl-dev=${MUSL_DEV_VERSION}" \
    "sed=${SED_VERSION}"

# Copy go.mod and go.sum files
COPY go.mod go.sum ./

# Download dependencies
RUN go mod download

# Pre-compile go-sqlite3 to avoid doing this every time
RUN CGO_ENABLED=1 go build -tags musl -o /dev/null github.com/mattn/go-sqlite3

# Copy the frontend build
COPY --from=frontend /app/dist /app/web-app/dist

# Copy the Go source files
COPY *.go ./
COPY internal ./internal
COPY ocr ./ocr
COPY sanitize ./sanitize

# Import ARGs from top level
ARG VERSION
ARG COMMIT
ARG BUILD_DATE

# Build the binary with the version information stamped in. The linker sets
# the variables of version.go, so any value works (a branch name with a
# slash, a date with colons) and no source file is rewritten.
RUN CGO_ENABLED=1 GOMAXPROCS=$(nproc) go build -tags musl \
    -ldflags "-X 'main.version=${VERSION}' -X 'main.commit=${COMMIT}' -X 'main.buildDate=${BUILD_DATE}'" \
    -o paperless-gpt .

# Stage 3: Fetch the Claude Code CLI. Personal-account mode (LLM mode "personal"
# in the settings UI) drives it with `claude -p`, so calls use a Claude
# subscription instead of API credits. The binary is pinned by version and
# SHA-256 from the release manifest
# (https://downloads.claude.ai/claude-code-releases/<version>/manifest.json);
# the musl build runs on Alpine without glibc.
#
# Only the amd64 build is pinned. An image for another architecture is built
# without the CLI: personal-account mode then reports that the CLI is missing,
# everything else works. Without BuildKit, TARGETARCH is empty and the amd64
# binary is fetched.
FROM docker.io/alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS claude-cli

ARG TARGETARCH
ARG CLAUDE_CODE_VERSION=2.1.353
ARG CLAUDE_CODE_PLATFORM=linux-x64-musl
ARG CLAUDE_CODE_SHA256=c9d8ec0b92b337fa34e2ee6a4baebb2f4bef29b0f9ba414ae0257765842a4482

RUN mkdir -p /claude-cli \
    && if [ -z "${TARGETARCH}" ] || [ "${TARGETARCH}" = "amd64" ]; then \
        apk add --no-cache curl \
        && curl -fsSL -o /claude-cli/claude "https://downloads.claude.ai/claude-code-releases/${CLAUDE_CODE_VERSION}/${CLAUDE_CODE_PLATFORM}/claude" \
        && echo "${CLAUDE_CODE_SHA256}  /claude-cli/claude" | sha256sum -c - \
        && chmod 755 /claude-cli/claude; \
    else \
        echo "Claude Code CLI is not pinned for ${TARGETARCH}: building without it"; \
    fi

# Stage 4: Create a lightweight image with the binary and the CLI
FROM docker.io/alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e

ARG VERSION
ARG COMMIT
ARG BUILD_DATE

LABEL org.opencontainers.image.title="paperless-gpt" \
    org.opencontainers.image.description="AI-powered document metadata and OCR companion for paperless-ngx" \
    org.opencontainers.image.source="https://github.com/ivanzud/paperless-gpt" \
    org.opencontainers.image.version="${VERSION}" \
    org.opencontainers.image.revision="${COMMIT}" \
    org.opencontainers.image.created="${BUILD_DATE}"

ENV GIN_MODE=release

# Claude Code CLI state (credentials from `claude auth login`, settings) lives in
# CLAUDE_CONFIG_DIR; mount a volume there to persist it. The CLI must never
# self-update inside the image, and headless calls skip telemetry and update
# checks. Auth for personal-account mode: CLAUDE_CODE_OAUTH_TOKEN (from
# `claude setup-token`).
ENV CLAUDE_CONFIG_DIR=/app/claude \
    DISABLE_AUTOUPDATER=1 \
    CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1

# Install necessary runtime dependencies
RUN apk add --no-cache \
    ca-certificates \
    su-exec

# Set the working directory inside the container
WORKDIR /app/

# Copy the Go binary from the builder stage
COPY --from=builder /app/paperless-gpt .

# Claude Code CLI for personal-account mode (absent on architectures it is
# not pinned for); fail the build if it is there but cannot run.
COPY --from=claude-cli /claude-cli/ /usr/local/bin/
RUN if [ -e /usr/local/bin/claude ]; then /usr/local/bin/claude --version; fi

# Copy the entrypoint script
COPY entrypoint.sh .
RUN chmod +x ./entrypoint.sh

# Copy the prompt templates
COPY default_prompts/ /app/default_prompts/

# Runtime state is prepared by entrypoint.sh. Application code and bundled
# defaults stay root-owned and cannot be replaced by the unprivileged process.
RUN chmod 0555 /app/paperless-gpt /app/entrypoint.sh \
    && chmod -R a-w /app/default_prompts

# The account the service runs as by default (PUID/PGID 10001), with a home
# directory, and the directories that hold its state. They exist in the image
# so that
#   - the container also works when it is started directly as 10001:10001
#     (docker run --user, Kubernetes runAsUser), where the entrypoint has no
#     root phase and can create nothing under the root-owned /app;
#   - a new named volume mounted on one of them starts out owned by 10001;
#   - the Claude Code CLI finds a passwd entry and a writable home.
# Mount volumes on /app/config, /app/db, /app/prompts and /app/claude to keep
# the state. /tmp is world-writable (mode 1777) in the base image.
RUN addgroup -S -g 10001 paperless-gpt \
    && adduser -S -D -H -u 10001 -G paperless-gpt -h /home/paperless-gpt -s /sbin/nologin paperless-gpt \
    && mkdir -p /app/config /app/db /app/prompts /app/claude /home/paperless-gpt \
    && chown 10001:10001 /app/config /app/db /app/prompts /app/claude /home/paperless-gpt \
    && chmod 0750 /app/config /app/db /app/prompts /app/claude /home/paperless-gpt

# Expose the port the app runs on
EXPOSE 8080

# The binary probes its own server (GET /api/version on the address from
# LISTEN_INTERFACE), so the image needs no curl or wget. The start period
# covers the calls to paperless-ngx made before the server listens, each of
# which may wait up to 30 seconds when paperless-ngx is not reachable.
HEALTHCHECK --interval=30s --timeout=5s --start-period=180s --retries=3 \
    CMD ["/app/paperless-gpt", "healthcheck"]

# Set the entrypoint
ENTRYPOINT ["./entrypoint.sh"]
