#!/usr/bin/env bash
# Tests for install-host.sh. uname, id, stat, ls, find, node, npx, npm, install,
# apt-get, systemctl and chmod are stubbed on PATH (a canary checks this
# first), so nothing is installed or changed for real.
# Run: bash skills/headless-browser/scripts/tests/test-install-host.sh
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPTS="$(cd "$HERE/.." && pwd)"
SKILL_DIR="$(cd "$SCRIPTS/.." && pwd)"
INSTALL="$SCRIPTS/install-host.sh"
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
# stat -c '%u %a' PATH: prints STUB_STAT for STUB_STAT_PATH; every other path
# "does not exist".
cat > "$STUBS/stat" <<'EOF'
#!/usr/bin/env bash
if [[ -n "${STUB_STAT_PATH:-}" && "${*: -1}" == "$STUB_STAT_PATH" ]]; then echo "$STUB_STAT"; exit 0; fi
exit 1
EOF
# ls -A PATH: prints STUB_LS for STUB_LS_PATH; other paths do not exist.
cat > "$STUBS/ls" <<'EOF'
#!/usr/bin/env bash
if [[ -n "${STUB_LS_PATH:-}" && "${*: -1}" == "$STUB_LS_PATH" ]]; then printf '%s\n' "$STUB_LS"; exit 0; fi
exit 2
EOF
# find DIR ...: records the call; prints STUB_FIND_BAD when DIR is
# STUB_FIND_DIR, and DIR itself for `-type l` when DIR is STUB_FIND_LINK.
cat > "$STUBS/find" <<'EOF'
#!/usr/bin/env bash
echo "find $*" >> "$CALLS"
if [[ -n "${STUB_FIND_LINK:-}" && "$1" == "$STUB_FIND_LINK" && " $* " == *" -maxdepth 0 -type l "* ]]; then echo "$1"; exit 0; fi
if [[ -n "${STUB_FIND_DIR:-}" && "$1" == "$STUB_FIND_DIR" && " $* " != *" -maxdepth 0 "* ]]; then echo "$STUB_FIND_BAD"; fi
exit 0
EOF
for c in node npx npm install chmod; do
    cat > "$STUBS/$c" <<EOF
#!/usr/bin/env bash
echo "PLAYWRIGHT_BROWSERS_PATH=\${PLAYWRIGHT_BROWSERS_PATH:-} $c \$*" >> "\$CALLS"
EOF
done
# apt-get also records DEBIAN_FRONTEND, which install-host.sh sets inline.
#   STUB_APT_FAIL=update|install   that subcommand exits 100
cat > "$STUBS/apt-get" <<'EOF'
#!/usr/bin/env bash
echo "DEBIAN_FRONTEND=${DEBIAN_FRONTEND:-} apt-get $*" >> "$CALLS"
[[ "${1:-}" != "${STUB_APT_FAIL:-}" ]] || exit 100
EOF
# systemctl list-unit-files novnc.service: lists the unit with state
# STUB_NOVNC_STATE (unset: no such unit). Other calls are recorded;
# STUB_SYSTEMCTL_FAIL=1 makes them fail.
cat > "$STUBS/systemctl" <<'EOF'
#!/usr/bin/env bash
if [[ "${1:-}" == list-unit-files ]]; then
    echo "UNIT FILE STATE PRESET"
    [[ -z "${STUB_NOVNC_STATE:-}" ]] || echo "novnc.service $STUB_NOVNC_STATE enabled"
    exit 0
fi
echo "systemctl $*" >> "$CALLS"
[[ -z "${STUB_SYSTEMCTL_FAIL:-}" ]] || exit 1
EOF
chmod +x "$STUBS"/*

# Canary: every command that could touch the real system resolves to a stub.
hash -r
for c in uname id stat ls find node npx npm install chmod apt-get systemctl; do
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
    out="$(env -u SUDO_USER "${envargs[@]+"${envargs[@]}"}" PATH="$STUBS:$PATH" bash "$INSTALL" "$@" 2>&1)" || rc=$?
}
calls() { cat "$CALLS"; }

# run_noapt [env...]: like run, but with no apt-get anywhere on PATH. PATH is
# the stubs (minus apt-get) plus a dir of symlinks to the few real tools the
# script itself needs:
#   bash, env  run the script (env -u SUDO_USER)
#   dirname    HERE and SKILL_DIR at the top of install-host.sh
#   sed        check_tree's sample of bad files (and -h)
#   grep       check_state_root's marker match
#   cat        the closing notes (heredoc)
#   awk        the novnc.service state from systemctl list-unit-files
NOAPT="$TMP/noapt-stubs"; REALBIN="$TMP/realbin"
mkdir -p "$NOAPT" "$REALBIN"
for c in "$STUBS"/*; do [[ "${c##*/}" == apt-get ]] || ln -s "$c" "$NOAPT/"; done
for c in bash env dirname sed grep cat awk; do
    ln -sf "$(command -v "$c")" "$REALBIN/$c"
done
# Canary: apt-get is nowhere on that PATH, and the stubs still come first.
if PATH="$NOAPT:$REALBIN" command -v apt-get >/dev/null 2>&1; then
    echo "ABORT - apt-get resolves on the run_noapt PATH"; exit 1
fi
for c in uname id stat ls find node npm install chmod systemctl; do
    if [[ "$(PATH="$NOAPT:$REALBIN" command -v "$c")" != "$NOAPT/$c" ]]; then
        echo "ABORT - run_noapt stub for $c not first"; exit 1
    fi
done
echo "ok   - canary: run_noapt PATH has no apt-get"
run_noapt() {
    : > "$CALLS"
    rc=0
    out="$(env -u SUDO_USER PATH="$NOAPT:$REALBIN" "$BASH" "$INSTALL" 2>&1)" || rc=$?
}

# 1. macOS: nothing to do.
run STUB_OS=Darwin
check "darwin exits 0" 0 "$rc"
has "darwin message" "nothing to do on Darwin" "$out"
check "darwin makes no calls" "" "$(calls)"

# 2. Not root.
run STUB_UID=1000
check "non-root exits 1" 1 "$rc"
has "non-root message" "run with sudo" "$out"
lacks "non-root runs nothing" "npm" "$(calls)"

# 3. Linux as root, defaults. SUDO_USER is not the default user.
run SUDO_USER=admin
check "root install exits 0" 0 "$rc"
c="$(calls)"
has "lockfile playwright-core installs chromium with deps" "PLAYWRIGHT_BROWSERS_PATH=/opt/ms-playwright node /opt/agentd-browser/node_modules/.bin/playwright-core install --with-deps chromium" "$c"
lacks "never npx" "npx" "$c"
check "npm ci before chromium install" "npm ci" "$(grep -E -o 'npm ci|playwright-core install' "$CALLS" | head -n 1)"
has "strip group/other write before the tree check" "chmod -R go-w /opt/ms-playwright /opt/agentd-browser" "$c"
check "go-w before tree check" "chmod -R go-w" "$(grep -E -o 'chmod -R go-w|find /opt/ms-playwright !' "$CALLS" | head -n 1)"
has "tree check browsers path" "find /opt/ms-playwright ! -type l ( ! -user root -o -perm -0002 -o -perm -0020 ) -print" "$c"
has "tree check tools dir" "find /opt/agentd-browser ! -type l" "$c"
has "tools dir created root-owned" "install -d -m 0755 -o root -g root /opt/agentd-browser" "$c"
has "package files copied" "install -m 0644 -o root -g root $SKILL_DIR/package.json $SKILL_DIR/package-lock.json /opt/agentd-browser/" "$c"
has "npm ci from lockfile" "npm ci --ignore-scripts --no-audit --no-fund --prefix /opt/agentd-browser" "$c"
lacks "no unpinned npm install" "npm install" "$c"
has "chmod browsers path" "chmod -R a+rX /opt/ms-playwright" "$c"
has "chmod tools dir" "chmod -R a+rX /opt/agentd-browser" "$c"
has "state root 0700 owned by agentd" "install -d -m 0700 -o agentd -g agentdgrp /var/lib/agentd/browsers" "$c"
has "state root marker" "install -m 0600 -o agentd -g agentdgrp /dev/null /var/lib/agentd/browsers/.hb-root" "$c"
has "headed packages installed" "DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends xvfb xauth openbox x11-utils x11vnc novnc websockify" "$c"
has "apt-get update is noninteractive" "DEBIAN_FRONTEND=noninteractive apt-get update" "$c"
check "apt-get update before install" "apt-get update apt-get install" "$(grep -E -o 'apt-get (update|install)' "$CALLS" | tr '\n' ' ' | sed 's/ $//')"
lacks "no novnc.service: no systemctl call" "systemctl" "$c"
check "headed packages come after the chromium install" "playwright-core install" "$(grep -E -o 'playwright-core install|apt-get install' "$CALLS" | head -n 1)"
has "headed packages announced" "==> headed-mode packages: xvfb xauth openbox x11-utils x11vnc novnc websockify" "$out"
lacks "SUDO_USER ignored" "-o admin" "$c"
lacks "no state-root note for the default" "NOTE:" "$out"
has "prints profile wiring" '"args":["{{.PluginDir}}/skills/headless-browser/scripts/mcp-server.sh"],"env":{"AGENTD_SESSION_ID":"{{.SessionID}}"}' "$out"

# 3b. No apt-get: the install still succeeds and prints a manual fallback.
run_noapt
check "no apt-get: exits 0" 0 "$rc"
c="$(calls)"
lacks "no apt-get: nothing apt-installed" "apt-get" "$c"
has "no apt-get: chromium still installed" "playwright-core install --with-deps chromium" "$c"
has "no apt-get: fallback message" "apt-get not found. For headed mode (HB_HEADED=1), install with your package manager: Xvfb, xauth, openbox, xprop, x11vnc, noVNC (vnc.html) and websockify (Debian names: xvfb xauth openbox x11-utils x11vnc novnc websockify)." "$out"
has "headed mode documented in the closing notes" '"HB_HEADED":"1"' "$out"

# 3c. apt-get failures warn, and the install goes on to the checks and the state root.
for step in update install; do
    run STUB_APT_FAIL="$step"
    check "apt-get $step failure: exits 0" 0 "$rc"
    has "apt-get $step failure: warning" "WARNING: apt-get could not install xvfb xauth openbox x11-utils x11vnc novnc websockify; headed mode (HB_HEADED=1) will be unavailable" "$out"
    c="$(calls)"
    has "apt-get $step failure: chmod still runs" "chmod -R go-w /opt/ms-playwright /opt/agentd-browser" "$c"
    has "apt-get $step failure: tree check still runs" "find /opt/agentd-browser ! -type l" "$c"
    has "apt-get $step failure: state root still made" "install -d -m 0700 -o agentd -g agentdgrp /var/lib/agentd/browsers" "$c"
    if [[ "$step" == update ]]; then lacks "apt-get update failure: no install attempted" "apt-get install" "$c"; fi
done

# 3d. The distro's novnc.service is disabled and masked so it never holds 6080.
run STUB_NOVNC_STATE=enabled
check "novnc.service: exits 0" 0 "$rc"
c="$(calls)"
has "novnc.service disabled and stopped" "systemctl disable --now novnc.service" "$c"
has "novnc.service masked" "systemctl mask novnc.service" "$c"
check "disable before mask" "disable mask" "$(grep -E -o 'systemctl (disable|mask)' "$CALLS" | awk '{print $2}' | tr '\n' ' ' | sed 's/ $//')"
has "novnc.service: announced" "disabling and masking novnc.service" "$out"
run STUB_NOVNC_STATE=masked
lacks "masked novnc.service: no systemctl change" "systemctl" "$(calls)"
has "masked novnc.service: noted" "novnc.service is already masked" "$out"
run STUB_NOVNC_STATE=disabled STUB_SYSTEMCTL_FAIL=1
check "systemctl failure: exits 0" 0 "$rc"
has "systemctl failure: warns" "WARNING: could not mask novnc.service" "$out"
has "systemctl failure: state root still made" "install -d -m 0700 -o agentd" "$(calls)"

# 4. Options.
run -- --user svc --browsers-path /usr/local/pw --tools-dir /opt/x/tools --state-root /var/lib/hb/state
check "options exit 0" 0 "$rc"
c="$(calls)"
has "--browsers-path" "PLAYWRIGHT_BROWSERS_PATH=/usr/local/pw node /opt/x/tools/node_modules/.bin/playwright-core" "$c"
has "--tools-dir" "npm ci --ignore-scripts --no-audit --no-fund --prefix /opt/x/tools" "$c"
has "--user and --state-root" "install -d -m 0700 -o svc -g agentdgrp /var/lib/hb/state" "$c"
has "non-default state root note" "NOTE: /var/lib/hb/state is not the default. Set HB_STATE_ROOT=/var/lib/hb/state" "$out"

# 5. Unknown option.
run -- --bogus
check "unknown option exits 2" 2 "$rc"

# 6. Install dirs must be plain paths under /opt/ or /usr/local/.
for bad in / /opt /tmp/pw /opt/../etc /opt/./x relative/pw /usr/local/bin /usr/local/lib /usr/local/share /usr/local/etc; do
    run -- --tools-dir "$bad"
    check "tools dir '$bad' rejected" 1 "$rc"
    lacks "tools dir '$bad': no npx" "npx" "$(calls)"
done
run -- --browsers-path /home/x/pw
check "browsers path outside /opt rejected" 1 "$rc"
has "rejection message" "must be a path under /opt/ or /usr/local/" "$out"

# 6b. --state-root: under /var/lib/ or /opt/, plain, and an existing
# non-empty dir needs the .hb-root marker.
for bad in / /var/lib /var/lib/ /tmp/state /home/agentd/b /var/lib/../etc /var/lib/./x /var/lib//x relative; do
    run -- --state-root "$bad"
    check "state root '$bad' rejected" 1 "$rc"
    lacks "state root '$bad': nothing installed" "npm" "$(calls)"
done
run -- --state-root /opt/hb-state
check "state root under /opt accepted" 0 "$rc"
run STUB_LS_PATH=/var/lib/agentd/browsers STUB_LS="important.db" -- --state-root /var/lib/agentd/browsers
check "non-empty unmarked state root refused" 1 "$rc"
has "unmarked state root message" "not empty and has no .hb-root marker" "$out"
lacks "unmarked state root: nothing installed" "npm" "$(calls)"
run STUB_LS_PATH=/var/lib/agentd/browsers STUB_LS=$'.hb-root\ns1'
check "marked state root accepted" 0 "$rc"
run STUB_LS_PATH=/var/lib/agentd/browsers STUB_LS=$'x.hb-root\n.hb-rootx'
check "marker match is exact" 1 "$rc"
run STUB_FIND_LINK=/var/lib/agentd/browsers
check "symlinked state root refused" 1 "$rc"
has "symlinked state root message" "is a symlink; refusing" "$out"
lacks "symlinked state root: nothing installed" "npm" "$(calls)"
run STUB_LS_PATH=/var/lib/agentd/browsers STUB_LS=""
check "empty state root accepted" 0 "$rc"

# 6c. Tree check after install fails on a stray owner or writable file.
run STUB_FIND_DIR=/opt/agentd-browser STUB_FIND_BAD=/opt/agentd-browser/node_modules/evil.js
check "bad tools tree fails" 1 "$rc"
has "bad tree message" "evil.js" "$out"
lacks "bad tree: no state root" "install -d -m 0700" "$(calls)"

# 7. Existing install dirs must be root-owned and not group/other-writable.
run STUB_STAT_PATH=/opt/agentd-browser STUB_STAT="1001 755"
check "non-root-owned tools dir refused" 1 "$rc"
has "ownership message" "not owned by root" "$out"
lacks "refused before npx" "npx" "$(calls)"
run STUB_STAT_PATH=/opt/ms-playwright STUB_STAT="0 775"
check "group-writable browsers path refused" 1 "$rc"
has "writable message" "group- or other-writable" "$out"
run STUB_STAT_PATH=/opt/ms-playwright STUB_STAT="0 757"
check "other-writable browsers path refused" 1 "$rc"
run STUB_STAT_PATH=/opt/agentd-browser STUB_STAT="0 755"
check "root-owned 0755 tools dir accepted" 0 "$rc"

# 8. Version pins agree: install-host.sh, package.json, package-lock.json.
pin="$(sed -n 's/^PLAYWRIGHT_MCP_VERSION=//p' "$INSTALL")"
check "install-host pin" 0.0.86 "$pin"
lacks "no separate playwright pin" "PLAYWRIGHT_VERSION=" "$(cat "$INSTALL")"
check "lockfile pins playwright-core" "cli.js" "$(jq -r '.packages["node_modules/playwright-core"].bin["playwright-core"]' "$SKILL_DIR/package-lock.json")"
check "package.json pin is exact" "$pin" "$(jq -r '.dependencies["@playwright/mcp"]' "$SKILL_DIR/package.json")"
check "package.json private" true "$(jq -r '.private' "$SKILL_DIR/package.json")"
check "lockfile pin" "$pin" "$(jq -r '.packages["node_modules/@playwright/mcp"].version' "$SKILL_DIR/package-lock.json")"
check "lockfile bin name" "cli.js" "$(jq -r '.packages["node_modules/@playwright/mcp"].bin["playwright-mcp"]' "$SKILL_DIR/package-lock.json")"
has "mcp-server uses that bin" "node_modules/.bin/playwright-mcp" "$(cat "$SCRIPTS/mcp-server.sh")"

echo
if ((fails)); then echo "$fails test(s) failed"; exit 1; fi
echo "all tests passed"
