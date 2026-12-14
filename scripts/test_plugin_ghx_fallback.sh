#!/usr/bin/env bash
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

mkdir -p "$TMP/plugin/bin" "$TMP/plugin/scripts" "$TMP/shim" "$TMP/real" "$TMP/sysbin" "$TMP/data"
cp "$REPO_ROOT/agent-plugin/bin/gh" "$REPO_ROOT/agent-plugin/bin/ghx" "$TMP/plugin/bin/"
chmod +x "$TMP/plugin/bin/gh" "$TMP/plugin/bin/ghx"

printf '#!/usr/bin/env bash\nexit 1\n' > "$TMP/plugin/scripts/install.sh"
chmod +x "$TMP/plugin/scripts/install.sh"

printf '#!/bin/sh\n# ghx-shim: redirect\nexec ghx "$@"\n' > "$TMP/shim/gh"
chmod +x "$TMP/shim/gh"

printf '#!/bin/sh\necho "real-gh:$*"\n' > "$TMP/real/gh"
chmod +x "$TMP/real/gh"

for cmd in bash env dirname grep; do
  ln -s "$(command -v "$cmd")" "$TMP/sysbin/$cmd"
done

# 1. Falling back from plugin gh -> ghx skips plugin/bin/gh and ghx-shim, reaches real gh
out="$(CLAUDE_PLUGIN_DATA="$TMP/data" PATH="$TMP/plugin/bin:$TMP/shim:$TMP/real:$TMP/sysbin" \
  "$TMP/plugin/bin/gh" pr list 2>/dev/null)"
if [ "$out" != "real-gh:pr list" ]; then
  echo "FAIL: expected 'real-gh:pr list', got '$out'" >&2
  exit 1
fi

# 2. When no real gh exists on PATH, exit 1 cleanly instead of recursing forever
if CLAUDE_PLUGIN_DATA="$TMP/data" PATH="$TMP/plugin/bin:$TMP/shim:$TMP/sysbin" \
  "$TMP/plugin/bin/ghx" status >/dev/null 2>&1; then
  echo "FAIL: expected non-zero exit when no system gh exists" >&2
  exit 1
fi

echo "PASS: plugin ghx fallback avoids recursion"
