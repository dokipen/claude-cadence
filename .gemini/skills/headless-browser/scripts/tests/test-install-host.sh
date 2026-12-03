#!/usr/bin/env bash
# Tests for install-host.sh. uname, id, npx, npm, install and chmod are stubbed
# on PATH (a canary checks this first), so nothing is installed for real.
# Run: bash skills/headless-browser/scripts/tests/test-install-host.sh
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
INSTALL="$(cd "$HERE/.." && pwd)/install-host.sh"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

fails=0
check() { # desc expected actual
    if [[ "$2" == "$3" ]]; then echo "ok   - $1"; else echo "FAIL - $1: expected [$2] got [$3]"; fails=$((fails + 1)); fi
}
has() { # desc needle haystack
    if [[ "$3" == *"$2"* ]]; then echo "ok   - $1"; else echo "FAIL - $1: [$2] not in:"; printf '%s\n' "$3" | sed 's/^/      /'; fails=$((fails + 1)); fi
}
lacks() { # desc needle haystack
    if [[ "$3" != *"$2"* ]]; then echo "ok   - $1"; else echo "FAIL - $1: unexpected [$2]"; fails=$((fails + 1)); fi
}

# --- stubs ---
STUBS="$TMP/stubs"
CALLS="$TMP/calls"
export CALLS
mkdir -p "$STUBS"
cat > "$STUBS/uname" <<'EOF'
#!/usr/bin/env bash
echo "${STUB_OS:-Linux}"
EOF
cat > "$STUBS/id" <<'EOF'
#!/usr/bin/env bash
case "${1:-}" in
    -u) echo "${STUB_UID:-0}" ;;
    -gn) echo "agentdgrp" ;;
    *) echo "uid=1001($1)" ;;
esac
EOF
for c in npx npm install chmod; do
    cat > "$STUBS/$c" <<EOF
#!/usr/bin/env bash
echo "PLAYWRIGHT_BROWSERS_PATH=\${PLAYWRIGHT_BROWSERS_PATH:-} $c \$*" >> "\$CALLS"
EOF
done
chmod +x "$STUBS"/*

# Canary: every command that could touch the real system resolves to a stub.
hash -r
for c in uname id npx npm install chmod; do
    resolved="$(PATH="$STUBS:$PATH" command -v "$c")"
    if [[ "$resolved" != "$STUBS/$c" ]]; then
        echo "ABORT - stub for $c not first on PATH ($resolved)"; exit 1
    fi
done
echo "ok   - canary: all stubs resolve first"

run() { # [env options/assignments...] [-- script args...]
    local envargs=()
    while (($#)) && [[ "$1" != -- ]]; do envargs+=("$1"); shift; done
    [[ "${1:-}" == -- ]] && shift
    : > "$CALLS"
    rc=0
    out="$(env "${envargs[@]+"${envargs[@]}"}" PATH="$STUBS:$PATH" bash "$INSTALL" "$@" 2>&1)" || rc=$?
}
calls() { cat "$CALLS"; }

# 1. macOS: nothing to do.
run STUB_OS=Darwin
check "darwin exits 0" 0 "$rc"
has "darwin message" "nothing to do on Darwin" "$out"
check "darwin makes no calls" "" "$(calls)"

# 2. Not root.
run STUB_UID=1000
check "non-root exits 1" 1 "$rc"
has "non-root message" "run with sudo" "$out"
lacks "non-root runs no npx" "npx" "$(calls)"

# 3. Linux as root, defaults (SUDO_USER unset -> agentd).
run -u SUDO_USER
check "root install exits 0" 0 "$rc"
c="$(calls)"
has "npx installs chromium with deps" "PLAYWRIGHT_BROWSERS_PATH=/opt/ms-playwright npx -y playwright@1.65.1 install --with-deps chromium" "$c"
has "npm installs pinned mcp" "npm install --prefix /opt/agentd-browser --no-audit --no-fund @playwright/mcp@0.0.86" "$c"
has "chmod a+rX both dirs" "chmod -R a+rX /opt/ms-playwright /opt/agentd-browser" "$c"
has "state root with owner" "install -d -m 0750 -o agentd -g agentdgrp /var/lib/agentd/browsers" "$c"
has "prints profile wiring" '"args":["{{.PluginDir}}/skills/headless-browser/scripts/mcp-server.sh"]' "$out"

# 4. Options and SUDO_USER.
run SUDO_USER=admin
has "SUDO_USER is the default user" "install -d -m 0750 -o admin -g agentdgrp" "$(calls)"
run SUDO_USER=admin -- --user svc --browsers-path /x/pw --tools-dir /x/tools --state-root /x/state
check "options exit 0" 0 "$rc"
c="$(calls)"
has "--browsers-path" "PLAYWRIGHT_BROWSERS_PATH=/x/pw npx -y playwright@1.65.1" "$c"
has "--tools-dir" "npm install --prefix /x/tools" "$c"
has "--user and --state-root" "install -d -m 0750 -o svc -g agentdgrp /x/state" "$c"

# 5. Unknown option.
run -- --bogus
check "unknown option exits 2" 2 "$rc"

# 6. Version pins match between install-host.sh and mcp-server.sh.
pin() { sed -n 's/^PLAYWRIGHT_MCP_VERSION=//p' "$1"; }
check "mcp version pinned in both scripts" "$(pin "$INSTALL")" "$(pin "$HERE/../mcp-server.sh")"

echo
if ((fails)); then echo "$fails test(s) failed"; exit 1; fi
echo "all tests passed"
