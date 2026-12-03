#!/usr/bin/env bash
# Tests for autodeploy/agent-hub-autodeploy.sh (#809) with systemctl, runuser,
# id, chown, install, curl and sleep stubbed on PATH. Nothing touches systemd
# or the installed hub: the "installed binary" and spool live in a temp dir.
#
# The systemctl stub simulates the hub: on restart it runs the installed
# binary's --version and records it as the running version, which the curl
# stub serves as /api/v1/version. STUB_BROKEN_VERSION makes a hub of that
# version come up unhealthy (curl fails).
#
# Usage: bash services/agent-hub/install/test-autodeploy.sh
set -uo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPT="$HERE/autodeploy/agent-hub-autodeploy.sh"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
STUBS="$TMP/stubs"; mkdir -p "$STUBS"
CALLS="$TMP/calls"

SHA_NEW="0123456789abcdef0123456789abcdef01234567"
SHA_OLD="fedcba9876543210fedcba9876543210fedcba98"

cat > "$STUBS/systemctl" <<'EOF'
#!/usr/bin/env bash
echo "systemctl $*" >> "$CALLS"
case "$1" in
  show) echo "svcuser" ;;
  restart)
    v="$("$AUTODEPLOY_BINARY" --version 2>/dev/null)"
    if [[ -n "${STUB_BROKEN_VERSION:-}" && "$v" == "$STUB_BROKEN_VERSION" ]]; then v=""; fi
    printf '%s' "$v" > "$STATE/running" ;;
esac
exit 0
EOF
cat > "$STUBS/runuser" <<'EOF'
#!/usr/bin/env bash
# runuser -u <user> -- cmd...: record, then run as the current user.
echo "runuser $*" >> "$CALLS"
shift 3
exec "$@"
EOF
cat > "$STUBS/id" <<'EOF'
#!/usr/bin/env bash
echo "svcgroup"
EOF
cat > "$STUBS/chown" <<'EOF'
#!/usr/bin/env bash
echo "chown $*" >> "$CALLS"
EOF
cat > "$STUBS/install" <<'EOF'
#!/usr/bin/env bash
# install -m MODE -o U -g G -- SRC DST: drop the ownership, keep the copy.
echo "install $*" >> "$CALLS"
mode=""; args=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    -m) mode="$2"; shift 2 ;;
    -o|-g) shift 2 ;;
    --) shift ;;
    *) args+=("$1"); shift ;;
  esac
done
cp -- "${args[0]}" "${args[1]}" && chmod "$mode" "${args[1]}"
EOF
cat > "$STUBS/curl" <<'EOF'
#!/usr/bin/env bash
v="$(cat "$STATE/running" 2>/dev/null)"
[[ -n "$v" ]] || exit 7
printf '{"version":"%s"}' "$v"
EOF
cat > "$STUBS/sleep" <<'EOF'
#!/usr/bin/env bash
exit 0
EOF
chmod +x "$STUBS"/*

fails=0
check() { # name expected actual
    if [[ "$2" == "$3" ]]; then echo "ok   - $1"; else echo "FAIL - $1: expected [$2] got [$3]"; fails=$((fails + 1)); fi
}
has()   { if [[ "$3" == *"$2"* ]]; then echo "ok   - $1"; else echo "FAIL - $1: [$2] not in [$3]"; fails=$((fails + 1)); fi; }
lacks() { if [[ "$3" != *"$2"* ]]; then echo "ok   - $1"; else echo "FAIL - $1: [$2] found"; fails=$((fails + 1)); fi; }

# fake_hub <path> <version>: a "binary" that prints its version.
fake_hub() { printf '#!/usr/bin/env bash\n[[ "$1" == --version ]] && echo %s\n' "$2" > "$1"; chmod 755 "$1"; }

reset() {
    rm -rf "$TMP/root"; : > "$CALLS"
    ROOT="$TMP/root"; SPOOL="$ROOT/spool"; BIN="$ROOT/bin/agent-hub"; STATE="$ROOT/state"
    mkdir -p "$SPOOL/releases" "$ROOT/bin" "$STATE"
    fake_hub "$BIN" "${SHA_OLD:0:12}"
    printf '%s' "${SHA_OLD:0:12}" > "$STATE/running"
}
# stage <sha> <reported version>
stage() { mkdir -p "$SPOOL/releases/$1"; fake_hub "$SPOOL/releases/$1/agent-hub" "$2"; printf '%s' "$1" > "$SPOOL/request"; }

run() {
    rc=0
    out="$(env PATH="$STUBS:$PATH" CALLS="$CALLS" STATE="$STATE" \
        AUTODEPLOY_SPOOL="$SPOOL" AUTODEPLOY_UNIT=qa-hub AUTODEPLOY_BINARY="$BIN" \
        AUTODEPLOY_HEALTH_URL=http://127.0.0.1:1/api/v1/version AUTODEPLOY_HEALTH_TIMEOUT=2 \
        "$@" bash "$SCRIPT" 2>&1)" || rc=$?
}
status() { cat "$SPOOL/status" 2>/dev/null; }
installed() { "$BIN" --version; }

# 1. Happy path: installs, keeps .prev, restarts, reports ok.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"
run
check "deploy exit" 0 "$rc"
has "status ok" '"state":"ok"' "$(status)"
has "status names sha" "\"sha\":\"$SHA_NEW\"" "$(status)"
check "new binary installed" "${SHA_NEW:0:12}" "$(installed)"
check "previous kept" "${SHA_OLD:0:12}" "$("$BIN.prev" --version)"
has "hub restarted" "systemctl restart qa-hub" "$(cat "$CALLS")"
has "release read as the service user" "runuser -u svcuser -- cat -- $SPOOL/releases/$SHA_NEW/agent-hub" "$(cat "$CALLS")"
has "version checked as the service user" "runuser -u svcuser -- timeout 10" "$(cat "$CALLS")"
check "status readable by the runner" "644" "$(stat -f %Lp "$SPOOL/status" 2>/dev/null || stat -c %a "$SPOOL/status")"
check "no stage dir left" "" "$(find "$ROOT/bin" -name '.agent-hub-stage.*')"

# 2. Request that is not a sha: refused, nothing changed.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"; printf 'main; rm -rf /' > "$SPOOL/request"
run
check "bad request exit" 1 "$rc"
has "bad request status" '"state":"failed"' "$(status)"
has "bad request status has no sha" '"sha":""' "$(status)"
lacks "bad request content not echoed" "rm -rf" "$(status)$out"
check "bad request: binary unchanged" "${SHA_OLD:0:12}" "$(installed)"
lacks "bad request: no restart" "restart" "$(cat "$CALLS")"

# 3. Request is a symlink: refused.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"; printf '%s' "$SHA_NEW" > "$TMP/req"; ln -sf "$TMP/req" "$SPOOL/request"
run
check "symlink request exit" 1 "$rc"
has "symlink request status" "not a regular file" "$(status)"

# 4. Release reports a different sha: refused.
reset; stage "$SHA_NEW" "abcdef123456"
run
check "mismatched version exit" 1 "$rc"
has "mismatched version status" "does not report the requested sha" "$(status)"
check "mismatched: binary unchanged" "${SHA_OLD:0:12}" "$(installed)"
lacks "mismatched: no restart" "restart" "$(cat "$CALLS")"

# 5. Dirty build: refused.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}-dirty"
run
check "dirty build exit" 1 "$rc"
check "dirty: binary unchanged" "${SHA_OLD:0:12}" "$(installed)"

# 6. Release missing: refused.
reset; printf '%s' "$SHA_NEW" > "$SPOOL/request"
run
check "missing release exit" 1 "$rc"
has "missing release status" "missing or unreadable" "$(status)"

# 7. New hub unhealthy: previous restored and restarted.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"
run STUB_BROKEN_VERSION="${SHA_NEW:0:12}"
check "unhealthy exit" 1 "$rc"
has "unhealthy status" '"state":"rolled-back"' "$(status)"
check "previous binary restored" "${SHA_OLD:0:12}" "$(installed)"
check "restarted twice (deploy, rollback)" 2 "$(grep -c 'systemctl restart qa-hub' "$CALLS")"
check "old hub running again" "${SHA_OLD:0:12}" "$(cat "$STATE/running")"

# 8. Hub unit without a non-root User: refused before anything is copied.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"
sed -i.bak 's/echo "svcuser"/echo ""/' "$STUBS/systemctl"
run
sed -i.bak 's/echo ""/echo "svcuser"/' "$STUBS/systemctl"; rm -f "$STUBS/systemctl.bak"
check "no service user exit" 1 "$rc"
has "no service user status" "no non-root User" "$(status)"

if [[ $fails -eq 0 ]]; then echo "all passed"; else echo "$fails failed"; exit 1; fi
