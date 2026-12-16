#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PLUGIN_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

TMPDIR="$(mktemp -d)"
trap 'rm -rf "$TMPDIR"' EXIT

# Stage an isolated copy of the plugin with a stub failing install.sh
mkdir -p "$TMPDIR/plugin/bin" "$TMPDIR/plugin/scripts" "$TMPDIR/shimbin" "$TMPDIR/realbin" "$TMPDIR/minbin" "$TMPDIR/data"
cp "$PLUGIN_ROOT/bin/gh" "$PLUGIN_ROOT/bin/ghx" "$TMPDIR/plugin/bin/"
chmod +x "$TMPDIR/plugin/bin/gh" "$TMPDIR/plugin/bin/ghx"

cat > "$TMPDIR/plugin/scripts/install.sh" << 'EOF'
#!/usr/bin/env bash
exit 1
EOF
chmod +x "$TMPDIR/plugin/scripts/install.sh"

# Stub ghx-shim that redirects back to ghx
cat > "$TMPDIR/shimbin/gh" << 'EOF'
#!/bin/sh
# ghx-shim: this script redirects gh commands through ghx for caching
exec ghx "$@"
EOF
chmod +x "$TMPDIR/shimbin/gh"

# Stub real gh binary
cat > "$TMPDIR/realbin/gh" << 'EOF'
#!/bin/sh
printf 'REAL_GH_CALLED:%s\\n' "$*"
EOF
chmod +x "$TMPDIR/realbin/gh"

# Minimal tool bin without any host gh
ln -s "$(command -v bash)" "$TMPDIR/minbin/bash"
ln -s "$(command -v dirname)" "$TMPDIR/minbin/dirname"
ln -s "$(command -v grep)" "$TMPDIR/minbin/grep"

# Case 1: gh -> ghx -> failed install -> skips plugin/bin/gh and shimbin/gh -> execs realbin/gh
out="$(
  CLAUDE_PLUGIN_DATA="$TMPDIR/data" \\
  PATH="$TMPDIR/plugin/bin:$TMPDIR/shimbin:$TMPDIR/realbin:$TMPDIR/minbin" \\
  bash "$TMPDIR/plugin/bin/gh" pr list 2>/dev/null
)"
if [ "$out" != "REAL_GH_CALLED:pr list" ]; then
  echo "FAIL case 1: expected 'REAL_GH_CALLED:pr list', got '$out'" >&2
  exit 1
fi

# Case 2: ghx -> failed install with no real gh on PATH -> exits non-zero cleanly
set +e
err="$(
  CLAUDE_PLUGIN_DATA="$TMPDIR/data" \\
  PATH="$TMPDIR/plugin/bin:$TMPDIR/shimbin:$TMPDIR/minbin" \\
  bash "$TMPDIR/plugin/bin/ghx" pr list 2>&1 >/dev/null
)"
status=$?
set -e

if [ "$status" -eq 0 ]; then
  echo "FAIL case 2: expected non-zero exit when no real gh is on PATH" >&2
  exit 1
fi
case "$err" in
  *"no real gh binary found"*) ;;
  *)
    echo "FAIL case 2: unexpected stderr: $err" >&2
    exit 1
    ;;
esac

echo "PASS: agent-plugin ghx fallback tests"
