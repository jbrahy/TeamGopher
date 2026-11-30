#!/usr/bin/env bash
# Build the sandbox images Burrow runs untrusted code in, one per sandbox/<language>/Containerfile, with Podman.
#
#   scripts/build-sandbox-images.sh              every language
#   scripts/build-sandbox-images.sh go python    only these
#
# Images are tagged localhost/burrow-<language>:1. On macOS, run `podman machine start` first.
set -euo pipefail

repo="$(cd "$(dirname "$0")/.." && pwd)"
die() { echo "error: $*" >&2; exit 1; }

command -v podman >/dev/null || die "podman is not on PATH (brew install podman)"
podman info >/dev/null 2>&1 || die "podman is not running (podman machine init, then podman machine start)"

if [ "$#" -gt 0 ]; then
  languages=("$@")
else
  languages=()
  for f in "$repo"/sandbox/*/Containerfile; do languages+=("$(basename "$(dirname "$f")")"); done
fi

# The Containerfiles copy nothing from the checkout, so the build context is an empty directory.
context="$(mktemp -d)"
trap 'rmdir -- "${context:?}"' EXIT

failed=0
for lang in "${languages[@]}"; do
  file="$repo/sandbox/$lang/Containerfile"
  [ -f "$file" ] || die "no Containerfile for $lang"
  echo "building localhost/burrow-$lang:1"
  podman build -q -t "localhost/burrow-$lang:1" -f "$file" "$context" || { echo "failed: $lang" >&2; failed=1; }
done
exit "$failed"
