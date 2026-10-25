#!/usr/bin/env bash
# Print the brief for a seeding role: seed-brief.sh <author|implementer|adjudicator> <key path>...
set -euo pipefail
if [ "$#" -lt 2 ]; then
  echo "usage: $0 <author|implementer|adjudicator> <key path>..." >&2
  exit 2
fi
role="$1"
shift
cd "$(dirname "${BASH_SOURCE[0]}")/.."
exec go run ./cmd/burrow seed --brief "$role" library "$@"
