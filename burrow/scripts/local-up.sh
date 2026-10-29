#!/usr/bin/env bash
# local-up.sh: run Burrow on this machine against a local pgvector container (OrbStack or Docker).
#
# Usage: scripts/local-up.sh
#
# Starts the catalog from deploy/local/compose.yaml, builds bin/burrow, applies migrations, and serves
# the HTTP API on 127.0.0.1:8085. No sandbox, embedder or LLM: lookups that need them fail, browsing works.
# The API token is written once to .local/token (gitignored). Set BURROW_GOOGLE_CLIENT_ID,
# BURROW_GOOGLE_CLIENT_SECRET and BURROW_SESSION_SECRET to turn the web UI on (see docs/web.md).

set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

docker compose -f deploy/local/compose.yaml up -d --wait

mkdir -p .local
if [ ! -f .local/token ]; then
  (umask 077 && openssl rand -hex 32 > .local/token)
fi

mkdir -p bin
go build -o bin/burrow ./cmd/burrow

export BURROW_DSN="postgres://burrow:burrow@127.0.0.1:5433/burrow?sslmode=disable"
bin/burrow migrate

export BURROW_ADDR=127.0.0.1:8085
export BURROW_TOKEN_FILE="$root/.local/token"
# The web UI is all-or-nothing: a public URL without the Google settings refuses to start.
if [ -n "${BURROW_GOOGLE_CLIENT_ID:-}" ]; then
  export BURROW_PUBLIC_URL="${BURROW_PUBLIC_URL:-http://localhost:8085}"
fi
# Embedder: llama-server on 8083 with nomic-embed-text v1.5 f16 (768 dimensions, as in prod).
# LLM: Muse-Glimmer-30B (OpenAI-compatible, one request at a time), which rejects response_format.
export BURROW_EMBED_URL="${BURROW_EMBED_URL:-http://127.0.0.1:8083}"
export BURROW_LLM_URL="${BURROW_LLM_URL:-http://127.0.0.1:8000}"
export BURROW_LLM_MODEL="${BURROW_LLM_MODEL:-muse-glimmer-30b}"
export BURROW_LLM_RESPONSE_FORMAT="${BURROW_LLM_RESPONSE_FORMAT:-off}"
exec bin/burrow serve
