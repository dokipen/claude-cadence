#!/usr/bin/env bash
# Tests for install.sh's health_check (#796): it must ask launchd/systemd for the
# service's own pid, so live `agentd __pty-holder` processes (comm `agentd`)
# never make a stopped or crash-looping agentd look healthy.
# launchctl, systemctl, pgrep and sleep are stubbed on PATH, so nothing touches
# a real agentd. Run: bash install/test-install.sh
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

fails=0
check() { # desc expected actual
    if [[ "$2" == "$3" ]]; then echo "ok   - $1"; else echo "FAIL - $1: expected [$2] got [$3]"; fails=$((fails + 1)); fi
}
has() { # desc needle haystack
    if [[ "$3" == *"$2"* ]]; then echo "ok   - $1"; else echo "FAIL - $1: [$2] not in:"; printf '%s\n' "$3" | sed 's/^/      /'; fails=$((fails + 1)); fi
}

# --- stubs ---
# STUB_LAUNCHD: absent (job not loaded) | nopid (loaded, not running) | pid
# STUB_ACTIVE:  yes | no;  STUB_MAINPID: value printed for MainPID
STUBS="$TMP/stubs"
mkdir -p "$STUBS"
cat > "$STUBS/launchctl" <<'EOF'
#!/usr/bin/env bash
[[ "$1" == print ]] || exit 0
# Only the agentd job in the user's gui domain answers.
[[ "$2" == "gui/$(id -u)/com.cadence.agentd" ]] || { echo "Bad request: $2" >&2; exit 113; }
case "${STUB_LAUNCHD:-absent}" in
    absent) echo "Could not find service" >&2; exit 113 ;;
    nopid)  printf '%s\n' "gui/501/com.cadence.agentd = {" "	state = waiting" "	last exit code = 9" "}" ;;
    pid)    printf '%s\n' "gui/501/com.cadence.agentd = {" "	state = running" "	pid = 4242" "}" ;;
esac
EOF
cat > "$STUBS/systemctl" <<'EOF'
#!/usr/bin/env bash
# Only the agentd unit answers; anything else is an unknown unit.
[[ "${*: -1}" == agentd ]] || exit 4
case "$1" in
    is-active) [[ "${STUB_ACTIVE:-no}" == yes ]] ;;
    show)      [[ "$*" == "show -p MainPID agentd" ]] && echo "MainPID=${STUB_MAINPID:-0}" ;;
esac
EOF
# PTY holders are always alive: the old `pgrep -x agentd` check would pass.
printf '#!/usr/bin/env bash\necho 999\nexit 0\n' > "$STUBS/pgrep"
printf '#!/usr/bin/env bash\nexit 0\n' > "$STUBS/sleep"
chmod +x "$STUBS"/*

# Canary: stubs win on PATH.
check "launchctl stub on PATH" "ok" "$(PATH="$STUBS:$PATH" STUB_LAUNCHD=pid bash -c 'launchctl print "gui/$(id -u)/com.cadence.agentd" | grep -q "pid = 4242" && echo ok')"
check "systemctl stub on PATH" "MainPID=4242" "$(PATH="$STUBS:$PATH" STUB_MAINPID=4242 systemctl show -p MainPID agentd)"

run_health() { # os, then VAR=value stub settings; prints "<rc>|<output>"
    local os="$1"; shift
    local out rc=0
    out="$(env PATH="$STUBS:$PATH" AGENTD_LOG_DIR="$TMP/logs" "$@" bash -c '
        source "$1"
        health_check "$2"
    ' _ "$HERE/install.sh" "$os" 2>&1)" || rc=$?
    printf '%s|%s' "$rc" "$out"
}

r="$(run_health darwin STUB_LAUNCHD=nopid)"
check "darwin: holders alive, job loaded without pid -> fails" "1" "${r%%|*}"
has "darwin: no pid warns" "Could not verify service health" "$r"

r="$(run_health darwin STUB_LAUNCHD=absent)"
check "darwin: holders alive, job not loaded -> fails" "1" "${r%%|*}"

r="$(run_health darwin STUB_LAUNCHD=pid)"
check "darwin: job has pid -> passes" "0" "${r%%|*}"
has "darwin: pid reports running" "Service is running." "$r"

r="$(run_health linux STUB_ACTIVE=no STUB_MAINPID=0)"
check "linux: holders alive, unit inactive -> fails" "1" "${r%%|*}"
has "linux: inactive warns" "Could not verify service health" "$r"

r="$(run_health linux STUB_ACTIVE=yes STUB_MAINPID=0)"
check "linux: active but MainPID 0 -> fails" "1" "${r%%|*}"

r="$(run_health linux STUB_ACTIVE=yes STUB_MAINPID=4242)"
check "linux: active with MainPID -> passes" "0" "${r%%|*}"
has "linux: MainPID reports running" "Service is running." "$r"

# Sourcing must not run the installer.
out="$(PATH="$STUBS:$PATH" bash -c 'source "$1"; echo sourced' _ "$HERE/install.sh" 2>&1 </dev/null)"
check "sourcing install.sh does not run main" "sourced" "$out"

# The systemd unit renders every placeholder, __ENV_PATH__ included (#799): an
# unrendered EnvironmentFile=-__ENV_PATH__ is a relative path systemd ignores.
unit="$(bash -c '
    source "$1"
    INSTALL_DIR=/usr/local/bin BINARY_NAME=agentd CLEANUP_BINARY_NAME=agentd-cleanup
    AGENTD_CONFIG_DIR=/etc/agentd AGENTD_USER=u AGENTD_GROUP=g
    AGENTD_ROOT_DIR=/var/lib/agentd AGENTD_LOG_DIR=/var/log/agentd DAEMON_PATH=/usr/bin
    render_template "$2" /dev/stdout
' _ "$HERE/install.sh" "$HERE/agentd.service.tmpl" 2>&1)"
has "systemd unit: EnvironmentFile rendered" "EnvironmentFile=-/etc/agentd/env" "$unit"
check "systemd unit: no placeholders left" 0 "$(printf '%s\n' "$unit" | grep -c '__[A-Z_]*__' || true)"

# The cleanup script is found in this repo's skills/project-ops/scripts (#801):
# the path used to resolve one directory above the repo root. sudo is stubbed
# to log its arguments, so nothing is installed.
printf '#!/usr/bin/env bash\necho "sudo $*" >> "$SUDO_LOG"\n' > "$STUBS/sudo"
chmod +x "$STUBS/sudo"
out="$(env PATH="$STUBS:$PATH" SUDO_LOG="$TMP/sudo.log" bash -c '
    source "$1"
    INSTALL_DIR=/usr/local/bin CLEANUP_BINARY_NAME=agentd-cleanup
    install_cleanup_binary
' _ "$HERE/install.sh" 2>&1)" || true
has "cleanup script found in the repo" "Cleanup script installed" "$out"
has "cleanup script copied from skills/project-ops" "skills/project-ops/scripts/cleanup-worktrees-scheduled.sh /usr/local/bin/agentd-cleanup" "$(cat "$TMP/sudo.log" 2>/dev/null)"

# is_lan_url resolves hostnames (#801): a public-looking name that resolves to a
# LAN address still needs the macOS Local Network permission. The resolver is
# stubbed: STUB_IPS is what every lookup returns.
cat > "$STUBS/dscacheutil" <<'EOF'
#!/usr/bin/env bash
for ip in $STUB_IPS; do
    if [[ "$ip" == *:* ]]; then echo "ipv6_address: $ip"; else echo "ip_address: $ip"; fi
done
EOF
cat > "$STUBS/getent" <<'EOF'
#!/usr/bin/env bash
for ip in $STUB_IPS; do echo "$ip STREAM ${*: -1}"; done
EOF
chmod +x "$STUBS/dscacheutil" "$STUBS/getent"
lan() { # url, then VAR=value stub settings; prints lan|wan
    local url="$1"; shift
    env PATH="$STUBS:$PATH" "$@" bash -c 'source "$1"; is_lan_url "$2" && echo lan || echo wan' _ "$HERE/install.sh" "$url"
}
check "literal RFC 1918 IP is LAN" "lan" "$(lan wss://192.168.1.5:8080/ws/agent STUB_IPS=)"
check ".local name is LAN" "lan" "$(lan wss://hub.local/ws/agent STUB_IPS=)"
check "hostname resolving to 192.168.x is LAN" "lan" "$(lan wss://cadence.example.com/ws/agent STUB_IPS=192.168.1.20)"
check "hostname resolving to 10.x is LAN" "lan" "$(lan wss://cadence.example.com:443/ws/agent STUB_IPS=10.0.0.7)"
check "hostname resolving to 172.16-31.x is LAN" "lan" "$(lan https://cadence.example.com STUB_IPS=172.20.1.1)"
check "hostname resolving to IPv6 ULA is LAN" "lan" "$(lan wss://cadence.example.com/ws/agent STUB_IPS=fd12:3456::1)"
check "hostname resolving to public IP is not LAN" "wan" "$(lan wss://cadence.example.com/ws/agent STUB_IPS=203.0.113.9)"
check "172.32.x is not LAN" "wan" "$(lan wss://cadence.example.com/ws/agent STUB_IPS=172.32.0.1)"
check "unresolvable hostname is not LAN" "wan" "$(lan wss://cadence.example.com/ws/agent STUB_IPS=)"

if [[ $fails -gt 0 ]]; then echo "$fails failure(s)"; exit 1; fi
echo "all passed"
