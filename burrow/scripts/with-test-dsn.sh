#!/usr/bin/env bash
# Run a command with BURROW_TEST_DSN set from ~/.config/burrow/test.env (mode 600), without printing it:
#   bash scripts/with-test-dsn.sh go test -timeout 30m ./catalog/
# The file holds one line, BURROW_TEST_DSN=..., and is read with a read loop (a literal $ in a secret is not expanded).
# Never cat, grep, head or echo that file or credentials.md.
set -euo pipefail
f="${BURROW_TEST_ENV:-$HOME/.config/burrow/test.env}"
[ -f "$f" ] || { echo "with-test-dsn: $f is missing" >&2; exit 2; }
mode=$(stat -f '%Lp' "$f" 2>/dev/null || stat -c '%a' "$f")
[ "$mode" = "600" ] || { echo "with-test-dsn: $f must be mode 600" >&2; exit 2; }
while IFS= read -r line || [ -n "$line" ]; do
  case "$line" in
    BURROW_TEST_DSN=*) export BURROW_TEST_DSN="${line#BURROW_TEST_DSN=}" ;;
  esac
done < "$f"
[ -n "${BURROW_TEST_DSN:-}" ] || { echo "with-test-dsn: no BURROW_TEST_DSN in $f" >&2; exit 2; }
[ "$#" -gt 0 ] || { echo "usage: with-test-dsn.sh command [args...]" >&2; exit 2; }
exec "$@"
