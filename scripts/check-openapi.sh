#!/usr/bin/env bash
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
UPSTREAM_URL="https://raw.githubusercontent.com/OneBusAway/sdk-config/main/stainless/openapi.yml"
LOCAL="$REPO_ROOT/testdata/openapi.yml"
TMP="$(mktemp /tmp/openapi.XXXXXX.yml)"

cleanup() { rm -f "$TMP"; }
trap cleanup EXIT

echo "Checking upstream OpenAPI spec for changes..."
# Some curl versions exit 0 when Retry-After is longer than --retry-max-time, so
# also check that the file has content.
if ! curl --proto '=https' -sSfL --retry 5 --retry-max-time 60 "$UPSTREAM_URL" -o "$TMP" || [ ! -s "$TMP" ]; then
    echo "ERROR: could not download the upstream openapi.yml" >&2
    exit 1
fi

# Skip the 2-line header when comparing
if tail -n +3 "$LOCAL" | cmp -s "$TMP" -; then
    echo "openapi.yml is up to date with upstream"
else
    echo "WARNING: upstream openapi.yml has changed. Run 'make update-openapi' to update."
    echo "If you find issues in the upstream spec, open an issue at: https://github.com/OneBusAway/sdk-config/issues"
    exit 1
fi
