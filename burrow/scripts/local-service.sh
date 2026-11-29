#!/usr/bin/env bash
# Run Burrow on this Mac: Postgres and the Burrow server as OrbStack containers (deploy/local/compose.yaml),
# the embedder natively as a launchd user agent.
#
#   scripts/local-service.sh install     install the embedder agent, build and start the containers
#   scripts/local-service.sh status      are they running and answering
#   scripts/local-service.sh restart     restart the embedder and the Burrow container
#   scripts/local-service.sh uninstall   remove the embedder agent and stop the containers (data and token stay)
#
#   com.gophermind.local.embedder   llama-server, nomic-embed-text v1.5 f16, 127.0.0.1:8083
#   burrow, db                      containers, 127.0.0.1:8085 and 127.0.0.1:5433
# scripts/local-up.sh stays as the foreground dev option; do not run both at once.
set -euo pipefail

PREFIX="com.gophermind.local"
export BURROW_LOCAL_PORT="${BURROW_LOCAL_PORT:-8085}"
BURROW_PORT="$BURROW_LOCAL_PORT"
EMBED_PORT=8083
MODEL_FILE="$HOME/.cache/burrow-models/nomic/nomic-embed-text-v1.5.f16.gguf"
BASE="${BURROW_LOCAL_HOME:-$HOME/.burrow/local}"
LOGDIR="$HOME/Library/Logs/gophermind-local"
AGENTS="$HOME/Library/LaunchAgents"
DOMAIN="gui/$(id -u)"

repo="$(cd "$(dirname "$0")/.." && pwd)"
compose() { docker compose -f "$repo/deploy/local/compose.yaml" "$@"; }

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
  command -v docker >/dev/null || die "docker is not on PATH (install OrbStack)"
  [ -x /opt/homebrew/bin/llama-server ] || die "llama-server missing (brew install llama.cpp)"
  [ -s "$MODEL_FILE" ] || die "embedding model missing: $MODEL_FILE"
  docker info >/dev/null 2>&1 || die "the container engine is not running (start OrbStack)"

  # A process on a port that is not ours would make the service crash-loop. Say so instead of killing it.
  if embed_healthy && ! loaded embedder; then die "port $EMBED_PORT already answers and is not this agent; stop that process first"; fi
  if burrow_healthy && ! loaded burrow && [ -z "$(compose ps -q --status running burrow)" ]; then
    die "port $BURROW_PORT already answers and is not this service; stop that process first"
  fi

  mkdir -p "$BASE" "$LOGDIR" "$AGENTS" "$repo/.local"
  chmod 700 "$BASE"
  if [ ! -f "$repo/.local/token" ]; then (umask 077; openssl rand -hex 32 > "$repo/.local/token"); fi
  chmod 600 "$repo/.local/token"

  cat > "$BASE/run-embedder.sh" <<W
#!/bin/bash
set -eu
exec /opt/homebrew/bin/llama-server --model "$MODEL_FILE" --alias nomic-embed-text \\
  --embedding --pooling mean --ctx-size 2048 --batch-size 2048 --ubatch-size 2048 --parallel 1 \\
  --host 127.0.0.1 --port $EMBED_PORT
W
  chmod 700 "$BASE/run-embedder.sh"
  plist embedder "$BASE/run-embedder.sh"
  load embedder

  # Build first, so a failed build leaves a running older service untouched.
  compose build burrow
  # Earlier versions ran Burrow as a launchd agent. It holds the port, so remove it.
  launchctl bootout "$DOMAIN/$PREFIX.burrow" 2>/dev/null || true
  for _ in $(seq 1 30); do loaded burrow || break; sleep 1; done
  rm -f -- "${AGENTS:?}/$PREFIX.burrow.plist"
  compose up -d --wait

  for _ in $(seq 1 60); do embed_healthy && burrow_healthy && break; sleep 1; done
  embed_healthy || die "embedder did not answer on port $EMBED_PORT in 60s; see $LOGDIR/embedder.log"
  burrow_healthy || die "burrow did not answer on port $BURROW_PORT in 60s; see: docker compose -f $repo/deploy/local/compose.yaml logs burrow"
  echo "running: burrow http://127.0.0.1:$BURROW_PORT/, embedder :$EMBED_PORT"
}

status() {
  if loaded embedder; then
    echo "embedder: loaded ($PREFIX.embedder)"
    launchctl print "$DOMAIN/$PREFIX.embedder" | grep -E "^\s+(state|pid|last exit code) =" || true
  else
    echo "embedder: not loaded"
  fi
  compose ps
  if embed_healthy; then echo "embedder http: answering on $EMBED_PORT"; else echo "embedder http: not answering on $EMBED_PORT"; fi
  if burrow_healthy; then echo "burrow http: answering on $BURROW_PORT"; else echo "burrow http: not answering on $BURROW_PORT"; fi
  return 0
}

restart() { launchctl kickstart -k "$DOMAIN/$PREFIX.embedder"; compose restart burrow; }

uninstall() {
  launchctl bootout "$DOMAIN/$PREFIX.embedder" 2>/dev/null || true
  rm -f -- "${AGENTS:?}/$PREFIX.embedder.plist"
  compose stop
  echo "embedder agent removed and containers stopped; the database volume and the token in $repo/.local stay"
}

case "${1:-install}" in
  install) install ;;
  status) status ;;
  restart) restart ;;
  uninstall) uninstall ;;
  *) die "usage: $0 install|status|restart|uninstall" ;;
esac
