#!/usr/bin/env bash
# Tests for autodeploy/agent-hub-autodeploy.sh (#809) with systemctl, runuser,
# timeout, id, chown, install, curl and sleep stubbed on PATH. Nothing touches
# systemd or the installed hub: the "installed binary" and the spool live in a
# temp dir, and AUTODEPLOY_TRUSTED_UID is this user's uid instead of root's.
# Portable to GNU/Linux (CI) and macOS.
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
SHA_NEXT="1111111111111111111111111111111111111111"
SHA_OLD="fedcba9876543210fedcba9876543210fedcba98"

cat > "$STUBS/systemctl" <<'EOF'
#!/usr/bin/env bash
echo "systemctl $*" >> "$CALLS"
case "$1" in
  show) echo "${STUB_SVC_USER-svcuser}" ;;
  restart)
    if [[ -n "${STUB_KILL_ON_RESTART:-}" ]]; then
        # Simulate systemd killing the deploy (TimeoutStartSec) mid-restart;
        # STUB_KILL_ON_RESTART=always signals on the rollback restart too.
        if [[ "$STUB_KILL_ON_RESTART" == always || ! -e "$STATE/killed" ]]; then
            : > "$STATE/killed"
            kill -TERM "$STUB_SCRIPT_PID"; exit 1
        fi
    fi
    v="$("$AUTODEPLOY_BINARY" --version 2>/dev/null)"
    if [[ -n "${STUB_BROKEN_VERSION:-}" && "$v" == "$STUB_BROKEN_VERSION" ]]; then v=""; fi
    printf '%s' "$v" > "$STATE/running"
    # A newer request lands while this deploy runs (once).
    if [[ -n "${STUB_NEW_REQUEST:-}" && ! -e "$STATE/new-request-sent" ]]; then
        : > "$STATE/new-request-sent"
        printf '%s' "$STUB_NEW_REQUEST" > "$AUTODEPLOY_SPOOL/inbox/request"
    fi ;;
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
cat > "$STUBS/timeout" <<'EOF'
#!/usr/bin/env bash
shift
exec "$@"
EOF
cat > "$STUBS/id" <<'EOF'
#!/usr/bin/env bash
echo "runnergroup"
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
    ROOT="$TMP/root"; SPOOL="$ROOT/spool"; INBOX="$SPOOL/inbox"; BIN="$ROOT/bin/agent-hub"; STATE="$ROOT/state"
    mkdir -p "$INBOX/releases" "$ROOT/bin" "$STATE"
    chmod 755 "$SPOOL" "$ROOT/bin"
    fake_hub "$BIN" "${SHA_OLD:0:12}"
    printf '%s' "${SHA_OLD:0:12}" > "$STATE/running"
}
# stage <sha> <reported version> [--no-request]
stage() {
    mkdir -p "$INBOX/releases/$1"; fake_hub "$INBOX/releases/$1/agent-hub" "$2"
    [[ "${3:-}" == --no-request ]] || printf '%s %s' "$1" "$TOKEN" > "$INBOX/request"
}

run() {
    rc=0
    # Run in the background so the systemctl stub can signal it.
    env PATH="$STUBS:$PATH" CALLS="$CALLS" STATE="$STATE" \
        AUTODEPLOY_SPOOL="$SPOOL" AUTODEPLOY_RUNNER_USER=runner AUTODEPLOY_UNIT=qa-hub \
        AUTODEPLOY_BINARY="$BIN" AUTODEPLOY_HEALTH_URL=http://127.0.0.1:1/api/v1/version \
        AUTODEPLOY_HEALTH_TIMEOUT=2 AUTODEPLOY_TRUSTED_UID="$(id -u)" \
        "$@" bash -c 'export STUB_SCRIPT_PID=$$; exec bash "$0"' "$SCRIPT" > "$TMP/out" 2>&1 &
    wait $! || rc=$?
    out="$(cat "$TMP/out")"
}
status() { cat "$SPOOL/status" 2>/dev/null; }
result() { cat "$SPOOL/results/$1-$2" 2>/dev/null; } # <sha> <token>
TOKEN="100-1"
installed() { "$BIN" --version; }
perm() { find "$1" -maxdepth 0 -perm "$2" | grep -c .; }

# 1. Happy path: installs, keeps .prev, restarts, reports ok.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"
run
check "deploy exit" 0 "$rc"
has "status ok" '"state":"ok"' "$(status)"
has "status names sha" "\"sha\":\"$SHA_NEW\"" "$(status)"
check "new binary installed" "${SHA_NEW:0:12}" "$(installed)"
check "previous kept" "${SHA_OLD:0:12}" "$("$BIN.prev" --version)"
has "hub restarted" "systemctl restart qa-hub" "$(cat "$CALLS")"
has "request read as the runner" "runuser -u runner -- timeout 5 head -c 128 -- $INBOX/request" "$(cat "$CALLS")"
has "per-request result ok" '"state":"ok"' "$(result "$SHA_NEW" "$TOKEN")"
has "result names the token" "\"token\":\"$TOKEN\"" "$(result "$SHA_NEW" "$TOKEN")"
has "release read as the runner" "runuser -u runner -- timeout 60 head -c 209715201 -- $INBOX/releases/$SHA_NEW/agent-hub" "$(cat "$CALLS")"
has "version checked as the runner" "runuser -u runner -- timeout 10" "$(cat "$CALLS")"
check "status is 0644" 1 "$(perm "$SPOOL/status" 644)"
check "status written in the spool, not the inbox" "" "$(find "$INBOX" -name 'status' -o -name '.status.*')"
check "no stage dir left" "" "$(find "$ROOT/bin" -name '.agent-hub-stage.*')"

# 2. Request that is not a sha: refused, nothing changed.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"; printf 'main; rm -rf /' > "$INBOX/request"
run
check "bad request exit" 1 "$rc"
has "bad request status" '"state":"failed"' "$(status)"
has "bad request status has no sha" '"sha":""' "$(status)"
check "bad request status is valid JSON" ok "$(python3 -c 'import json,sys; json.load(sys.stdin); print("ok")' < "$SPOOL/status" 2>&1)"
lacks "bad request content not echoed" "rm -rf" "$(status)$out"
check "bad request: binary unchanged" "${SHA_OLD:0:12}" "$(installed)"
lacks "bad request: no restart" "restart" "$(cat "$CALLS")"

# 3. Release reports a different sha: refused.
reset; stage "$SHA_NEW" "abcdef123456"
run
check "mismatched version exit" 1 "$rc"
has "mismatched version status" "does not report the requested sha" "$(status)"
check "mismatched: binary unchanged" "${SHA_OLD:0:12}" "$(installed)"
lacks "mismatched: no restart" "restart" "$(cat "$CALLS")"

# 4. Dirty build: refused.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}-dirty"
run
check "dirty build exit" 1 "$rc"
check "dirty: binary unchanged" "${SHA_OLD:0:12}" "$(installed)"

# 5. Release missing: refused.
reset; printf '%s %s' "$SHA_NEW" "$TOKEN" > "$INBOX/request"
run
check "missing release exit" 1 "$rc"
has "missing release status" "missing or unreadable" "$(status)"

# 6. New hub unhealthy: previous restored, restarted and checked.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"
run STUB_BROKEN_VERSION="${SHA_NEW:0:12}"
check "unhealthy exit" 1 "$rc"
has "unhealthy status" '"state":"rolled-back"' "$(status)"
check "previous binary restored" "${SHA_OLD:0:12}" "$(installed)"
check "restarted twice (deploy, rollback)" 2 "$(grep -c 'systemctl restart qa-hub' "$CALLS")"
check "old hub running again" "${SHA_OLD:0:12}" "$(cat "$STATE/running")"

# 7. Hub unit without a non-root User: refused.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"
run STUB_SVC_USER=
check "no service user exit" 1 "$rc"
has "no service user status" "no non-root User" "$(status)"

# 8. Spool group/other-writable: refused before reading anything.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"; chmod 777 "$SPOOL"
run
check "writable spool exit" 1 "$rc"
lacks "writable spool: request not read" "head -c 128" "$(cat "$CALLS")"
chmod 755 "$SPOOL"

# 9. Binary dir writable by others: refused.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"; chmod 777 "$ROOT/bin"
run
check "writable bin dir exit" 1 "$rc"
has "writable bin dir status" "binary directory is not root-only" "$(status)"
has "writable bin dir: per-request result" '"state":"failed"' "$(result "$SHA_NEW" "$TOKEN")"
chmod 755 "$ROOT/bin"

# 10. Current hub unhealthy: .prev is not overwritten with it.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"
fake_hub "$BIN.prev" "aaaaaaaaaaaa"; : > "$STATE/running"
run
check "unhealthy current: deploy exit" 0 "$rc"
check "unhealthy current: .prev kept" "aaaaaaaaaaaa" "$("$BIN.prev" --version)"

# 11. Same binary already installed and healthy: no restart.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"
cp "$INBOX/releases/$SHA_NEW/agent-hub" "$BIN"; printf '%s' "${SHA_NEW:0:12}" > "$STATE/running"
fake_hub "$BIN.prev" "${SHA_OLD:0:12}"
run
check "already deployed exit" 0 "$rc"
has "already deployed status" "already deployed" "$(status)"
lacks "already deployed: no restart" "restart" "$(cat "$CALLS")"
check "already deployed: .prev untouched" "${SHA_OLD:0:12}" "$("$BIN.prev" --version)"

# 12. Killed during the restart (e.g. TimeoutStartSec): previous restored.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"
run STUB_KILL_ON_RESTART=1
check "killed exit non-zero" 1 "$([[ $rc -ne 0 ]] && echo 1 || echo 0)"
has "killed status" '"state":"rolled-back"' "$(status)"
has "killed status message" "deploy aborted" "$(status)"
check "killed: previous binary restored" "${SHA_OLD:0:12}" "$(installed)"
check "killed: old hub running again" "${SHA_OLD:0:12}" "$(cat "$STATE/running")"

# 12b. Signalled again during the rollback: cleanup still completes.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"
run STUB_KILL_ON_RESTART=always
has "re-signalled status" '"state":"rolled-back"' "$(status)"
check "re-signalled: previous binary restored" "${SHA_OLD:0:12}" "$(installed)"

# 13. A newer request lands during the deploy: deployed next.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"; stage "$SHA_NEXT" "${SHA_NEXT:0:12}" --no-request
run STUB_NEW_REQUEST="$SHA_NEXT 101-1"
check "queued request exit" 0 "$rc"
has "queued request: final status names it" "\"sha\":\"$SHA_NEXT\"" "$(status)"
has "queued request: ok" '"state":"ok"' "$(result "$SHA_NEXT" 101-1)"
has "queued request: first result kept" '"state":"ok"' "$(result "$SHA_NEW" "$TOKEN")"
check "queued request installed" "${SHA_NEXT:0:12}" "$(installed)"
has "queued request: second pass logged" "pass 2" "$out"

# 14. A request lands during a deploy that fails: still handled next.
reset; stage "$SHA_NEW" "abcdef123456"; stage "$SHA_NEXT" "${SHA_NEXT:0:12}" --no-request
# The mismatch fails before any restart, so queue the next request up front
# via the version check: swap the request as the runner reads the release.
cat > "$INBOX/releases/$SHA_NEW/agent-hub" <<EOF
#!/usr/bin/env bash
printf '%s 102-1' "$SHA_NEXT" > "$INBOX/request"
echo abcdef123456
EOF
run
check "queued after failure: exit" 0 "$rc"
has "queued after failure: first failed" '"state":"failed"' "$(result "$SHA_NEW" "$TOKEN")"
has "queued after failure: second ok" '"state":"ok"' "$(result "$SHA_NEXT" 102-1)"
check "queued after failure: installed" "${SHA_NEXT:0:12}" "$(installed)"

# 15. Re-run of the same sha (new token): gets its own result.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"; run
TOKEN="100-2"; stage "$SHA_NEW" "${SHA_NEW:0:12}"; run
has "re-run: own result" "already deployed" "$(result "$SHA_NEW" 100-2)"
has "re-run: earlier result kept" '"message":"deployed"' "$(result "$SHA_NEW" 100-1)"
TOKEN="100-1"

# 16. Oversized release: refused.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"
run AUTODEPLOY_MAX_RELEASE_BYTES=10
check "oversized exit" 1 "$rc"
has "oversized status" "too large" "$(status)"
check "oversized: binary unchanged" "${SHA_OLD:0:12}" "$(installed)"

# 17. Request without a token: refused.
reset; stage "$SHA_NEW" "${SHA_NEW:0:12}"; printf '%s' "$SHA_NEW" > "$INBOX/request"
run
check "tokenless exit" 1 "$rc"
lacks "tokenless: no restart" "restart" "$(cat "$CALLS")"

if [[ $fails -eq 0 ]]; then echo "all passed"; else echo "$fails failed"; exit 1; fi
