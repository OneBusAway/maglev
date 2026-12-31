#!/usr/bin/env bash
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
UPSTREAM_URL="https://raw.githubusercontent.com/OneBusAway/sdk-config/main/stainless/openapi.yml"
DEST="$REPO_ROOT/testdata/openapi.yml"
TMP="$(mktemp /tmp/openapi.XXXXXX.yml)"

cleanup() { rm -f "$TMP"; }
trap cleanup EXIT

echo "Fetching upstream OpenAPI spec from sdk-config..."
# Some curl versions exit 0 when Retry-After is longer than --retry-max-time, so
# also check that the file has content.
if ! curl --proto '=https' -sSfL --retry 5 --retry-max-time 60 "$UPSTREAM_URL" -o "$TMP" || [ ! -s "$TMP" ]; then
    echo "ERROR: could not download the upstream openapi.yml" >&2
    exit 1
fi

printf '# Source: https://github.com/OneBusAway/sdk-config/blob/main/stainless/openapi.yml\n# Fetched: %s\n' "$(date +%Y-%m-%d)" > "$DEST"
cat "$TMP" >> "$DEST"

echo "Updated $DEST"
