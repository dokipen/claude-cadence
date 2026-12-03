#!/usr/bin/env bash
# One-time host setup for headless-browser on a Linux agentd host.
# Run by an admin with sudo, never by an agent session. Idempotent.
#
# Usage: sudo bash install-host.sh [--user <agentd user>] [--browsers-path DIR]
#                                  [--tools-dir DIR] [--state-root DIR]
set -euo pipefail

# Exact pins come from ../package.json and ../package-lock.json, installed
# with `npm ci`; keep this in step with package.json. Chromium is installed by
# the playwright-core that lockfile pins (a 1.66 alpha, pulled in by
# @playwright/mcp 0.0.86), so the browser build matches the MCP and nothing
# is fetched with npx.
PLAYWRIGHT_MCP_VERSION=0.0.86
DEFAULT_STATE_ROOT=/var/lib/agentd/browsers
# Headed mode (HB_HEADED=1): Xvfb, xauth, x11vnc, and noVNC served by websockify.
HEADED_PACKAGES=(xvfb xauth openbox x11-utils x11vnc novnc websockify)

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SKILL_DIR="$(cd "$HERE/.." && pwd)"

os="$(uname -s)"
if [[ "$os" != Linux ]]; then
    echo "install-host.sh: nothing to do on $os"
    exit 0
fi

user=agentd
browsers_path=/opt/ms-playwright
tools_dir=/opt/agentd-browser
state_root="$DEFAULT_STATE_ROOT"

die() { echo "install-host.sh: $*" >&2; exit 1; }
need_val() { [[ $# -ge 2 && -n "$2" ]] || { echo "install-host.sh: $1 needs a value" >&2; exit 2; }; }
while (($#)); do
    case "$1" in
        --user) need_val "$@"; user="$2"; shift 2 ;;
        --browsers-path) need_val "$@"; browsers_path="$2"; shift 2 ;;
        --tools-dir) need_val "$@"; tools_dir="$2"; shift 2 ;;
        --state-root) need_val "$@"; state_root="$2"; shift 2 ;;
        -h|--help) sed -n '2,6p' "${BASH_SOURCE[0]}"; exit 0 ;;
        *) echo "install-host.sh: unknown option '$1'" >&2; exit 2 ;;
    esac
done

[[ "$(id -u)" == 0 ]] || die "run with sudo"

# plain_path LABEL DIR: no '.', '..' or empty components.
plain_path() {
    [[ "/$2/" != *"/../"* && "/$2/" != *"/./"* && "$2" != *//* ]] || die "$1 '$2' must not contain '.', '..' or '//'"
}

# check_install_dir LABEL DIR: DIR is a plain path under /opt/ or /usr/local/,
# not a standard system dir, and if it exists it is owned by root and not
# group- or other-writable.
check_install_dir() {
    local label="$1" d="$2" info uid mode
    [[ "$d" =~ ^/(opt|usr/local)/[A-Za-z0-9._/-]+$ ]] || die "$label '$d' must be a path under /opt/ or /usr/local/"
    plain_path "$label" "$d"
    case "$d" in
        /usr/local/bin|/usr/local/sbin|/usr/local/lib|/usr/local/lib64|/usr/local/share|/usr/local/include|/usr/local/etc|/usr/local/src)
            die "$label '$d' is a standard system dir; use a dedicated dir" ;;
    esac
    if info="$(stat -c '%u %a' "$d" 2>/dev/null)"; then
        uid="${info%% *}"; mode="${info##* }"
        [[ "$uid" == 0 ]] || die "$label $d exists and is not owned by root (uid $uid); refusing"
        (( (8#$mode & 8#022) == 0 )) || die "$label $d is group- or other-writable (mode $mode); refusing"
    fi
}
# check_state_root DIR: a plain path under /var/lib/ or /opt/. An existing
# non-empty dir must already carry browser.sh's .hb-root marker.
check_state_root() {
    local d="$1" entries
    [[ "$d" =~ ^/(var/lib|opt)/[A-Za-z0-9._-][A-Za-z0-9._/-]*$ ]] || die "--state-root '$d' must be a path under /var/lib/ or /opt/"
    plain_path --state-root "$d"
    [[ -z "$(find "$d" -maxdepth 0 -type l -print 2>/dev/null)" ]] || die "--state-root $d is a symlink; refusing"
    if entries="$(ls -A "$d" 2>/dev/null)" && [[ -n "$entries" ]]; then
        grep -qxF '.hb-root' <<< "$entries" || die "--state-root $d is not empty and has no .hb-root marker; refusing"
    fi
}

# check_tree DIR: nothing under DIR (symlinks aside: their mode is always 777)
# is owned by anyone but root or is group- or other-writable.
check_tree() {
    local bad
    bad="$(find "$1" ! -type l \( ! -user root -o -perm -0002 -o -perm -0020 \) -print 2>/dev/null)" || true
    [[ -z "$bad" ]] || die "$1 has files not owned by root or writable by group/other, e.g.:
$(sed -n '1,5p' <<< "$bad")"
}

browsers_path="${browsers_path%/}"
tools_dir="${tools_dir%/}"
state_root="${state_root%/}"
check_install_dir --browsers-path "$browsers_path"
check_install_dir --tools-dir "$tools_dir"
check_state_root "$state_root"

for tool in node npm; do
    command -v "$tool" >/dev/null 2>&1 || die "$tool not found on PATH; install Node.js first"
done
[[ -f "$SKILL_DIR/package.json" && -f "$SKILL_DIR/package-lock.json" ]] \
    || die "package.json / package-lock.json missing from $SKILL_DIR"

id "$user" >/dev/null 2>&1 || die "no such user '$user'"
group="$(id -gn "$user")"

echo "==> @playwright/mcp@$PLAYWRIGHT_MCP_VERSION into $tools_dir (npm ci from the committed lockfile)"
install -d -m 0755 -o root -g root "$tools_dir"
install -m 0644 -o root -g root "$SKILL_DIR/package.json" "$SKILL_DIR/package-lock.json" "$tools_dir/"
npm ci --ignore-scripts --no-audit --no-fund --prefix "$tools_dir"

echo "==> Chromium and system libraries (lockfile playwright-core) into $browsers_path"
PLAYWRIGHT_BROWSERS_PATH="$browsers_path" node "$tools_dir/node_modules/.bin/playwright-core" install --with-deps chromium

# Headed mode is optional: a failure here warns and the install goes on, so
# the permission checks and the state root below still happen.
echo "==> headed-mode packages: ${HEADED_PACKAGES[*]}"
if command -v apt-get >/dev/null 2>&1; then
    if ! DEBIAN_FRONTEND=noninteractive apt-get update \
        || ! DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "${HEADED_PACKAGES[@]}"; then
        echo "WARNING: apt-get could not install ${HEADED_PACKAGES[*]}; headed mode (HB_HEADED=1) will be unavailable until they are installed. Continuing." >&2
    fi
else
    echo "apt-get not found. For headed mode (HB_HEADED=1), install with your package manager: Xvfb, xauth, openbox, xprop, x11vnc, noVNC (vnc.html) and websockify (Debian names: ${HEADED_PACKAGES[*]})."
    if command -v pacman >/dev/null 2>&1; then
        echo "  Arch: pacman -Syu xorg-server-xvfb xorg-xauth openbox xorg-xprop x11vnc (extra), then the AUR package novnc (it pulls in the AUR websockify)."
        echo "  Without the AUR: pipx install websockify (then HB_WEBSOCKIFY=<path> if it is not on agentd's PATH) and"
        echo "  git clone https://github.com/novnc/noVNC <dir> (then HB_NOVNC_DIR=<dir>)."
    fi
fi

# The novnc package may ship its own proxy service on port 6080. Keep it off:
# browser.sh starts a per-session websockify on 127.0.0.1 instead.
novnc_state=""
if command -v systemctl >/dev/null 2>&1; then
    novnc_state="$(systemctl list-unit-files novnc.service 2>/dev/null | awk '$1 == "novnc.service" { print $2 }')" || true
fi
if [[ "$novnc_state" == masked ]]; then
    echo "==> novnc.service is already masked"
elif [[ -n "$novnc_state" ]]; then
    echo "==> disabling and masking novnc.service (browser.sh runs its own per-session noVNC proxy)"
    systemctl disable --now novnc.service || echo "WARNING: could not disable novnc.service" >&2
    systemctl mask novnc.service || echo "WARNING: could not mask novnc.service" >&2
fi

chmod -R a+rX "$browsers_path"
chmod -R a+rX "$tools_dir"
# Archive entries can carry group-write bits; strip them before the check.
chmod -R go-w "$browsers_path" "$tools_dir"
check_tree "$browsers_path"
check_tree "$tools_dir"

echo "==> state root $state_root (owner $user:$group, 0700)"
install -d -m 0700 -o "$user" -g "$group" "$state_root"
install -m 0600 -o "$user" -g "$group" /dev/null "$state_root/.hb-root"
if [[ "$state_root" != "$DEFAULT_STATE_ROOT" ]]; then
    echo "NOTE: $state_root is not the default. Set HB_STATE_ROOT=$state_root in /etc/agentd/env or in the MCP \"env\" object."
fi

cat <<'EOF'

Done. In /etc/agentd/config.yaml, add this argument to your existing Linux
profile `command`:
  --mcp-config '{"mcpServers":{"browser":{"command":"bash","args":["{{.PluginDir}}/skills/headless-browser/scripts/mcp-server.sh"],"env":{"AGENTD_SESSION_ID":"{{.SessionID}}"}}}}'
Write `command` as a folded block scalar (`command: >-`), not a double-quoted
YAML string: the JSON's double quotes clash with it. Put any HB_* override in
that "env" object or in /etc/agentd/env. See "Profile Wiring" in
skills/headless-browser/SKILL.md for a full YAML example.

Headed mode (Xvfb + noVNC takeover for file pickers, popups and dialogs) is
off by default. Enable it per profile with "HB_HEADED":"1" in that "env"
object. See "Headed Mode (noVNC)" in SKILL.md.
EOF
