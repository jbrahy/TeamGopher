#!/usr/bin/env bash
# Install TeamGopher (GopherMind and Burrow) on this Mac.
#
#   scripts/install.sh --check    report what is missing; changes nothing
#   scripts/install.sh            download the models if needed, then install and start everything
#
# Safe to run again. See docs/LOCAL-SETUP.md.
set -euo pipefail

repo="$(cd "$(dirname "$0")/.." && pwd)"

GEMMA_FILE="$HOME/.gophermind/local/models/gemma-4-26B_q4_0-it.gguf"
GEMMA_URL="https://huggingface.co/google/gemma-4-26B-A4B-it-qat-q4_0-gguf/resolve/d1c082be9cf3c8a514acf63b8761f4b41935842e/gemma-4-26B_q4_0-it.gguf"
GEMMA_SHA="3eca3b8f6d7baf218a7dd6bba5fb59a56ee25fe2d567b6f5f589b4f697eca51d"
NOMIC_FILE="$HOME/.cache/burrow-models/nomic/nomic-embed-text-v1.5.f16.gguf"
NOMIC_URL="https://huggingface.co/nomic-ai/nomic-embed-text-v1.5-GGUF/resolve/0188c9bf409793f810680a5a431e7b899c46104c/nomic-embed-text-v1.5.f16.gguf"
NOMIC_SHA="f7af6f66802f4df86eda10fe9bbcfc75c39562bed48ef6ace719a251cf1c2fdb"

MENU_LABEL="com.gophermind.local.menubar"
MENU_PLIST="$HOME/Library/LaunchAgents/$MENU_LABEL.plist"
DOMAIN="gui/$(id -u)"

die() { echo "error: $*" >&2; exit 1; }
step() { printf '\n== %s\n' "$*"; }

check() {
  local missing=0
  need() { # label hint command...
    local label="$1" hint="$2"; shift 2
    if "$@" >/dev/null 2>&1; then echo "ok       $label"; else echo "MISSING  $label: $hint"; missing=1; fi
  }
  need "macOS on Apple silicon" "this installer supports no other system" test "$(uname -sm)" = "Darwin arm64"
  need "git, Swift compiler" "xcode-select --install" xcrun --find swiftc
  need "Go" "brew install go" command -v go
  need "llama-server" "brew install llama.cpp" test -x /opt/homebrew/bin/llama-server
  need "OrbStack" "brew install orbstack, then open it once" test -d /Applications/OrbStack.app
  need "docker command" "open OrbStack once to set it up" command -v docker
  [ -s "$GEMMA_FILE" ] && echo "ok       language model" || echo "needed   language model (14.4 GB download)"
  [ -s "$NOMIC_FILE" ] && echo "ok       embedding model" || echo "needed   embedding model (0.3 GB download)"
  return "$missing"
}

# Download to a .part file, resume if interrupted, and move into place only when the checksum matches.
fetch() { # file url sha256
  local file="$1" url="$2" sha="$3"
  if [ -s "$file" ]; then echo "present: $file"; return 0; fi
  mkdir -p "$(dirname "$file")"
  echo "downloading $(basename "$file")"
  # A complete .part makes the server refuse the resume, so check it before asking.
  if ! echo "$sha  $file.part" | shasum -a 256 -c - >/dev/null 2>&1; then
    curl -fL --retry 3 -C - -o "$file.part" "$url" || die "download failed; run the installer again to resume"
    echo "verifying"
    echo "$sha  $file.part" | shasum -a 256 -c - >/dev/null 2>&1 ||
      die "checksum mismatch for $file.part; delete it and run the installer again"
  fi
  mv "$file.part" "$file"
}

menubar() {
  "$repo/menubar/build.sh"
  mkdir -p "$(dirname "$MENU_PLIST")"
  cat > "$MENU_PLIST" <<PL
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>$MENU_LABEL</string>
  <key>ProgramArguments</key><array><string>$repo/menubar/TeamGopherMenu.app/Contents/MacOS/TeamGopherMenu</string></array>
  <key>RunAtLoad</key><true/>
</dict>
</plist>
PL
  plutil -lint "$MENU_PLIST" >/dev/null
  launchctl bootout "$DOMAIN/$MENU_LABEL" 2>/dev/null || true
  # bootout returns before launchd has finished removing the job.
  for _ in $(seq 1 20); do
    launchctl print "$DOMAIN/$MENU_LABEL" >/dev/null 2>&1 || break
    sleep 0.5
  done
  launchctl bootstrap "$DOMAIN" "$MENU_PLIST"
}

install() {
  step "Checking requirements"
  check || die "install what is marked MISSING, then run this again"

  step "Models"
  fetch "$GEMMA_FILE" "$GEMMA_URL" "$GEMMA_SHA"
  fetch "$NOMIC_FILE" "$NOMIC_URL" "$NOMIC_SHA"

  step "OrbStack"
  command -v orb >/dev/null 2>&1 || die "the orb command is not on PATH; open OrbStack once"
  # Containers only come back after a restart if OrbStack starts at login.
  orb config set app.start_at_login true
  open -ga OrbStack
  for _ in $(seq 1 60); do docker info >/dev/null 2>&1 && break; sleep 1; done
  docker info >/dev/null 2>&1 || die "OrbStack did not start within 60s"

  step "Language model server"
  "$repo/gophermind/scripts/local-llm.sh" install
  step "Embedder, Postgres and Burrow"
  "$repo/burrow/scripts/local-service.sh" install
  step "GopherMind server"
  "$repo/gophermind/scripts/local-service.sh" install
  step "Menu bar app"
  menubar

  printf '\nInstalled.\n  GopherMind  http://127.0.0.1:8090/\n  Burrow      http://localhost:8085/\n'
}

case "${1:-install}" in
  install) install ;;
  --check) check ;;
  *) die "usage: $0 [--check]" ;;
esac
