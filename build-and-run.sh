#!/usr/bin/env bash
# Builds and runs paperless-gpt with the settings from .env.
# The web app must have been built first (cd web-app && npm ci && npm run build).
set -euo pipefail

if [ ! -f .env ]; then
    echo "No .env file in $(pwd): create one with PAPERLESS_BASE_URL, PAPERLESS_API_TOKEN, LLM_PROVIDER and LLM_MODEL." >&2
    exit 1
fi

set -o allexport
# shellcheck disable=SC1091
source .env
set +o allexport

go build -o paperless-gpt .
exec ./paperless-gpt
