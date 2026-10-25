#!/usr/bin/env bash
# Print the brief for a seeding role: seed-brief.sh <author|implementer|adjudicator> <key path>...
# The adjudicator brief needs the failing vector lines in .superpowers/sdd/2026-10-25-phase-4f-library-seeding/staging/<path>/failing.txt and refuses to render without them.
set -euo pipefail
if [ "$#" -lt 2 ]; then
  echo "usage: $0 <author|implementer|adjudicator> <key path>..." >&2
  exit 2
fi
role="$1"
shift
cd "$(dirname "${BASH_SOURCE[0]}")/.."
exec go run ./cmd/burrow seed --brief "$role" library "$@"
