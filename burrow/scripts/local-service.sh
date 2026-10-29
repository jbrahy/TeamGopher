#!/usr/bin/env bash
# Run Burrow and its embedder on this laptop as launchd user agents: they start at login, restart
# if they die, and wait for OrbStack and the Postgres container on their own.
#
#   scripts/local-service.sh install     build, install, (re)load both agents
#   scripts/local-service.sh status      are they loaded, running, answering
#   scripts/local-service.sh restart     restart both
#   scripts/local-service.sh uninstall   unload and remove both agents (state and token stay)
#
# Agents (same pattern as gophermind.com/scripts/local-service.sh):
#   com.gophermind.local.embedder   llama-server, nomic-embed-text v1.5 f16, 127.0.0.1:8083
#   com.gophermind.local.burrow     OrbStack, Postgres container, migrate, burrow serve, 127.0.0.1:8085
# scripts/local-up.sh stays as the foreground dev option; do not run both at once.
set -euo pipefail

PREFIX="com.gophermind.local"
BURROW_PORT="${BURROW_LOCAL_PORT:-8085}"
EMBED_PORT=8083
MODEL_FILE="$HOME/.cache/burrow-models/nomic/nomic-embed-text-v1.5.f16.gguf"
BASE="${BURROW_LOCAL_HOME:-$HOME/.burrow/local}"
LOGDIR="$HOME/Library/Logs/gophermind-local"
AGENTS="$HOME/Library/LaunchAgents"
DOMAIN="gui/$(id -u)"

repo="$(cd "$(dirname "$0")/.." && pwd)"

die() { echo "error: $*" >&2; exit 1; }

burrow_healthy() { curl -fsS -m 3 "http://127.0.0.1:$BURROW_PORT/healthz" >/dev/null 2>&1; }
embed_healthy() { curl -fsS -m 3 "http://127.0.0.1:$EMBED_PORT/health" >/dev/null 2>&1; }
loaded() { launchctl print "$DOMAIN/$PREFIX.$1" >/dev/null 2>&1; }

plist() { # name wrapper
  cat > "$AGENTS/$PREFIX.$1.plist" <<PL
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>$PREFIX.$1</string>
  <key>ProgramArguments</key><array><string>$2</string></array>
  <key>WorkingDirectory</key><string>$BASE</string>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ThrottleInterval</key><integer>10</integer>
  <key>StandardOutPath</key><string>$LOGDIR/$1.log</string>
  <key>StandardErrorPath</key><string>$LOGDIR/$1.log</string>
</dict>
</plist>
PL
  plutil -lint "$AGENTS/$PREFIX.$1.plist" >/dev/null
}

load() {
  launchctl bootout "$DOMAIN/$PREFIX.$1" 2>/dev/null || true
  # bootout is asynchronous: bootstrapping before the old job is gone fails with an I/O error.
  for _ in $(seq 1 30); do loaded "$1" || break; sleep 1; done
  launchctl bootstrap "$DOMAIN" "$AGENTS/$PREFIX.$1.plist"
  launchctl kickstart -k "$DOMAIN/$PREFIX.$1"
}

install() {
  command -v go >/dev/null || die "go is not on PATH"
  [ -x /opt/homebrew/bin/llama-server ] || die "llama-server missing (brew install llama.cpp)"
  [ -s "$MODEL_FILE" ] || die "embedding model missing: $MODEL_FILE"
  [ -d /Applications/OrbStack.app ] || die "OrbStack is not installed"

  # A process on a port that launchd does not own would make an agent crash-loop. Say so instead of killing it.
  if burrow_healthy && ! loaded burrow; then die "port $BURROW_PORT already answers and is not this agent; stop that process first"; fi
  if embed_healthy && ! loaded embedder; then die "port $EMBED_PORT already answers and is not this agent; stop that process first"; fi

  mkdir -p "$BASE/bin" "$LOGDIR" "$AGENTS" "$repo/.local"
  chmod 700 "$BASE"
  if [ ! -f "$repo/.local/token" ]; then (umask 077; openssl rand -hex 32 > "$repo/.local/token"); fi
  chmod 600 "$repo/.local/token"

  sha="$(git -C "$repo" rev-parse --short HEAD)"
  if [ -n "$(git -C "$repo" status --porcelain --untracked-files=no)" ]; then sha="$sha+dirty"; fi
  echo "building $sha"
  (cd "$repo" && go build -trimpath -buildvcs=false -o "$BASE/bin/burrow.new" ./cmd/burrow)
  mv -f "$BASE/bin/burrow.new" "$BASE/bin/burrow"
  echo "$sha" > "$BASE/INSTALLED_COMMIT"

  cat > "$BASE/run-embedder.sh" <<W
#!/bin/bash
set -eu
exec /opt/homebrew/bin/llama-server --model "$MODEL_FILE" --alias nomic-embed-text \\
  --embedding --pooling mean --ctx-size 2048 --batch-size 2048 --ubatch-size 2048 --parallel 1 \\
  --host 127.0.0.1 --port $EMBED_PORT
W

  # The wrapper starts OrbStack and the Postgres container itself (both idempotent) and exits non-zero if
  # anything is not ready, so launchd retries every ThrottleInterval until the whole chain answers.
  # The token is read with a read loop, not sourced.
  cat > "$BASE/run-burrow.sh" <<W
#!/bin/bash
set -eu
export PATH="/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"
IFS= read -r _token < "$repo/.local/token"
[ -n "\$_token" ] || { echo "token file is empty" >&2; exit 1; }
unset _token
/usr/local/bin/orb start >/dev/null 2>&1 || true
docker compose -f "$repo/deploy/local/compose.yaml" up -d --wait
export BURROW_DSN="postgres://burrow:burrow@127.0.0.1:5433/burrow?sslmode=disable"
"$BASE/bin/burrow" migrate
export BURROW_ADDR=127.0.0.1:$BURROW_PORT
export BURROW_TOKEN_FILE="$repo/.local/token"
export BURROW_EMBED_URL=http://127.0.0.1:$EMBED_PORT
export BURROW_LLM_URL=http://127.0.0.1:8000
export BURROW_LLM_MODEL=muse-glimmer-30b
export BURROW_LLM_RESPONSE_FORMAT=off
exec "$BASE/bin/burrow" serve
W
  chmod 700 "$BASE/run-embedder.sh" "$BASE/run-burrow.sh"

  plist embedder "$BASE/run-embedder.sh"
  plist burrow "$BASE/run-burrow.sh"
  load embedder
  load burrow

  for _ in $(seq 1 60); do embed_healthy && burrow_healthy && break; sleep 1; done
  embed_healthy || die "embedder did not answer on port $EMBED_PORT in 60s; see $LOGDIR/embedder.log"
  burrow_healthy || die "burrow did not answer on port $BURROW_PORT in 60s; see $LOGDIR/burrow.log"
  echo "running: burrow http://127.0.0.1:$BURROW_PORT/ (commit $sha), embedder :$EMBED_PORT, logs in $LOGDIR"
}

status() {
  for n in embedder burrow; do
    if loaded "$n"; then
      echo "$n: loaded ($PREFIX.$n)"
      launchctl print "$DOMAIN/$PREFIX.$n" | grep -E "^\s+(state|pid|last exit code) =" || true
    else
      echo "$n: not loaded"
    fi
  done
  if embed_healthy; then echo "embedder http: answering on $EMBED_PORT"; else echo "embedder http: not answering on $EMBED_PORT"; fi
  if burrow_healthy; then echo "burrow http: answering on $BURROW_PORT"; else echo "burrow http: not answering on $BURROW_PORT"; fi
  [ -f "$BASE/INSTALLED_COMMIT" ] && echo "commit: $(cat "$BASE/INSTALLED_COMMIT")"
  return 0
}

restart() { launchctl kickstart -k "$DOMAIN/$PREFIX.embedder"; launchctl kickstart -k "$DOMAIN/$PREFIX.burrow"; }

uninstall() {
  for n in burrow embedder; do
    launchctl bootout "$DOMAIN/$PREFIX.$n" 2>/dev/null || true
    rm -f -- "${AGENTS:?}/$PREFIX.$n.plist"
  done
  echo "agents removed; state in $BASE and the token in $repo/.local stay"
}

case "${1:-install}" in
  install) install ;;
  status) status ;;
  restart) restart ;;
  uninstall) uninstall ;;
  *) die "usage: $0 install|status|restart|uninstall" ;;
esac
