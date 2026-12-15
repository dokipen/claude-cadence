#!/usr/bin/env bash
# Tests for deploy.sh's --detach path, self-kill guard, sandbox overrides and
# macOS code signing.
# deploy.sh runs from a copy of the service tree under a temp dir; launchctl,
# systemd-run, systemctl, ssh, sudo, scp, pgrep, pkill, make, mv, cp, rm,
# codesign and security are stubbed on PATH
# (a canary checks this first), so nothing touches a real agentd.
# Run: bash install/test-deploy.sh
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TMP="$(mktemp -d)"
trap 'chmod -R u+w "$TMP" 2>/dev/null; rm -rf "$TMP"' EXIT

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
# GNU first: GNU `stat -f` succeeds (it prints filesystem info), BSD `stat -c` fails.
mode() { stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1"; }
inode() { stat -c %i "$1" 2>/dev/null || stat -f %i "$1"; }
exists() { if [[ -e "$1" ]]; then echo yes; else echo no; fi; }

# --- service tree copy (SERVICE_DIR for the script under test) ---
SVC="$TMP/svc"
mkdir -p "$SVC/install"
cp "$HERE/deploy.sh" "$HERE/lib-sessions.sh" "$SVC/install/"
cp "$HERE/../config.example.yaml" "$SVC/"
DEPLOY="$SVC/install/deploy.sh"

# --- stubs ---
STUBS="$TMP/stubs"
CALLS="$TMP/calls"
mkdir -p "$STUBS"
cat > "$STUBS/launchctl" <<'EOF'
#!/usr/bin/env bash
echo "launchctl $*" >> "$CALLS"
case "$1" in
    print)
        if [[ "$2" == */com.cadence.agentd-test && -n "${STUB_AGENTD_PRINT:-}" ]]; then
            printf '%s\n' "$STUB_AGENTD_PRINT"; exit 0
        fi
        [[ "$2" == */com.cadence.agentd-deploy-test && -n "${STUB_PRINT:-}" ]] || exit 113
        printf '%s\n' "$STUB_PRINT" ;;
    bootstrap)
        [[ "$3" == *agentd-deploy-test.plist ]] && cp "$3" "$CALLS.plist"
        [[ -z "${STUB_BOOTSTRAP_FAIL:-}" ]] || exit 5
        # agentd's own plist refused (e.g. the job is still loaded)
        if [[ "$3" == *com.cadence.agentd-test.plist && -n "${STUB_AGENTD_BOOTSTRAP_FAIL:-}" ]]; then exit 5; fi ;;
esac
exit 0
EOF
cat > "$STUBS/systemd-run" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "systemd-run" "$@" >> "$CALLS"
EOF
cat > "$STUBS/systemctl" <<'EOF'
#!/usr/bin/env bash
echo "systemctl $*" >> "$CALLS"
printf '%s' "${STUB_ACTIVE_UNITS:-}"
EOF
cat > "$STUBS/ssh" <<'EOF'
#!/usr/bin/env bash
echo "ssh $*" >> "$CALLS"
# Commands on the agentd unit or its drop-ins really run, against a fake remote
# root ($REMOTE_ROOT/etc/systemd/system) with sudo stubbed, so tests see the
# files a re-run leaves behind (#799). The remote command is the last argument.
# Any command naming those paths runs here, so keep that the only remote use
# of them. Without REMOTE_ROOT the rewrite would be a no-op: refuse instead.
if [[ "${*: -1}" == *"/etc/systemd/system/agentd.service"* ]]; then
    : "${REMOTE_ROOT:?ssh stub: REMOTE_ROOT unset}"
    cmd="${*: -1}"
    exec bash -c "${cmd//\/etc\/systemd\/system/$REMOTE_ROOT/etc/systemd/system}"
fi
# drain piped input (run() gives deploy.sh /dev/null as stdin)
cat > /dev/null
# the live-session probe arrives on stdin as "bash -s"
if [[ "$*" == *"bash -s"* ]]; then
    [[ -z "${STUB_SSH_PROBE_FAIL:-}" ]] || exit 3   # e.g. sudo failed on the host
    printf '%s' "${STUB_SSH_LIVE:-}"
fi
# The hub's env file is 0600 root (#809): only a sudo read gets the token.
if [[ "${*: -1}" == *"sudo -n grep '^HUB_AGENT_TOKEN=' /etc/agent-hub/env"* ]]; then
    [[ -z "${STUB_SSH_TOKEN_FAIL:-}" ]] || exit 1   # e.g. sudo -n needs a password
    echo "tok-from-hub"
fi
exit 0
EOF
cat > "$STUBS/sudo" <<'EOF'
#!/usr/bin/env bash
echo "sudo $*" >> "$CALLS"
# Reached from the ssh stub's fake-root branch and from local-mode adopt
# installs into a root-owned dir (#810).
: "${REMOTE_ROOT:?sudo stub: REMOTE_ROOT unset}"
[[ -z "${STUB_SUDO_FAIL:-}" ]] || exit 1   # e.g. sudo -n needing a password
if [[ "$1" == -n ]]; then
    [[ -z "${STUB_SUDO_N_FAIL:-}" ]] || exit 1   # no cached credentials; a prompt could still work
    shift
fi
if [[ "$1" == -v ]]; then
    [[ -z "${STUB_SUDO_V_FAIL:-}" ]] || exit 1   # wrong password / cancelled
    exit 0
fi
# Emulate root writing into a non-writable dir: open it for the command only.
if [[ -n "${STUB_SUDO_RW_DIR:-}" ]]; then
    chmod u+w "$STUB_SUDO_RW_DIR"
    rc=0; "$@" || rc=$?
    chmod u-w "$STUB_SUDO_RW_DIR"
    exit "$rc"
fi
exec "$@"
EOF
cat > "$STUBS/scp" <<'EOF'
#!/usr/bin/env bash
echo "scp $*" >> "$CALLS"
EOF
cat > "$STUBS/pgrep" <<'EOF'
#!/usr/bin/env bash
echo "pgrep $*" >> "$CALLS"
[[ -z "${STUB_PGREP_NONE:-}" ]] || exit 1   # no stale agentd process
exit 0
EOF
cat > "$STUBS/pkill" <<'EOF'
#!/usr/bin/env bash
echo "pkill $*" >> "$CALLS"
# STUB_PKILL_REAL: really apply the (sandbox-pinned) pattern, to see which
# processes it would end.
[[ -z "${STUB_PKILL_REAL:-}" ]] || exec /usr/bin/pkill "$@"
exit 0
EOF
# mv/cp pass through, except for the failures a test asks for (#810).
cat > "$STUBS/mv" <<'EOF'
#!/usr/bin/env bash
echo "mv $*" >> "$CALLS"
if [[ -n "${STUB_MV_FAIL:-}" && "${*: -1}" == */agentd ]]; then exit 1; fi
exec /bin/mv "$@"
EOF
cat > "$STUBS/rm" <<'EOF'
#!/usr/bin/env bash
# Only a staged binary can fail to be removed; everything else is the real rm.
# STUB_RM_FAIL fires only when the LAST argument matches */.agentd.new.*.
if [[ -n "${STUB_RM_FAIL:-}" && "${*: -1}" == */.agentd.new.* ]]; then echo "rm $*" >> "$CALLS"; exit 1; fi
exec /bin/rm "$@"
EOF
cat > "$STUBS/cp" <<'EOF'
#!/usr/bin/env bash
echo "cp $*" >> "$CALLS"
if [[ -n "${STUB_CP_FAIL:-}" && "${*: -1}" == */.agentd.new.* ]]; then exit 1; fi
exec /bin/cp "$@"
EOF
cat > "$STUBS/make" <<'EOF'
#!/usr/bin/env bash
echo "make $*" >> "$CALLS"
[[ -z "${STUB_MAKE_FAIL:-}" ]] || exit 2
# make -C <dir> --no-print-directory <target>
dir="$2"; target="${*: -1}"
case "$target" in
    build) printf 'fake' > "$dir/agentd" ;;
    build-linux) printf 'fake' > "$dir/agentd-linux" ;;
esac
EOF
# codesign (#805): a signature is modelled as a "<file>.req" sidecar holding the
# designated requirement, so tests can see what the deploy signed with.
cat > "$STUBS/codesign" <<'EOF'
#!/usr/bin/env bash
echo "codesign $*" >> "$CALLS"
f="${*: -1}"
case " $* " in
    *" -d "*)
        [[ -e "$f.req" ]] && echo "designated => $(cat "$f.req")"
        exit 0 ;;
    *" --verify "*)
        [[ -z "${STUB_VERIFY_FAIL:-}" ]] || exit 3
        # only the staged copy beside the installed binary
        if [[ -n "${STUB_VERIFY_STAGED_FAIL:-}" && "$f" == */.agentd.new.* ]]; then exit 3; fi
        exit 0 ;;
esac
id=""
while [[ $# -gt 0 ]]; do
    if [[ "$1" == --sign ]]; then id="$2"; break; fi
    shift
done
if [[ "$id" != "-" ]]; then
    [[ -z "${STUB_CODESIGN_HANG:-}" ]] || exec sleep 5
    [[ -z "${STUB_CODESIGN_FAIL:-}" ]] || exit 1
    printf 'identifier "com.cadence.agentd" and certificate leaf = H"%s"' "$id" > "$f.req"
else
    [[ -z "${STUB_ADHOC_FAIL:-}" ]] || exit 1
    printf 'cdhash H"adhoc"' > "$f.req"
fi
EOF
cat > "$STUBS/security" <<'EOF'
#!/usr/bin/env bash
echo "security $*" >> "$CALLS"
printf '%s' "${STUB_IDENTITIES:-}"
EOF
chmod +x "$STUBS"/*

# Canary: every external command that could reach the real system resolves to a stub.
hash -r   # bash 3.2 would otherwise keep serving commands it already hashed
for c in launchctl systemd-run systemctl ssh sudo scp pgrep pkill make mv cp rm codesign security; do
    resolved="$(PATH="$STUBS:$PATH" command -v "$c")"
    if [[ "$resolved" != "$STUBS/$c" ]]; then
        echo "ABORT - stub for $c not first on PATH ($resolved)"; exit 1
    fi
done
echo "ok   - canary: all stubs resolve first"

CALLER="11111111-2222-3333-4444-555555555555"
SB="$TMP/sand+box"   # '+' exercises ERE escaping of the stale-process pattern
mkdir -p "$SB/config" "$SB/sessions"
printf 'root_dir: "%s"\nsession:\n  dir: "%s"\nhub:\n  url: "ws://127.0.0.1:9/ws/agent"\n' "$SB/root" "$SB/sessions" > "$SB/config/config.yaml"

# Fake remote systemd dir (see the ssh stub): reset gives every test a readable
# unit with no EnvironmentFile line and no drop-ins.
REMOTE="$TMP/remote"
UNITDIR="$REMOTE/etc/systemd/system"
UNIT="$UNITDIR/agentd.service"
DROPINS="$UNITDIR/agentd.service.d"
reset() {
    chmod -R u+w "$SB/usrlocal" "$SB/bin" "$SB/dotconfig" 2>/dev/null || true
    rm -rf "$SB/linkdir" "$SB/plists" "$SB/usrlocal" "$SB/dotconfig" "$SB/varlib" "$SB/Logs" "${SB:?}/bin" "$SB/root"
    rm -f "$CALLS" "$CALLS.plist" "$SB/sessions"/*.json "$SB/config/env" "$SB/config/start.sh"; rm -rf "$SB/logs"
    rm -f "$SVC/agentd.req"
    rm -rf "$REMOTE"; mkdir -p "$UNITDIR"
    printf '%s\n' "[Service]" "ExecStart=/usr/local/bin/agentd --config /etc/agentd/config.yaml" > "$UNIT"
}
live_caller() { printf '{"id":"%s","name":"lead-722","state":2,"agent_pid":%s}' "$CALLER" "$$" > "$SB/sessions/caller.json"; }

# run <env assignments...> -- <deploy args...>; sets rc and out
# run_cmd <env assignments...> -- <deploy args...>: sets the array cmd
run_cmd() {
    local -a envs=()
    while [[ "$1" != "--" ]]; do envs+=("$1"); shift; done
    shift
    cmd=(env -u AGENTD_SESSION_ID -u AGENTD_DEPLOY_CALLER_SESSION -u HUB_AGENT_TOKEN
        -u AGENTD_DEPLOY_HUB_TOKEN -u AGENTD_DEPLOY_HUB_TOKEN_FILE
        PATH="$STUBS:$PATH" CALLS="$CALLS" REMOTE_ROOT="$REMOTE"
        AGENTD_LABEL=com.cadence.agentd-test AGENTD_DEPLOY_LABEL=com.cadence.agentd-deploy-test
        AGENTD_BIN_DIR="$SB/bin" AGENTD_CONFIG_DIR="$SB/config" AGENTD_ROOT_DIR="$SB/root"
        AGENTD_PLIST_DIR="$SB/plists" AGENTD_DEPLOY_LOG_DIR="$SB/logs"
        ${envs[@]+"${envs[@]}"} bash "$DEPLOY" --name test "$@")
}
run() {
    local -a cmd=()
    run_cmd "$@"
    rc=0
    if [[ -n "${RUN_TTY:-}" ]]; then
        # stdin is a pty: BSD/macOS `script -q file cmd...`, util-linux `script -qec cmd file`
        if [[ "$(uname)" == Darwin ]]; then
            out="$(script -q /dev/null "${cmd[@]}" 2>&1 < /dev/null)" || rc=$?
        else
            out="$(script -qec "$(printf '%q ' "${cmd[@]}")" /dev/null 2>&1 < /dev/null)" || rc=$?
        fi
        out="${out//$'\r'/}"
    else
        out="$("${cmd[@]}" 2>&1 < /dev/null)" || rc=$?
    fi
}
calls() { cat "$CALLS" 2>/dev/null || true; }
logpath() { printf '%s\n' "$out" | sed -n 's/^DEPLOY_LOG=//p'; }

# 1. Inside a session without a PTY holder, local, without --detach: refuse
#    before agentd is stopped (#851: only holder-less callers are refused).
reset; live_caller
run AGENTD_SESSION_ID="$CALLER" -- --force
check "holder-less in-session foreground deploy refused" 1 "$rc"
has "refusal explains --detach" "--detach" "$out"
has "refusal names the session" "$CALLER" "$out"
has "refusal says no holder" "has no PTY holder" "$out"
lacks "refusal stops nothing (no bootout)" "bootout" "$(calls)"
lacks "refusal starts nothing (no bootstrap)" "bootstrap" "$(calls)"

# 1a. The caller's session file exists but the probe skips it (its agent pid
#     is dead): its holder is unknown, so a foreground deploy fails closed.
reset
printf '{"id":"%s","name":"lead-722","state":2,"agent_pid":999999}' "$CALLER" > "$SB/sessions/$CALLER.json"
run AGENTD_SESSION_ID="$CALLER" -- --force
check "unlisted caller with a session file refused" 1 "$rc"
has "unlisted file explains" "its session file exists but the probe did not list it" "$out"
lacks "unlisted file: nothing stopped" "bootout" "$(calls)"
rm -f "$SB/sessions/$CALLER.json"

# 1b. Inside a session that is not among this agentd's live sessions (e.g. a
#     session on another host): a foreground local deploy is allowed.
reset
run AGENTD_SESSION_ID="$CALLER" -- --force
check "unlisted in-session caller allowed" 0 "$rc"
has "unlisted caller deploy completes" "Deploy complete!" "$out"
lacks "unlisted caller not refused" "has no PTY holder" "$out"

# 2. --detach on macOS: one-shot launchd job, no KeepAlive, never submit.
reset
run AGENTD_SESSION_ID="$CALLER" AGENTD_DEPLOY_OS=Darwin -- --detach
check "detach (darwin) exit" 0 "$rc"
log="$(logpath)"
has "prints log path" "DEPLOY_LOG=$SB/logs/deploy-" "$out"
has "prints Log: line" "Log: $log" "$out"
check "log readable" "yes" "$([[ -r "$log" ]] && echo yes || echo no)"
check "log mode 600" "600" "$(mode "$log")"
check "log dir mode 700" "700" "$(mode "$SB/logs")"
plist="$(cat "$CALLS.plist" 2>/dev/null || true)"
plist_flat="$(printf '%s' "$plist" | tr -d ' \n')"
has "bootstrap called" "launchctl bootstrap gui/" "$(calls)"
lacks "never launchctl submit" "launchctl submit" "$(calls)"
has "plist label" "<string>com.cadence.agentd-deploy-test</string>" "$plist"
has "plist KeepAlive false" "<key>KeepAlive</key><false/>" "$plist_flat"
has "plist LaunchOnlyOnce" "<key>LaunchOnlyOnce</key><true/>" "$plist_flat"
lacks "one-shot deploy plist: no ProcessType (#864)" "<key>ProcessType</key>" "$plist_flat"
has "plist logs to log path" "<string>$log</string>" "$plist"
has "child runs deploy.sh" "<string>$DEPLOY</string>" "$plist"
lacks "child not re-detached" "<string>--detach</string>" "$plist"
lacks "child has no --force when not given" "<string>--force</string>" "$plist"
has "caller session forwarded" "<key>AGENTD_DEPLOY_CALLER_SESSION</key><string>$CALLER</string>" "$plist_flat"
lacks "AGENTD_SESSION_ID not forwarded" "<key>AGENTD_SESSION_ID</key>" "$plist"
has "sandbox overrides forwarded" "<key>AGENTD_BIN_DIR</key>" "$plist"
check "plist file removed after bootstrap" "no" "$(exists "$SB/logs/com.cadence.agentd-deploy-test.plist")"
if command -v plutil >/dev/null 2>&1; then
    printf '%s' "$plist" > "$TMP/lint.plist"
    check "plist lints" 0 "$(plutil -lint -s "$TMP/lint.plist" >/dev/null 2>&1; echo $?)"
fi

# 3. --detach with a hub token: handed over in a 0600 file, never in the plist.
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=s3cret-tok -- --detach
check "detach with token exit" 0 "$rc"
plist="$(cat "$CALLS.plist")"
lacks "token value not in plist" "s3cret-tok" "$plist"
has "token file path forwarded" "<key>AGENTD_DEPLOY_HUB_TOKEN_FILE</key>" "$plist"
tf="$(printf '%s' "$plist" | tr -d ' \n' | sed -n 's|.*<key>AGENTD_DEPLOY_HUB_TOKEN_FILE</key><string>\([^<]*\)</string>.*|\1|p')"
check "token file kept for the child" "yes" "$(exists "$tf")"
check "token file mode 600" "600" "$(mode "$tf")"
check "token file content" "s3cret-tok" "$(cat "$tf")"

# 4. Bootstrap failure: no plist or token file left behind.
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=s3cret-tok STUB_BOOTSTRAP_FAIL=1 -- --detach
check "bootstrap failure exits 1" 1 "$rc"
check "no plist left on failure" "" "$(find "$SB/logs" -name '*.plist')"
check "no token file left on failure" "" "$(find "$SB/logs" -name 'hub-token-*')"

# 5. --detach, caller's session live, no --force: refuse in the caller.
reset; live_caller
run AGENTD_SESSION_ID="$CALLER" AGENTD_DEPLOY_OS=Darwin -- --detach
check "detach with live sessions and no --force refused" 1 "$rc"
has "caller marked in listing" "($CALLER, pid $$)  <-- caller" "$out"
lacks "nothing launched" "bootstrap" "$(calls)"

# 6. Same with --force: proceeds and warns the caller will die.
reset; live_caller
run AGENTD_SESSION_ID="$CALLER" AGENTD_DEPLOY_OS=Darwin -- --detach --force
check "detach --force exit" 0 "$rc"
has "--force listing marks caller" "<-- caller" "$out"
has "warns caller session will die" "calling session $CALLER: it has no PTY holder and will die" "$out"
has "child gets --force" "<string>--force</string>" "$(cat "$CALLS.plist")"

# 6b. Caller has a live PTY holder (#700): no refusal, no "will die" warning.
reset
bash -c 'exec -a "agentd __pty-holder" sleep 300' & FAKE_HOLDER=$!
trap 'kill "$FAKE_HOLDER" "${FAKE_AGENTD:-$FAKE_HOLDER}" "${FAKE_H2:-$FAKE_HOLDER}" 2>/dev/null; chmod -R u+w "$TMP" 2>/dev/null; rm -rf "$TMP"' EXIT
python3 -c 'import socket, sys; socket.socket(socket.AF_UNIX).bind(sys.argv[1])' "$TMP/c.sock"
for _ in 1 2 3 4 5 6 7 8 9 10; do
    [[ "$(ps -o command= -p "$FAKE_HOLDER" 2>/dev/null)" == *"agentd __pty-holder"* ]] && break
    sleep 0.1
done
printf '{"id":"%s","name":"lead-722","state":2,"agent_pid":%s,"holder_socket":"%s","holder_pid":%s}' "$CALLER" "$$" "$TMP/c.sock" "$FAKE_HOLDER" > "$SB/sessions/caller.json"
run AGENTD_SESSION_ID="$CALLER" AGENTD_DEPLOY_OS=Darwin -- --detach
check "holder caller without --force proceeds" 0 "$rc"
has "holder caller listed as surviving" "keep running across the restart" "$out"
lacks "no will-die warning for holder caller" "will die" "$out"

# 6c. Holder caller, foreground (no --detach): allowed (#851).
run AGENTD_SESSION_ID="$CALLER" -- --force
check "holder caller foreground deploy allowed" 0 "$rc"
has "holder caller foreground completes" "Deploy complete!" "$out"
lacks "holder caller foreground not refused" "Re-run with --detach" "$out"
has "holder caller marked" "holder $FAKE_HOLDER, pid $$)  <-- caller" "$out"

# 7. A previous detached deploy still running: refuse.
reset
run AGENTD_DEPLOY_OS=Darwin STUB_PRINT="	pid = 4242" -- --detach
check "running detached deploy refused" 1 "$rc"
has "explains still running" "still running" "$out"
lacks "no second bootstrap" "bootstrap" "$(calls)"

# 8. A finished previous job is booted out, then replaced.
reset
run AGENTD_DEPLOY_OS=Darwin STUB_PRINT="	state = not running" -- --detach
check "finished job replaced" 0 "$rc"
has "old job booted out" "launchctl bootout gui/$(id -u)/com.cadence.agentd-deploy-test" "$(calls)"

# 9. Linux: transient systemd user unit, collected, logging to file.
reset
run AGENTD_SESSION_ID="$CALLER" AGENTD_DEPLOY_OS=Linux AGENTD_DEPLOY_HUB_TOKEN=s3cret-tok -- --detach --force --host remote1
check "detach (linux) exit" 0 "$rc"
c="$(calls)"
log="$(logpath)"
has "systemd-run --user" "--user" "$c"
has "systemd-run --collect" "--collect" "$c"
has "unit name" "--unit=com.cadence.agentd-deploy-test-" "$c"
has "stdout to log" "--property=StandardOutput=append:$log" "$c"
has "caller env" "--setenv=AGENTD_DEPLOY_CALLER_SESSION=$CALLER" "$c"
lacks "no session id env" "--setenv=AGENTD_SESSION_ID" "$c"
lacks "token value not in argv" "s3cret-tok" "$c"
has "token file env" "--setenv=AGENTD_DEPLOY_HUB_TOKEN_FILE=" "$c"
has "child runs deploy.sh" "$DEPLOY" "$c"
has "child gets --force" $'\n--force' "$c"
has "child gets --host" $'\n--host\nremote1' "$c"
lacks "child not re-detached" "--detach" "$(printf '%s\n' "$c" | grep -v '^systemctl')"

# 10. Linux: refuse while a previous unit is active.
reset
run AGENTD_DEPLOY_OS=Linux STUB_ACTIVE_UNITS="com.cadence.agentd-deploy-test-1.service loaded active running" -- --detach
check "linux running deploy refused" 1 "$rc"
lacks "no second systemd-run" "systemd-run" "$(calls)"

# 11. Unsupported OS.
reset
run AGENTD_DEPLOY_OS=Plan9 -- --detach
check "unsupported OS refused" 1 "$rc"

# 12. Partial sandbox override and bad labels are refused before anything runs.
reset
run AGENTD_PLIST_DIR= -- --detach
check "partial sandbox override refused" 1 "$rc"
has "explains all-or-none" "Partial sandbox override" "$out"
run AGENTD_LABEL=../evil -- --detach
check "label with traversal refused" 1 "$rc"
run AGENTD_DEPLOY_LABEL='a/b' -- --detach
check "deploy label with slash refused" 1 "$rc"
check "refusals run no commands" "" "$(calls)"

# 13. The detached child (no AGENTD_SESSION_ID, caller ID handed over): full
#     sandboxed local deploy with --force.
reset; live_caller
tokfile="$TMP/tok"; printf 'tok-123' > "$tokfile"
run AGENTD_DEPLOY_CALLER_SESSION="$CALLER" AGENTD_DEPLOY_HUB_TOKEN_FILE="$tokfile" -- --force
check "child deploy exit" 0 "$rc"
has "child completes" "Deploy complete!" "$out"
lacks "child not refused as in-session" "Running inside agentd session" "$out"
lacks "child not refused as holder-less caller" "Re-run with --detach" "$out"
has "child marks caller" "<-- caller" "$out"
has "child warns caller dies" "calling session $CALLER: it has no PTY holder and will die" "$out"
check "token file consumed" "no" "$(exists "$tokfile")"
check "env file has token" "HUB_AGENT_TOKEN=tok-123" "$(cat "$SB/config/env")"
check "env file mode 600" "600" "$(mode "$SB/config/env")"
has "start.sh sources sandbox env" "source $(printf '%q' "$SB/config/env")" "$(cat "$SB/config/start.sh")"
has "start.sh execs sandbox binary" "exec $(printf '%q' "$SB/bin/agentd") --config" "$(cat "$SB/config/start.sh")"
c="$(calls)"
sb_ere="$(printf '%s' "$SB" | sed 's/[][\.*^$+?(){}|]/\\&/g')"
has "stale kill anchored, scoped and escaped" "pkill -f ^$sb_ere/bin/agentd --config $sb_ere/config/config\\.yaml( |\$)" "$c"
has "stale ERE escapes '+'" 'sand\+box' "$c"
lacks "never the bare stale pattern" "pkill -f agentd --config" "$c"
has "boots out only the sandbox label" "launchctl bootout gui/$(id -u)/com.cadence.agentd-test" "$c"
check "never touches the real label" 0 "$(printf '%s\n' "$c" | grep -cE '/com\.cadence\.agentd($| )' || true)"
has "agentd plist in sandbox" "launchctl bootstrap gui/$(id -u) $SB/plists/com.cadence.agentd-test.plist" "$c"
agentd_plist="$(tr -d ' \n' < "$SB/plists/com.cadence.agentd-test.plist")"
lacks "agentd plist: no AbandonProcessGroup (#701)" "AbandonProcessGroup</key>" "$agentd_plist"
has "agentd plist: KeepAlive kept" "<key>KeepAlive</key><true/>" "$agentd_plist"
has "agentd plist: ProcessType Interactive (#864)" "<key>ProcessType</key><string>Interactive</string>" "$agentd_plist"
if command -v plutil >/dev/null 2>&1; then
    check "agentd plist lints" 0 "$(plutil -lint -s "$SB/plists/com.cadence.agentd-test.plist" >/dev/null 2>&1; echo $?)"
fi
check "cleanup plist: no ProcessType (#864)" 0 "$(grep -c 'ProcessType' "$HERE/com.cadence.agentd-cleanup.plist.tmpl" || true)"
lacks "no ssh token read" "ssh" "$c"
has "job without pid: not reported running" "agentd is not running" "$out"

# 13b. Redeploy over an existing binary (#702): replaced by rename, never
#      rewritten in place (running PTY holders execute the old file); no temp
#      file left; "running" only when launchd shows a pid.
reset
mkdir -p "$SB/bin"; printf 'old' > "$SB/bin/agentd"
exec 9< "$SB/bin/agentd"   # a "running holder" keeps the old inode open
old_ino="$(inode "$SB/bin/agentd")"
run AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_AGENTD_PRINT=$'\tstate = running\n\tpid = 4242' -- --force
check "redeploy exit" 0 "$rc"
check "new binary content installed" "fake" "$(cat "$SB/bin/agentd")"
check "old inode untouched (holder still sees old bytes)" "old" "$(cat <&9)"
exec 9<&-
lacks "binary inode replaced" "$old_ino" "$(inode "$SB/bin/agentd")"
check "no temp binary left" "" "$(find "$SB/bin" -name '.agentd.new.*')"
check "binary mode 755" "755" "$(mode "$SB/bin/agentd")"
has "job with pid: reported running" "agentd is running locally." "$out"

# 14. Bad token characters are refused before anything is written.
reset
run AGENTD_DEPLOY_HUB_TOKEN='bad;$(touch x)' -- --force
check "unsafe token refused" 1 "$rc"
check "no env file written" "no" "$(exists "$SB/config/env")"

# 14b. --detach validates the token in the caller (no file written).
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN='bad;$(touch x)' -- --detach
check "unsafe token refused before detaching" 1 "$rc"
check "no token file written" "" "$(find "$SB/logs" -name 'hub-token-*' 2>/dev/null)"
lacks "nothing launched (bad token)" "bootstrap" "$(calls)"

# 14c. The child consumes the token file even if the build then fails.
reset
tokfile="$TMP/tok2"; printf 'tok-123' > "$tokfile"
run AGENTD_DEPLOY_HUB_TOKEN_FILE="$tokfile" STUB_MAKE_FAIL=1 -- --force
check "build failure exits non-zero" 1 "$rc"
check "token file deleted despite build failure" "no" "$(exists "$tokfile")"

# 15. Remote, in-session, caller lives on the target host: refuse.
reset
run AGENTD_SESSION_ID="$CALLER" AGENTD_DEPLOY_HUB_TOKEN=tok STUB_SSH_LIVE="lead-722 ($CALLER, pid 7)" -- --host remote1 --force
check "remote deploy of caller's own host refused" 1 "$rc"
has "explains caller runs there" "runs on remote1 and has no PTY holder" "$out"
lacks "nothing stopped" "systemctl stop" "$(calls)"

# 15b. Remote, in-session, caller on the target host WITH a holder: allowed (#851).
reset
run AGENTD_SESSION_ID="$CALLER" AGENTD_DEPLOY_HUB_TOKEN=tok STUB_SSH_LIVE="lead-722 ($CALLER, holder 9, pid 7)" -- --host remote1
check "remote deploy of caller's host with holder allowed" 0 "$rc"
has "remote holder-caller deploy completes" "Deploy complete!" "$out"

# 15c. A held session whose NAME contains "(<caller id>," must not make the
#      holder-less caller look held (#851).
reset
run AGENTD_SESSION_ID="$CALLER" AGENTD_DEPLOY_HUB_TOKEN=tok STUB_SSH_LIVE="x ($CALLER, (other-id, holder 9, pid 8)
lead-722 ($CALLER, pid 7)" -- --host remote1 --force
check "lookalike name doesn't hide holder-less caller" 1 "$rc"
has "lookalike: real caller refused" "has no PTY holder" "$out"
lacks "lookalike line not marked as caller" "(other-id, holder 9, pid 8)  <-- caller" "$out"
lacks "lookalike: nothing stopped" "systemctl stop" "$(calls)"

# 15c2. Reverse: the caller has a holder and a holder-less session's NAME
#       contains "(<caller id>,": only the caller's own line is matched,
#       so the deploy is allowed (#851).
reset
run AGENTD_SESSION_ID="$CALLER" AGENTD_DEPLOY_HUB_TOKEN=tok STUB_SSH_LIVE="x ($CALLER, (other-id, pid 8)
lead-722 ($CALLER, holder 9, pid 7)" -- --host remote1 --force
check "lookalike name not mistaken for the caller" 0 "$rc"
has "lookalike: real caller marked" "($CALLER, holder 9, pid 7)  <-- caller" "$out"
lacks "lookalike: lookalike line not marked" "(other-id, pid 8)  <-- caller" "$out"

# 15d. Remote, in-session, foreground, probe failed: fail closed even with
#      --force (the caller's holder can't be checked, #851).
reset
run AGENTD_SESSION_ID="$CALLER" AGENTD_DEPLOY_HUB_TOKEN=tok STUB_SSH_PROBE_FAIL=1 -- --host remote1 --force
check "remote in-session probe failure refused" 1 "$rc"
has "remote probe failure explains" "could not check whether it has a PTY holder on remote1" "$out"
lacks "remote probe failure: nothing stopped" "systemctl stop" "$(calls)"

# 16. Remote, in-session, caller elsewhere: allowed (no self-kill).
reset
run AGENTD_SESSION_ID="$CALLER" AGENTD_DEPLOY_HUB_TOKEN=tok -- --host remote1
check "remote deploy from another host allowed" 0 "$rc"
has "remote deploy completes" "Deploy complete!" "$out"

# 16b. Remote, no token handed in: read from the hub host's 0600 env file
#      with sudo (#809).
reset
run -- --host remote1 --force
check "remote deploy reading hub token exit" 0 "$rc"
has "hub token read with sudo -n" "sudo -n grep '^HUB_AGENT_TOKEN=' /etc/agent-hub/env" "$(calls)"
has "remote deploy with hub-read token completes" "Deploy complete!" "$out"
reset
run STUB_SSH_TOKEN_FAIL=1 -- --host remote1 --force
check "hub token read failure exits non-zero" 1 "$rc"
has "hub token read failure names the sudo cause" "passwordless sudo is unavailable" "$out"
lacks "nothing stopped when the token is unreadable" "systemctl stop" "$(calls)"

# 17. Remote: KillMode=process drop-in written and daemon-reloaded BEFORE the
#     stop (#701), so the stop already uses it.
expected_dropin=$'# Managed by deploy.sh (#701): stop/restart signal only agentd, not session children.\n[Service]\nKillMode=process'
reset
run AGENTD_DEPLOY_HUB_TOKEN=tok -- --host remote1 --force
check "remote deploy (drop-in) exit" 0 "$rc"
c="$(calls)"
dropin_line="$(printf '%s\n' "$c" | grep -n 'agentd.service.d/10-killmode.conf' | head -1 | cut -d: -f1)"
stop_line="$(printf '%s\n' "$c" | grep -n 'systemctl stop agentd' | head -1 | cut -d: -f1)"
has "drop-in ssh ends options with --" "ssh -- remote1 sudo mkdir -p \"/etc/systemd/system/agentd.service.d\"" "$c"
has "drop-in written via tee (overwrite, not -a)" "sudo tee \"/etc/systemd/system/agentd.service.d/10-killmode.conf\" > /dev/null" "$c"
has "drop-in step reloads systemd" "10-killmode.conf\" > /dev/null && sudo systemctl daemon-reload" "$c"
check "drop-in + reload before stop" "yes" "$([[ -n "$dropin_line" && -n "$stop_line" && "$dropin_line" -lt "$stop_line" ]] && echo yes || echo no)"

# 18. The drop-in content that actually reaches the host (ssh stdin).
check "drop-in content written" "$expected_dropin" "$(cat "$DROPINS/10-killmode.conf" 2>/dev/null)"

# 18b. Re-run: same command, same content, so the file is overwritten in place.
first_cmd="$(printf '%s\n' "$c" | grep '10-killmode.conf')"
reset
run AGENTD_DEPLOY_HUB_TOKEN=tok -- --host remote1 --force
check "remote deploy re-run exit" 0 "$rc"
check "re-run issues the identical drop-in command" "$first_cmd" "$(calls | grep '10-killmode.conf')"
check "re-run writes identical content" "$expected_dropin" "$(cat "$DROPINS/10-killmode.conf" 2>/dev/null)"

# 18c. The template carries the same setting for fresh install.sh renders.
check "agentd.service.tmpl has KillMode=process" 1 "$(grep -c '^KillMode=process$' "$HERE/agentd.service.tmpl")"

# 18d. Live sessions without --force: refused before any drop-in or stop.
reset
run AGENTD_DEPLOY_HUB_TOKEN=tok STUB_SSH_LIVE="lead-1 (abc, pid 7)" -- --host remote1
check "remote deploy with live sessions refused" 1 "$rc"
lacks "refusal writes no drop-in" "10-killmode.conf" "$(calls)"
lacks "refusal stops nothing" "systemctl stop" "$(calls)"

# 18e. EnvironmentFile (#799): owned by the 20-env.conf drop-in. Lines earlier
#      deploys appended to the unit (25 on bootsy), the template's '-' form and
#      an unrendered __ENV_PATH__ are stripped; other EnvironmentFile lines stay.
#      A second run changes nothing: exactly one setting either way.
expected_env_dropin=$'# Managed by deploy.sh (#799): agentd\'s env file (HUB_AGENT_TOKEN).\n[Service]\nEnvironmentFile=/etc/agentd/env'
envfile_count() { cat "$UNIT" "$DROPINS"/*.conf 2>/dev/null | grep -c '^EnvironmentFile=-\{0,1\}/etc/agentd/env$' || true; }
reset
{
    echo "[Service]"
    for _ in $(seq 25); do echo "EnvironmentFile=/etc/agentd/env"; done
    echo "EnvironmentFile=-/etc/agentd/env"
    echo "EnvironmentFile=-__ENV_PATH__"
    echo "EnvironmentFile=/etc/agentd/other"
    echo "ExecStart=/usr/local/bin/agentd --config /etc/agentd/config.yaml"
} > "$UNIT"
run AGENTD_DEPLOY_HUB_TOKEN=tok -- --host remote1 --force
check "duplicates: deploy exit" 0 "$rc"
check "duplicates: unit has no env-file lines left" 0 "$(grep -c '/etc/agentd/env\|__ENV_PATH__' "$UNIT" || true)"
check "duplicates: unrelated EnvironmentFile kept" 1 "$(grep -cx 'EnvironmentFile=/etc/agentd/other' "$UNIT" || true)"
check "duplicates: rest of unit kept" 1 "$(grep -c '^ExecStart=' "$UNIT" || true)"
check "env drop-in content" "$expected_env_dropin" "$(cat "$DROPINS/20-env.conf" 2>/dev/null)"
check "first run: exactly one EnvironmentFile setting" 1 "$(envfile_count)"
c="$(calls)"
has "unit checked under sudo" "sudo -n grep -Eq ^EnvironmentFile=" "$c"
env_line="$(printf '%s\n' "$c" | grep -n 'agentd.service.d/20-env.conf' | head -1 | cut -d: -f1)"
strip_line="$(printf '%s\n' "$c" | grep -n 'sed -E -i' | head -1 | cut -d: -f1)"
check "drop-in written before the unit is stripped" "yes" "$([[ -n "$env_line" && -n "$strip_line" && "$env_line" -lt "$strip_line" ]] && echo yes || echo no)"
reload_line="$(printf '%s\n' "$c" | grep -n 'systemctl daemon-reload' | head -1 | cut -d: -f1)"
stop_line="$(printf '%s\n' "$c" | grep -n 'systemctl stop agentd' | head -1 | cut -d: -f1)"
check "env drop-in before first reload and stop" "yes" "$([[ -n "$env_line" && "$env_line" -lt "$reload_line" && "$reload_line" -lt "$stop_line" ]] && echo yes || echo no)"
rm -f "$CALLS"
run AGENTD_DEPLOY_HUB_TOKEN=tok -- --host remote1 --force
check "re-run: deploy exit" 0 "$rc"
check "re-run: exactly one EnvironmentFile setting" 1 "$(envfile_count)"
check "re-run: env drop-in unchanged" "$expected_env_dropin" "$(cat "$DROPINS/20-env.conf" 2>/dev/null)"
check "no sed backup left" "no" "$(exists "$UNIT.deploy-bak")"
lacks "re-run: unit not edited" "sed -E -i" "$(calls)"
lacks "never appends to the unit" "/a EnvironmentFile" "$(calls)"

# 18f. A unit the check cannot read fails the deploy before anything changes,
#      instead of passing for "not present" (#799). Missing unit: same.
if [[ "$(id -u)" -ne 0 ]]; then
    reset
    chmod 000 "$UNIT"
    run AGENTD_DEPLOY_HUB_TOKEN=tok -- --host remote1 --force
    chmod 644 "$UNIT"
    check "unreadable unit: deploy fails" 1 "$rc"
    has "unreadable unit: explains" "Could not read remote1:/etc/systemd/system/agentd.service" "$out"
    check "unreadable unit: no drop-ins written" "no" "$(exists "$DROPINS")"
    lacks "unreadable unit: nothing stopped" "systemctl stop" "$(calls)"
fi
reset
rm -f "$UNIT"
run AGENTD_DEPLOY_HUB_TOKEN=tok -- --host remote1 --force
check "missing unit: deploy fails" 1 "$rc"
has "missing unit: explains" "Could not read remote1:" "$out"
lacks "missing unit: nothing stopped" "systemctl stop" "$(calls)"

# 18g. sudo itself failing exits 1 like grep's "no match"; the probe keeps it
#      from passing for "not present" (#799).
reset
run AGENTD_DEPLOY_HUB_TOKEN=tok STUB_SUDO_FAIL=1 -- --host remote1 --force
check "no sudo: deploy fails" 1 "$rc"
has "no sudo: explains" "Could not read remote1:/etc/systemd/system/agentd.service (exit 3)" "$out"
check "no sudo: no drop-ins written" "no" "$(exists "$DROPINS")"
lacks "no sudo: nothing stopped" "systemctl stop" "$(calls)"

# 18h. Every ssh/scp ends options before the host (a --host starting with '-'
#      is never an option).
reset
run AGENTD_DEPLOY_HUB_TOKEN=tok -- --host remote1 --force
check "all ssh/scp calls use --" "" "$(calls | grep -E '^(ssh|scp) ' | grep -vE '^(ssh|scp) -- ' || true)"

# 19. The real (non-sandbox) stale pattern, as pgrep/pkill -f apply it (an ERE
#     over the space-joined command line): matches agentd on this deploy's
#     config, spares session wrappers and agentds on other configs. The
#     production argv0 ERE is read from deploy.sh itself, then swapped in for
#     the sandbox binary in the pattern the sandbox run actually used.
reset
run AGENTD_DEPLOY_HUB_TOKEN=tok -- --force
pat="$(calls | sed -n 's/^pkill -f //p' | head -1)"
prod_bin="$(sed -n "s/^[[:space:]]*local stale_bin='\(.*\)'\$/\1/p" "$DEPLOY")"
check "production argv0 ERE read from deploy.sh" '([^ ]*/)?agentd' "$prod_bin"
needle="$sb_ere/bin/agentd"
pat="${pat/"$needle"/$prod_bin}"
has "production argv0 form substituted" "^([^ ]*/)?agentd --config" "$pat"
cfg="$SB/config/config.yaml"
m() { if printf '%s\n' "$1" | grep -qE "$pat"; then echo match; else echo none; fi; }
check "matches installed agentd on this config" match "$(m "/Users/u/bin/agentd --config $cfg")"
check "matches bare argv0 agentd" match "$(m "agentd --config $cfg")"
check "spares session bash -c wrapper" none "$(m "bash -c trap '' HUP; echo agentd --config $cfg")"
check "spares claude prompt mentioning it" none "$(m "claude --model opus /lead x agentd --config $cfg")"
check "spares agentd on another config (QA)" none "$(m "/w/services/agents/agentd --config /tmp/qa/config.yaml")"
check "spares config path prefix" none "$(m "/Users/u/bin/agentd --config ${cfg}.bak")"
check "spares agentd-foo binary" none "$(m "/x/agentd-spike698 --config $cfg")"

# 20. Upgrading an install.sh install in place (#810). The plist, config and
#     binary live in places unrelated to AGENTD_BIN_DIR / CONFIG_DIR / ROOT_DIR,
#     all still under the sandbox dir.
UL="$SB/usrlocal/bin"
DC="$SB/dotconfig"
APLIST="$SB/plists/com.cadence.agentd-test.plist"
# adopt_setup [arg0 [arg1 [arg2]]]: install.sh-shaped plist, config and old binary
adopt_setup() {
    local -a args=("$@")
    [[ $# -gt 0 ]] || args=("$UL/agentd" --config "$DC/config.yaml")
    mkdir -p "$UL" "$DC" "$SB/varlib/sessions" "$SB/plists" "$SB/Logs"
    printf 'old' > "$UL/agentd"; chmod 755 "$UL/agentd"
    printf 'root_dir: "%s"\nsession:\n  dir: "%s"\nhub:\n  url: "ws://127.0.0.1:9/ws/agent"\n' \
        "$SB/varlib" "$SB/varlib/sessions" > "$DC/config.yaml"
    # Rendered from the real template the way install.sh's render_template does
    # (XML-encoded values), with the token set by ADOPT_TOKEN. The template's
    # Label is the real one: swap in the test label, and never leave it behind.
    local a
    : > "$TMP/args.xml"
    for a in ${args[@]+"${args[@]}"}; do printf '        <string>%s</string>\n' "$(xml_enc "$a")" >> "$TMP/args.xml"; done
    sed \
        -e "s|<string>com.cadence.agentd</string>|<string>com.cadence.agentd-test</string>|" \
        -e "s|__USER__|tester|g" \
        -e "s|__ROOT_DIR__|$(sed_esc "$(xml_enc "$SB/varlib")")|g" \
        -e "s|__LOG_DIR__|$(sed_esc "$(xml_enc "$SB/Logs")")|g" \
        -e "s|__DAEMON_PATH__|/usr/bin:/bin|g" \
        -e "s|__HUB_AGENT_TOKEN__|$(sed_esc "$(xml_enc "${ADOPT_TOKEN:-plist-tok&<9>}")")|g" \
        "$HERE/agentd.plist.tmpl" |
        awk -v f="$TMP/args.xml" '
            /<array>/ { print; while ((getline l < f) > 0) print l; skip=1; next }
            /<\/array>/ { skip=0 }
            !skip { print }' > "$APLIST"
    if [[ -n "${ADOPT_NO_WD:-}" ]]; then
        sed -e '/<key>WorkingDirectory<\/key>/,+1d' "$APLIST" > "$APLIST.tmp" && mv "$APLIST.tmp" "$APLIST"
    fi
    if grep -q '<string>com.cadence.agentd</string>' "$APLIST"; then
        echo "ABORT - test plist still names the real label"; exit 1
    fi
    adopt_snapshot
}
adopt_snapshot() { cp "$APLIST" "$TMP/plist.orig"; cp "$DC/config.yaml" "$TMP/config.orig"; }
xml_enc() { printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g'; }
sed_esc() { printf '%s' "$1" | sed 's/[&|\\]/\\&/g'; }
unchanged() { # desc file orig
    check "$1" 0 "$(cmp -s "$2" "$3"; echo $?)"
}
none_created() { # prefix: nothing deploy.sh-shaped appeared
    check "$1: nothing at the deploy bin dir" "no" "$(exists "$SB/bin/agentd")"
    check "$1: AGENTD_ROOT_DIR not created" "no" "$(exists "$SB/root")"
    check "$1: no env/start.sh in config dir" "nono" "$(exists "$SB/config/env")$(exists "$SB/config/start.sh")"
    check "$1: no env/start.sh beside adopted config" "nono" "$(exists "$DC/env")$(exists "$DC/start.sh")"
}

# 20a. Adopt: replace the binary at the adopted path, touch nothing else.
reset; adopt_setup
exec 9< "$UL/agentd"
old_ino="$(inode "$UL/agentd")"
run -- --force
c="$(calls)"
check "adopt: exit" 0 "$rc"
has "adopt: completes" "Deploy complete!" "$out"
has "adopt: info line" "Found an install.sh install ($APLIST): upgrading $UL/agentd in place." "$out"
check "adopt: binary replaced" "fake" "$(cat "$UL/agentd")"
check "adopt: old inode untouched" "old" "$(cat <&9)"
exec 9<&-
lacks "adopt: inode replaced" "$old_ino" "$(inode "$UL/agentd")"
check "adopt: binary mode 755" "755" "$(mode "$UL/agentd")"
check "adopt: no temp binary left" "" "$(find "$UL" -name '.agentd.new.*')"
none_created "adopt"
check "adopt: plist byte-identical" 0 "$(cmp -s "$APLIST" "$TMP/plist.orig"; echo $?)"
check "adopt: config byte-identical" 0 "$(cmp -s "$DC/config.yaml" "$TMP/config.orig"; echo $?)"
lacks "adopt: no ssh (no token handed over)" "ssh" "$c"
has "adopt: boots out the test label" "launchctl bootout gui/$(id -u)/com.cadence.agentd-test" "$c"
has "adopt: bootstraps the existing plist" "launchctl bootstrap gui/$(id -u) $APLIST" "$c"
has "adopt: stale kill uses adopted paths" "pkill -f ^$sb_ere/usrlocal/bin/agentd --config $sb_ere/dotconfig/config\\.yaml( |\$)" "$c"
check "adopt: never touches the real label" 0 "$(printf '%s\n' "$c" | grep -cE '/com\.cadence\.agentd($| )' || true)"
has "adopt: plist keeps its XML-encoded token (& and <)" "plist-tok&amp;&lt;9&gt;" "$(cat "$APLIST")"
has "template plist: ProcessType Interactive (#864)" "<key>ProcessType</key><string>Interactive</string>" "$(tr -d ' \n' < "$APLIST")"
adopt_pat="$(printf '%s\n' "$c" | sed -n 's/^pkill -f //p' | head -1)"
if command -v plutil >/dev/null 2>&1; then
    check "adopt: rendered plist lints" 0 "$(plutil -lint -s "$APLIST" >/dev/null 2>&1; echo $?)"
fi

# 20b. A handed-over token is ignored (the plist keeps its own) but still consumed.
reset; adopt_setup
tokfile="$TMP/tok3"; printf 'tok-123' > "$tokfile"
run AGENTD_DEPLOY_HUB_TOKEN_FILE="$tokfile" -- --force
check "adopt+token file: exit" 0 "$rc"
has "adopt+token file: warns it is ignored" "ignored" "$out"
check "adopt+token file: file deleted" "no" "$(exists "$tokfile")"
check "adopt+token file: plist unchanged" 0 "$(cmp -s "$APLIST" "$TMP/plist.orig"; echo $?)"
lacks "adopt+token file: no ssh" "ssh" "$(calls)"
reset; adopt_setup
run AGENTD_DEPLOY_HUB_TOKEN=tok-123 -- --force
check "adopt+token env: exit" 0 "$rc"
has "adopt+token env: warns it is ignored" "ignored" "$out"
check "adopt+token env: plist unchanged" 0 "$(cmp -s "$APLIST" "$TMP/plist.orig"; echo $?)"

# 20c. Live session found via the adopted config's session dir, no --force.
reset; adopt_setup
printf '{"id":"%s","name":"lead-810","state":2,"agent_pid":%s}' "$CALLER" "$$" > "$SB/varlib/sessions/s1.json"
run --
check "adopt live sessions: refused" 1 "$rc"
has "adopt live sessions: listed" "lead-810" "$out"
c="$(calls)"
lacks "adopt live sessions: no bootout" "bootout" "$c"
lacks "adopt live sessions: no pkill" "pkill" "$c"
check "adopt live sessions: binary untouched" "old" "$(cat "$UL/agentd")"

# 20d. Root-owned binary dir.
if [[ "$(id -u)" -ne 0 ]]; then
    reset; adopt_setup; chmod 555 "$UL"
    run STUB_SUDO_FAIL=1 -- --force
    c="$(calls)"
    check "adopt needs root: exit" 1 "$rc"
    has "adopt needs root: message" "needs root" "$out"
    has "adopt needs root: kickstart instruction" "kickstart" "$out"
    has "adopt needs root: sudo mv instruction" "sudo mv" "$out"
    has "adopt needs root: temp name from sudo mktemp" "sudo mktemp $UL/.agentd.new.XXXXXX" "$out"
    has "adopt needs root: copies to the mktemp file" 'sudo chmod 755 "$t"' "$out"
    lacks "adopt needs root: no predictable <bin>.new name" "$UL/agentd.new" "$out"
    lacks "adopt needs root: no bootout" "bootout" "$c"
    lacks "adopt needs root: no pkill" "pkill" "$c"
    check "adopt needs root: binary untouched" "old" "$(cat "$UL/agentd")"
    check "adopt needs root: plist unchanged" 0 "$(cmp -s "$APLIST" "$TMP/plist.orig"; echo $?)"

    reset; adopt_setup; chmod 555 "$UL"
    old_ino="$(inode "$UL/agentd")"
    run STUB_SUDO_RW_DIR="$UL" -- --force
    c="$(calls)"
    check "adopt via sudo: exit" 0 "$rc"
    has "adopt via sudo: uses sudo -n" "sudo -n " "$c"
    check "adopt via sudo: binary replaced" "fake" "$(cat "$UL/agentd")"
    lacks "adopt via sudo: inode replaced" "$old_ino" "$(inode "$UL/agentd")"
    check "adopt via sudo: binary mode 755" "755" "$(mode "$UL/agentd")"
    check "adopt via sudo: dir left read-only" "555" "$(mode "$UL")"
    has "adopt via sudo: bootstrap existing plist" "launchctl bootstrap gui/$(id -u) $APLIST" "$c"

    # 20e. --detach in the caller refuses before launching anything.
    reset; adopt_setup; chmod 555 "$UL"
    run AGENTD_DEPLOY_OS=Darwin STUB_SUDO_FAIL=1 -- --detach --force
    c="$(calls)"
    check "adopt detach needs root: exit" 1 "$rc"
    has "adopt detach needs root: message" "needs root" "$out"
    lacks "adopt detach needs root: nothing launched" "bootstrap" "$c"
    lacks "adopt detach needs root: no bootout" "bootout" "$c"
else
    echo "skip - root-owned bin dir tests (20d/20e): running as root, chmod 555 does not bind"
fi

# 20f. Unrecognized plist: refuse, touch nothing.
reset; adopt_setup /usr/bin/python3 foo bar
run -- --force
c="$(calls)"
check "unrecognized plist: exit" 1 "$rc"
has "unrecognized plist: message" "Unrecognized launchd plist" "$out"
lacks "unrecognized plist: no bootout" "bootout" "$c"
lacks "unrecognized plist: no pkill" "pkill" "$c"
check "unrecognized plist: plist unchanged" 0 "$(cmp -s "$APLIST" "$TMP/plist.orig"; echo $?)"
check "unrecognized plist: binary untouched" "old" "$(cat "$UL/agentd")"

# 20g. Sandbox escape: adopted binary outside the sandbox dir.
reset; adopt_setup /usr/local/bin/agentd --config "$DC/config.yaml"
run -- --force
c="$(calls)"
check "sandbox escape: exit" 1 "$rc"
has "sandbox escape: message" "outside the sandbox" "$out"
lacks "sandbox escape: no bootout" "bootout" "$c"
lacks "sandbox escape: no pkill" "pkill" "$c"
check "sandbox escape: plist unchanged" 0 "$(cmp -s "$APLIST" "$TMP/plist.orig"; echo $?)"

# 20h. A deploy.sh-shaped plist keeps the old behaviour (start.sh rewritten).
reset; adopt_setup /bin/bash "$SB/config/start.sh" ""
run AGENTD_DEPLOY_HUB_TOKEN=tok-123 -- --force
check "deploy-shaped plist: exit" 0 "$rc"
lacks "deploy-shaped plist: not adopted" "install.sh install" "$out"
check "deploy-shaped plist: start.sh written" "yes" "$(exists "$SB/config/start.sh")"
check "deploy-shaped plist: binary at the deploy bin dir" "fake" "$(cat "$SB/bin/agentd")"
check "deploy-shaped plist: plist rewritten" 1 "$(cmp -s "$APLIST" "$TMP/plist.orig" && echo 0 || echo 1)"

# 20i. deploy.sh-shaped path, root-owned $SB/bin: settled before anything is stopped.
if [[ "$(id -u)" -ne 0 ]]; then
    reset; mkdir -p "$SB/bin"; printf 'old' > "$SB/bin/agentd"; chmod 555 "$SB/bin"
    run AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_SUDO_FAIL=1 -- --force
    c="$(calls)"
    check "shaped needs root: exit" 1 "$rc"
    has "shaped needs root: message" "needs root" "$out"
    lacks "shaped needs root: no bootout" "bootout" "$c"
    lacks "shaped needs root: no pkill" "pkill" "$c"
    check "shaped needs root: binary untouched" "old" "$(cat "$SB/bin/agentd")"
    check "shaped needs root: no env/start.sh" "nono" "$(exists "$SB/config/env")$(exists "$SB/config/start.sh")"

    reset; mkdir -p "$SB/bin"; printf 'old' > "$SB/bin/agentd"; chmod 555 "$SB/bin"
    run AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_SUDO_RW_DIR="$SB/bin" -- --force
    check "shaped via sudo: exit" 0 "$rc"
    has "shaped via sudo: uses sudo -n" "sudo -n " "$(calls)"
    check "shaped via sudo: binary replaced" "fake" "$(cat "$SB/bin/agentd")"
    check "shaped via sudo: dir left read-only" "555" "$(mode "$SB/bin")"

    reset; mkdir -p "$SB/bin"; chmod 555 "$SB/bin"
    run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_SUDO_FAIL=1 -- --detach --force
    c="$(calls)"
    check "shaped detach needs root: exit" 1 "$rc"
    has "shaped detach needs root: message" "needs root" "$out"
    lacks "shaped detach needs root: no bootstrap" "bootstrap" "$c"
else
    echo "skip - deploy.sh-shaped root-owned bin dir tests (20i): running as root, chmod 555 does not bind"
fi

# 20j. PTY holders survive (#700): the adopted stale pattern ends only the
#      agentd on the adopted config, never `<bin> __pty-holder ...`. First the
#      pattern against command lines, then for real: the pkill stub applies the
#      (sandbox-pinned) pattern to a fake agentd and a fake holder.
apm() { if printf '%s\n' "$1" | grep -qE "$adopt_pat"; then echo match; else echo none; fi; }
check "adopted pattern read from 20a" "yes" "$([[ -n "$adopt_pat" ]] && echo yes || echo no)"
check "adopted pattern matches agentd on the adopted config" match "$(apm "$UL/agentd --config $DC/config.yaml")"
check "adopted pattern spares a pty holder" none "$(apm "$UL/agentd __pty-holder --sock /x/h.sock")"
check "adopted pattern spares a holder naming the config" none "$(apm "$UL/agentd __pty-holder --config $DC/config.yaml")"
check "adopted pattern spares another agentd binary" none "$(apm "/usr/local/bin/agentd --config $DC/config.yaml")"
gone() { # pid: ended (or a zombie), within ~3s
    local s
    for _ in $(seq 30); do
        s="$(ps -o stat= -p "$1" 2>/dev/null || true)"
        [[ -z "$s" || "$s" == Z* ]] && return 0
        sleep 0.1
    done
    return 1
}
reset; adopt_setup
bash -c 'exec -a "$0 --config $1" sleep 300' "$UL/agentd" "$DC/config.yaml" & FAKE_AGENTD=$!
bash -c 'exec -a "$0 __pty-holder" sleep 300' "$UL/agentd" & FAKE_H2=$!
for _ in $(seq 20); do
    [[ "$(ps -o command= -p "$FAKE_AGENTD" 2>/dev/null)" == *"--config"* &&
       "$(ps -o command= -p "$FAKE_H2" 2>/dev/null)" == *"__pty-holder"* ]] && break
    sleep 0.1
done
run STUB_PKILL_REAL=1 -- --force
check "holder run: exit" 0 "$rc"
check "stale agentd on the adopted config ended" yes "$(gone "$FAKE_AGENTD" && echo yes || echo no)"
check "pty holder still alive after the deploy" yes "$(s="$(ps -o stat= -p "$FAKE_H2" 2>/dev/null || true)"; [[ -n "$s" && "$s" != Z* ]] && echo yes || echo no)"
kill "$FAKE_H2" "$FAKE_AGENTD" 2>/dev/null || true

# 20k. sudo on a terminal: `sudo -n true` fails (no cached credentials) but the
#      terminal can prompt. Driven under `script` so stdin is a pty.
if [[ "$(id -u)" -eq 0 ]]; then
    echo "skip - sudo TTY prompt tests (20k): running as root, chmod 555 does not bind"
elif ! command -v script >/dev/null 2>&1; then
    echo "skip - sudo TTY prompt tests (20k): no script(1) to give deploy.sh a terminal"
else
    if [[ "$(uname)" == Darwin ]]; then
        probe="$(script -q /dev/null bash -c '[[ -t 0 ]] && echo TTYOK' 2>&1 < /dev/null || true)"
    else
        probe="$(script -qec "bash -c '[[ -t 0 ]] && echo TTYOK'" /dev/null 2>&1 < /dev/null || true)"
    fi
    if [[ "$probe" != *TTYOK* ]]; then
        echo "skip - sudo TTY prompt tests (20k): script(1) here does not provide a tty on stdin"
    else
        reset; adopt_setup; chmod 555 "$UL"
        RUN_TTY=1 run STUB_SUDO_N_FAIL=1 STUB_SUDO_RW_DIR="$UL" -- --force
        c="$(calls)"
        check "tty sudo: exit" 0 "$rc"
        has "tty sudo: prompts with sudo -v" "sudo -v" "$c"
        has "tty sudo: replaces as root with plain sudo" "Replacing $UL/agentd as root (sudo)." "$out"
        check "tty sudo: binary replaced" "fake" "$(cat "$UL/agentd")"
        check "tty sudo: binary mode 755" "755" "$(mode "$UL/agentd")"

        reset; adopt_setup; chmod 555 "$UL"
        RUN_TTY=1 run STUB_SUDO_N_FAIL=1 STUB_SUDO_V_FAIL=1 -- --force
        c="$(calls)"
        check "tty sudo -v fails: exit" 1 "$rc"
        has "tty sudo -v fails: message" "sudo failed; nothing was changed" "$out"
        lacks "tty sudo -v fails: no bootout" "bootout" "$c"
        lacks "tty sudo -v fails: no pkill" "pkill" "$c"
        check "tty sudo -v fails: binary untouched" "old" "$(cat "$UL/agentd")"
    fi
fi

# 20l. Plists adoption must refuse (exit 1, nothing stopped, plist unchanged).
neg() { # desc message-substring [binary-untouched: yes|no]
    run -- --force
    local c; c="$(calls)"
    check "$1: exit" 1 "$rc"
    has "$1: message" "$2" "$out"
    lacks "$1: no bootout" "bootout" "$c"
    lacks "$1: no pkill" "pkill" "$c"
    unchanged "$1: plist unchanged" "$APLIST" "$TMP/plist.orig"
    if [[ "${3:-yes}" == yes ]]; then check "$1: binary untouched" "old" "$(cat "$UL/agentd")"; fi
}
reset; adopt_setup "$UL/../bin/agentd" --config "$DC/config.yaml"
neg "dotdot in binary path" "unusable path"
reset; adopt_setup bin/agentd --config "$DC/config.yaml"
neg "relative binary path" "unusable path"
reset; adopt_setup "$UL/a"$'\t'"b/agentd" --config "$DC/config.yaml"
neg "control char in binary path" "unusable path"
reset; adopt_setup "$UL/agentd" --config "$SB/dotconfig/../config.yaml"
neg "dotdot in config path" "unusable path"
reset; adopt_setup "$UL/agentd" --config /usr/local/etc/agentd/config.yaml
neg "config outside the sandbox" "outside the sandbox"
reset; adopt_setup "$UL/agentd" --config
neg "two arguments" "Unrecognized launchd plist"
reset; adopt_setup "$UL/agentd" --config "$DC/config.yaml" extra
neg "four arguments" "Unrecognized launchd plist"
reset; adopt_setup "$UL/agentd" -c "$DC/config.yaml"
neg "no --config flag" "Unrecognized launchd plist"
reset; adopt_setup; : > "$APLIST"; adopt_snapshot
neg "empty plist" "Unrecognized launchd plist"
reset; adopt_setup; printf 'not <a> plist' > "$APLIST"; adopt_snapshot
neg "malformed plist" "Unrecognized launchd plist"
reset; adopt_setup "$SB/nodir/agentd" --config "$DC/config.yaml"
neg "missing binary dir" "does not exist; nothing was changed"
check "missing binary dir: not created" "no" "$(exists "$SB/nodir")"
reset; adopt_setup; rm -f "$UL/agentd"; ln -s "$DC/config.yaml" "$UL/agentd"
neg "binary is a symlink" "not a regular file" no
check "binary symlink: still a link" "yes" "$([[ -L "$UL/agentd" ]] && echo yes || echo no)"
check "binary symlink: target untouched" 0 "$(cmp -s "$DC/config.yaml" "$TMP/config.orig"; echo $?)"
reset; adopt_setup; mv "$DC/config.yaml" "$DC/real.yaml"; ln -s real.yaml "$DC/config.yaml"; adopt_snapshot
neg "adopted config is a symlink" "is a symlink"
has "adopted config is a symlink: outside the sandbox" "outside the sandbox" "$out"

# A user-owned symlink in the bin dir path: fine while the dir is writable (no
# root involved), refused once replacing the binary would need root.
reset; adopt_setup "$SB/linkdir/agentd" --config "$DC/config.yaml"; ln -s "$UL" "$SB/linkdir"
run -- --force
check "writable bin dir via symlink: exit" 0 "$rc"
check "writable bin dir via symlink: binary replaced via the link" "fake" "$(cat "$UL/agentd")"
if [[ "$(id -u)" -ne 0 ]]; then
    reset; adopt_setup "$SB/linkdir/agentd" --config "$DC/config.yaml"; ln -s "$UL" "$SB/linkdir"; chmod 555 "$UL"
    run STUB_SUDO_RW_DIR="$UL" -- --force
    c="$(calls)"
    check "root-needed bin dir via symlink: exit" 1 "$rc"
    has "root-needed bin dir via symlink: message" "goes through symlink" "$out"
    lacks "root-needed bin dir via symlink: no bootout" "bootout" "$c"
    lacks "root-needed bin dir via symlink: no pkill" "pkill" "$c"
    lacks "root-needed bin dir via symlink: no sudo" "sudo" "$c"
    check "root-needed bin dir via symlink: binary untouched" "old" "$(cat "$UL/agentd")"
else
    echo "skip - root-needed bin dir via symlink (20l): running as root, chmod 555 does not bind"
fi

# 20m. Adopt variants that must still work.
reset; ADOPT_NO_WD=1 adopt_setup
run --
check "no WorkingDirectory: exit" 0 "$rc"
has "no WorkingDirectory: noted" "(no WorkingDirectory)" "$out"
check "no WorkingDirectory: binary replaced" "fake" "$(cat "$UL/agentd")"
unchanged "no WorkingDirectory: plist unchanged" "$APLIST" "$TMP/plist.orig"
lacks "no --force, no sessions, writable dir: no sudo" "sudo" "$(calls)"

reset; adopt_setup
printf 'root_dir: "%s"\nsession:\n  dir: "%s"\n' "$SB/varlib" "$SB/varlib/sessions" > "$DC/config.yaml"; adopt_snapshot
run --
check "config without hub: exit" 0 "$rc"
has "config without hub: warns" "has no 'hub:' section" "$out"
unchanged "config without hub: config not appended to" "$DC/config.yaml" "$TMP/config.orig"

reset; adopt_setup
printf 'ttyd:\n  advertise_address: "1.2.3.4"\n' >> "$DC/config.yaml"; adopt_snapshot
run --
check "ttyd block: exit" 0 "$rc"
check "ttyd block: stripped" 0 "$(grep -c '^ttyd:' "$DC/config.yaml" || true)"
check "ttyd block: hub section kept" 1 "$(grep -c '^hub:' "$DC/config.yaml" || true)"
unchanged "ttyd block: backup is the original" "$DC/config.yaml.bak" "$TMP/config.orig"
before_stop="${out%%Stopping existing agentd*}"
has "ttyd block: stripped before agentd is stopped" "Deprecated 'ttyd:' block" "$before_stop"
has "ttyd block: agentd was stopped after" "Stopping existing agentd" "$out"

if [[ "$(id -u)" -ne 0 ]]; then
    reset; adopt_setup
    printf 'ttyd:\n  advertise_address: "1.2.3.4"\n' >> "$DC/config.yaml"; adopt_snapshot
    chmod 555 "$DC"
    run --
    chmod 755 "$DC"
    check "ttyd, config dir read-only: exit" 0 "$rc"
    has "ttyd, config dir read-only: warns" "not writable; leaving it" "$out"
    unchanged "ttyd, config dir read-only: config unchanged" "$DC/config.yaml" "$TMP/config.orig"
    check "ttyd, config dir read-only: no backup" "no" "$(exists "$DC/config.yaml.bak")"
    check "ttyd, config dir read-only: binary replaced" "fake" "$(cat "$UL/agentd")"
else
    echo "skip - read-only config dir test (20m): running as root, chmod 555 does not bind"
fi

# --detach on an adopted install: the token is dropped in the caller (no token
# file, nothing forwarded) and the child is the plain deploy.
reset; adopt_setup
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 -- --detach
c="$(calls)"
check "adopt detach: exit" 0 "$rc"
has "adopt detach: token ignored" "ignored" "$out"
check "adopt detach: no token file created" "" "$(find "$SB/logs" -name 'hub-token-*' 2>/dev/null)"
plist="$(cat "$CALLS.plist" 2>/dev/null || true)"
has "adopt detach: child runs deploy.sh" "<string>$DEPLOY</string>" "$plist"
lacks "adopt detach: child not re-detached" "<string>--detach</string>" "$plist"
lacks "adopt detach: token not forwarded" "tok-123" "$plist"
lacks "adopt detach: no token file forwarded" "AGENTD_DEPLOY_HUB_TOKEN_FILE" "$plist"
lacks "adopt detach: agentd itself untouched in the caller" "com.cadence.agentd-test" "$c"
unchanged "adopt detach: plist unchanged" "$APLIST" "$TMP/plist.orig"

# 20m2. No plutil: the python3 plistlib fallback reads the same plists.
if ! command -v python3 >/dev/null 2>&1; then
    echo "skip - python3 plist fallback tests (20m2): no python3"
else
    reset; adopt_setup
    run AGENTD_DEPLOY_PLUTIL=/nonexistent/plutil -- --force
    c="$(calls)"
    check "python3 fallback adopt: exit" 0 "$rc"
    has "python3 fallback adopt: info line" "Found an install.sh install ($APLIST): upgrading $UL/agentd in place." "$out"
    check "python3 fallback adopt: binary replaced" "fake" "$(cat "$UL/agentd")"
    unchanged "python3 fallback adopt: plist unchanged" "$APLIST" "$TMP/plist.orig"
    has "python3 fallback adopt: bootstraps the existing plist" "launchctl bootstrap gui/$(id -u) $APLIST" "$c"

    reset; adopt_setup "$UL/agentd" --config "$DC/config.yaml" extra
    run AGENTD_DEPLOY_PLUTIL=/nonexistent/plutil -- --force
    c="$(calls)"
    check "python3 fallback four arguments: exit" 1 "$rc"
    has "python3 fallback four arguments: message" "Unrecognized launchd plist" "$out"
    lacks "python3 fallback four arguments: no bootout" "bootout" "$c"
    check "python3 fallback four arguments: binary untouched" "old" "$(cat "$UL/agentd")"
fi

# 20n. Failure after the stop puts the job back; failure while staging stops nothing.
reset; adopt_setup
run STUB_MV_FAIL=1 STUB_AGENTD_PRINT=$'\tstate = running\n\tpid = 4242' -- --force
c="$(calls)"
check "mv fails after bootout: exit" 1 "$rc"
has "mv fails after bootout: error" "Failed to install $UL/agentd" "$out"
has "mv fails after bootout: job restarted" "agentd was restarted" "$out"
boot_line="$(printf '%s\n' "$c" | grep -n 'launchctl bootout gui/.*/com.cadence.agentd-test' | head -1 | cut -d: -f1)"
bs_line="$(printf '%s\n' "$c" | grep -n "launchctl bootstrap gui/.* $APLIST" | tail -1 | cut -d: -f1)"
check "mv fails after bootout: re-bootstrapped after the bootout" "yes" "$([[ -n "$boot_line" && -n "$bs_line" && "$boot_line" -lt "$bs_line" ]] && echo yes || echo no)"
check "mv fails after bootout: no staged file left" "" "$(find "$UL" -name '.agentd.new.*')"
check "mv fails after bootout: binary still the old one" "old" "$(cat "$UL/agentd")"
unchanged "mv fails after bootout: plist unchanged" "$APLIST" "$TMP/plist.orig"

# 5a. the job was loaded (pid shown): put back as above.
reset; adopt_setup
run STUB_MV_FAIL=1 STUB_AGENTD_PRINT=$'\tstate = running\n\tpid = 4242' -- --force
c="$(calls)"
check "mv fails, job loaded: exit" 1 "$rc"
has "mv fails, job loaded: restarted" "agentd was restarted" "$out"
has "mv fails, job loaded: bootstrap of the plist" "launchctl bootstrap gui/$(id -u) $APLIST" "$c"
# 5b. the job was not loaded and no stale process: nothing was stopped, so
#     nothing is started.
reset; adopt_setup
run STUB_MV_FAIL=1 STUB_PGREP_NONE=1 -- --force
c="$(calls)"
check "mv fails, nothing was running: exit" 1 "$rc"
lacks "mv fails, nothing was running: no bootout" "bootout" "$c"
lacks "mv fails, nothing was running: no bootstrap" "bootstrap" "$c"
lacks "mv fails, nothing was running: no restore warning" "bootstrapping" "$out"
lacks "mv fails, nothing was running: no 'restarted' claim" "agentd was restarted" "$out"
lacks "mv fails, nothing was running: no not-running alarm" "AGENTD IS NOT RUNNING" "$out"
check "mv fails, nothing was running: staged file removed" "" "$(find "$UL" -name '.agentd.new.*')"
# 5b2. only a stale process matched (pgrep succeeds, the label is not loaded):
#      it is stopped, but there is no loaded job to put back.
reset; adopt_setup
run STUB_MV_FAIL=1 -- --force
c="$(calls)"
check "mv fails, stale process only: exit" 1 "$rc"
has "mv fails, stale process only: stale process killed" "pkill -f" "$c"
has "mv fails, stale process only: bootout ran" "launchctl bootout gui/$(id -u)/com.cadence.agentd-test" "$c"
lacks "mv fails, stale process only: no bootstrap" "launchctl bootstrap" "$c"
lacks "mv fails, stale process only: no 'restarted' claim" "agentd was restarted" "$out"
lacks "mv fails, stale process only: no not-running alarm" "AGENTD IS NOT RUNNING" "$out"
check "mv fails, stale process only: staged file removed" "" "$(find "$UL" -name '.agentd.new.*')"
# 5c. bootstrap refused because the job is (still) loaded with a pid.
reset; adopt_setup
run STUB_MV_FAIL=1 STUB_AGENTD_BOOTSTRAP_FAIL=1 STUB_AGENTD_PRINT=$'\tstate = running\n\tpid = 4242' -- --force
check "restore refused, job running: exit" 1 "$rc"
has "restore refused, job running: says still loaded and running" "agentd is still loaded and running" "$out"
lacks "restore refused, job running: no 'restarted' claim" "agentd was restarted" "$out"
lacks "restore refused, job running: no not-running alarm" "AGENTD IS NOT RUNNING" "$out"
# 6. the staged file cannot be removed: say so and how to delete it.
reset; adopt_setup
run STUB_MV_FAIL=1 STUB_RM_FAIL=1 -- --force
check "staged file undeletable: exit" 1 "$rc"
has "staged file undeletable: warns" "Could not remove the staged binary" "$out"
has "staged file undeletable: says how to delete it" "rm -f $UL/.agentd.new." "$out"
rm -f "$UL"/.agentd.new.*

reset; adopt_setup
run STUB_CP_FAIL=1 -- --force
c="$(calls)"
check "staging fails: exit" 1 "$rc"
has "staging fails: nothing changed" "nothing was changed" "$out"
lacks "staging fails: no bootout" "bootout" "$c"
lacks "staging fails: no pkill" "pkill" "$c"
check "staging fails: no staged file left" "" "$(find "$UL" -name '.agentd.new.*')"
check "staging fails: binary untouched" "old" "$(cat "$UL/agentd")"

# 20o. A symlinked token file is neither read nor deleted.
reset
printf 'tok-secret' > "$TMP/tgt"; ln -sf "$TMP/tgt" "$TMP/toklink"
run AGENTD_DEPLOY_HUB_TOKEN_FILE="$TMP/toklink" -- --force
check "symlink token file: refused" 1 "$rc"
has "symlink token file: message" "not a regular file" "$out"
check "symlink token file: target intact" "tok-secret" "$(cat "$TMP/tgt")"
check "symlink token file: link left alone" "yes" "$([[ -L "$TMP/toklink" ]] && echo yes || echo no)"
check "symlink token file: no env written" "no" "$(exists "$SB/config/env")"
reset; adopt_setup
run AGENTD_DEPLOY_HUB_TOKEN_FILE="$TMP/toklink" -- --force
check "adopt + symlink token file: exit" 0 "$rc"
has "adopt + symlink token file: warns" "not a regular file" "$out"
check "adopt + symlink token file: target intact" "tok-secret" "$(cat "$TMP/tgt")"
check "adopt + symlink token file: link left alone" "yes" "$([[ -L "$TMP/toklink" ]] && echo yes || echo no)"
rm -f "$TMP/toklink" "$TMP/tgt"
reset

# 21. macOS code signing (#805): a stable Apple identity, picked from the
#     keychain, signs the build before the running agentd is stopped.
DEVID="1111111111111111111111111111111111111111"
APPDEV="2222222222222222222222222222222222222222"
IDS="  1) $APPDEV \"Apple Development: Dev (TEAM1)\"
  2) $DEVID \"Developer ID Application: Dev (TEAM2)\"
  3) 3333333333333333333333333333333333333333 \"Apple Distribution: Dev (TEAM2)\"
     3 valid identities found"
before() { # first-needle second-needle haystack: is the first call line before the second?
    local a b
    a="$(printf '%s\n' "$3" | grep -nF -- "$1" | head -1 | cut -d: -f1)"
    b="$(printf '%s\n' "$3" | grep -nF -- "$2" | head -1 | cut -d: -f1)"
    if [[ -n "$a" && -n "$b" && "$a" -lt "$b" ]]; then echo yes; else echo "no ($a vs $b)"; fi
}
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_IDENTITIES="$IDS" -- --force
check "signed deploy exit" 0 "$rc"
c="$(calls)"
has "prefers Apple Development" "codesign --force --sign $APPDEV --identifier com.cadence.agentd --timestamp=none $SVC/agentd" "$c"
has "prints the identity's name and hash" "with identity Apple Development: Dev (TEAM1) ($APPDEV)" "$out"
has "verifies the signature" "codesign --verify --strict $SVC/agentd" "$c"
check "signs before stopping agentd" yes "$(before "codesign --force" "launchctl bootout" "$c")"
check "installed binary carries the stable requirement" "identifier \"com.cadence.agentd\" and certificate leaf = H\"$APPDEV\"" "$(cat "$SVC/agentd.req")"
has "prints the requirement" "agentd designated requirement: identifier \"com.cadence.agentd\"" "$out"
lacks "no identity-change warning on first install" "code identity changed" "$out"

reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_IDENTITIES="  2) $DEVID \"Developer ID Application: Dev (TEAM2)\"" -- --force
has "falls back to Developer ID" "codesign --force --sign $DEVID" "$(calls)"
has "prints the Developer ID name" "with identity Developer ID Application: Dev (TEAM2) ($DEVID)" "$out"

reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 AGENTD_CODESIGN_IDENTITY="My Cert" STUB_IDENTITIES="$IDS" -- --force
has "explicit identity wins" "codesign --force --sign My Cert --identifier com.cadence.agentd" "$(calls)"
lacks "explicit identity skips the keychain lookup" "security find-identity" "$(calls)"

# Same identity as the installed binary: no re-approval warning; a different one warns.
IDREQ="identifier \"com.cadence.agentd\" and certificate leaf = H\"$APPDEV\""
signed_as() { # file requirement: an installed binary whose stub signature is <requirement>
    mkdir -p "$(dirname "$1")"
    [[ -e "$1" ]] || printf 'old' > "$1"
    printf '%s' "$2" > "$1.req"
}
reset
signed_as "$SB/bin/agentd" "$IDREQ"
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_IDENTITIES="$IDS" -- --force
has "same identity: reads the installed requirement" "codesign -d -r - $SB/bin/agentd" "$(calls)"
lacks "same identity: no warning" "code identity changed" "$out"
reset
signed_as "$SB/bin/agentd" 'cdhash H"oldbuild"'
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_IDENTITIES="$IDS" -- --force
has "changed identity: Local Network warning" "Privacy & Security > Local Network" "$out"

# No identity: ad-hoc, still deploys, warns about the lost grant.
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 -- --force
check "ad-hoc deploy exit" 0 "$rc"
has "ad-hoc signs with fixed identifier" "codesign --force --sign - --identifier com.cadence.agentd" "$(calls)"
has "ad-hoc warns about Local Network" "loses its Local Network permission" "$out"
has "ad-hoc deploy completes" "Deploy complete!" "$out"

# Identity signing fails or hangs on a first install, with the identity picked
# from the keychain: ad-hoc fallback, still before agentd stops.
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_IDENTITIES="$IDS" STUB_CODESIGN_FAIL=1 -- --force
check "codesign failure still deploys" 0 "$rc"
has "codesign failure reported" "codesign failed (exit 1)" "$out"
has "falls back to ad-hoc" "codesign --force --sign - --identifier" "$(calls)"
check "fallback before stopping agentd" yes "$(before "codesign --force --sign - " "launchctl bootout" "$(calls)")"
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 AGENTD_CODESIGN_TIMEOUT=1 STUB_IDENTITIES="$IDS" STUB_CODESIGN_HANG=1 -- --force
check "hung codesign still deploys" 0 "$rc"
has "hang explained (keychain dialog)" "keychain access dialog" "$out"
has "hang falls back to ad-hoc" "codesign --force --sign - --identifier" "$(calls)"

# AGENTD_CODESIGN_TIMEOUT with a leading zero is decimal, not octal ("08" is
# not a valid octal number and used to abort the deploy).
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 AGENTD_CODESIGN_TIMEOUT=08 STUB_IDENTITIES="$IDS" -- --force
check "timeout 08: deploy exit" 0 "$rc"
has "timeout 08: signs with the identity" "codesign --force --sign $APPDEV --identifier com.cadence.agentd" "$(calls)"
lacks "timeout 08: no ad-hoc fallback" "codesign --force --sign - " "$(calls)"
has "timeout 08: deploy completes" "Deploy complete!" "$out"
# Honoured as 8 s: a codesign that takes 5 s is not timed out.
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 AGENTD_CODESIGN_TIMEOUT=08 STUB_IDENTITIES="$IDS" STUB_CODESIGN_HANG=1 -- --force
check "timeout 08, 5 s codesign: deploy exit" 0 "$rc"
lacks "timeout 08, 5 s codesign: not timed out" "did not finish within" "$out"
lacks "timeout 08, 5 s codesign: no ad-hoc fallback" "codesign --force --sign - " "$(calls)"

# An explicit identity's printed label has control characters dropped; codesign
# still gets the identity byte for byte.
reset
ESCID=$'My\eCert'
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 AGENTD_CODESIGN_IDENTITY="$ESCID" -- --force
check "ESC identity: deploy exit" 0 "$rc"
has "ESC identity: passed to codesign as is" "codesign --force --sign $ESCID --identifier com.cadence.agentd" "$(calls)"
has "ESC identity: label printed without ESC" "with identity MyCert..." "$out"
# (only the signing line: the stub's requirement echoes the identity raw)
lacks "ESC identity: raw identity not in the signing line" "$ESCID" "$(printf '%s\n' "$out" | grep -F 'Signing agentd')"

# Nothing signable or verifiable: refuse before stopping agentd.
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_ADHOC_FAIL=1 -- --force
check "ad-hoc failure refused" 1 "$rc"
lacks "ad-hoc failure: agentd never stopped" "launchctl bootout" "$(calls)"
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_IDENTITIES="$IDS" STUB_VERIFY_FAIL=1 -- --force
check "verify failure refused" 1 "$rc"
lacks "verify failure: agentd never stopped" "launchctl bootout" "$(calls)"

# Linux and remote deploys never sign.
reset
run AGENTD_DEPLOY_OS=Linux AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_IDENTITIES="$IDS" -- --force
lacks "linux: no codesign" "codesign" "$(calls)"
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_IDENTITIES="$IDS" -- --force --host remote1
lacks "remote: no codesign" "codesign" "$(calls)"

# 21a. An adopted install.sh install (#810) is signed too, before its job is
#      booted out, and the identity check reads the adopted binary (not a
#      decoy left at AGENTD_BIN_DIR).
reset; adopt_setup
signed_as "$UL/agentd" "$IDREQ"
signed_as "$SB/bin/agentd" 'cdhash H"decoy"'
run AGENTD_DEPLOY_OS=Darwin STUB_IDENTITIES="$IDS" -- --force
c="$(calls)"
check "adopt signed: exit" 0 "$rc"
has "adopt signed: signs the build with Apple Development" "codesign --force --sign $APPDEV --identifier com.cadence.agentd --timestamp=none $SVC/agentd" "$c"
check "adopt signed: signs before bootout" yes "$(before "codesign --force" "launchctl bootout" "$c")"
has "adopt signed: reads the adopted binary's requirement" "codesign -d -r - $UL/agentd" "$c"
lacks "adopt signed: never reads AGENTD_BIN_DIR's binary" "codesign -d -r - $SB/bin/agentd" "$c"
lacks "adopt same identity: no warning" "code identity changed" "$out"
check "adopt signed: binary replaced" "fake" "$(cat "$UL/agentd")"
reset; adopt_setup
signed_as "$UL/agentd" 'cdhash H"oldbuild"'
signed_as "$SB/bin/agentd" "$IDREQ"
run AGENTD_DEPLOY_OS=Darwin STUB_IDENTITIES="$IDS" -- --force
check "adopt changed identity: exit" 0 "$rc"
has "adopt changed identity: Local Network warning" "Privacy & Security > Local Network" "$out"

# --detach: preflight in the caller signs a scratch copy, never the build.
# A private TMPDIR keeps the scratch copies (and the stub's .req sidecars) here.
PRE="$TMP/preflight"; mkdir -p "$PRE"
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 TMPDIR="$PRE" STUB_IDENTITIES="$IDS" -- --detach
check "detach with preflight exit" 0 "$rc"
has "preflight signs a scratch copy" "codesign --force --sign $APPDEV --identifier com.cadence.agentd --timestamp=none" "$(calls)"
has "preflight uses a scratch file" "agentd-codesign-preflight." "$(calls)"
lacks "preflight never signs the build" "$SVC/agentd" "$(calls)"
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 TMPDIR="$PRE" STUB_IDENTITIES="$IDS" STUB_CODESIGN_FAIL=1 -- --detach
check "failed preflight still detaches" 0 "$rc"
has "failed preflight warns" "will fall back to ad-hoc signing" "$out"
check "no preflight scratch file left" "" "$(find "$PRE" -mindepth 1)"
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 TMPDIR="$PRE" STUB_IDENTITIES="$IDS" AGENTD_CODESIGN_TIMEOUT=1 STUB_CODESIGN_HANG=1 -- --detach
check "hung preflight still detaches" 0 "$rc"
has "hung preflight: keychain hint" "keychain access dialog" "$out"
check "hung preflight: no scratch file left" "" "$(find "$PRE" -mindepth 1)"

# 21b. No silent downgrade to ad-hoc: when the identity was named explicitly,
#      or the installed binary is identity-signed, a failed signing refuses
#      before agentd stops, unless AGENTD_CODESIGN_ALLOW_ADHOC=1.
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 AGENTD_CODESIGN_IDENTITY="My Cert" STUB_CODESIGN_FAIL=1 -- --force
c="$(calls)"
check "explicit identity fails: refused" 1 "$rc"
has "explicit identity fails: says why" "AGENTD_CODESIGN_IDENTITY names an identity explicitly" "$out"
has "explicit identity fails: names the override" "AGENTD_CODESIGN_ALLOW_ADHOC=1" "$out"
lacks "explicit identity fails: no ad-hoc signing" "codesign --force --sign - " "$c"
lacks "explicit identity fails: agentd never stopped" "launchctl bootout" "$c"
check "explicit identity fails: nothing installed" "no" "$(exists "$SB/bin/agentd")"
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 AGENTD_CODESIGN_IDENTITY="My Cert" AGENTD_CODESIGN_TIMEOUT=1 STUB_CODESIGN_HANG=1 -- --force
check "explicit identity hangs: refused" 1 "$rc"
has "explicit identity hangs: keychain hint" "keychain access dialog" "$out"
lacks "explicit identity hangs: no unconditional Always Allow advice" "choose 'Always Allow'" "$out"
lacks "explicit identity hangs: agentd never stopped" "launchctl bootout" "$(calls)"
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 AGENTD_CODESIGN_IDENTITY="My Cert" AGENTD_CODESIGN_ALLOW_ADHOC=1 STUB_CODESIGN_FAIL=1 -- --force
check "explicit identity fails, ALLOW_ADHOC=1: deploys" 0 "$rc"
has "explicit identity fails, ALLOW_ADHOC=1: ad-hoc" "codesign --force --sign - --identifier" "$(calls)"
has "explicit identity fails, ALLOW_ADHOC=1: loud warning" "FALLING BACK TO AN AD-HOC SIGNATURE" "$out"

reset
signed_as "$SB/bin/agentd" "$IDREQ"
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_IDENTITIES="$IDS" STUB_CODESIGN_FAIL=1 -- --force
c="$(calls)"
check "identity-signed install, signing fails: refused" 1 "$rc"
has "identity-signed install, signing fails: says why" "the installed $SB/bin/agentd is signed with an identity" "$out"
lacks "identity-signed install, signing fails: no ad-hoc signing" "codesign --force --sign - " "$c"
lacks "identity-signed install, signing fails: agentd never stopped" "launchctl bootout" "$c"
check "identity-signed install, signing fails: binary untouched" "old" "$(cat "$SB/bin/agentd")"
reset
signed_as "$SB/bin/agentd" "$IDREQ"
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 AGENTD_CODESIGN_ALLOW_ADHOC=1 STUB_IDENTITIES="$IDS" STUB_CODESIGN_FAIL=1 -- --force
check "identity-signed install, ALLOW_ADHOC=1: deploys" 0 "$rc"
has "identity-signed install, ALLOW_ADHOC=1: ad-hoc" "codesign --force --sign - --identifier" "$(calls)"
has "identity-signed install, ALLOW_ADHOC=1: identity-change warning" "Privacy & Security > Local Network" "$out"
reset
signed_as "$SB/bin/agentd" 'cdhash H"oldbuild"'
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_IDENTITIES="$IDS" STUB_CODESIGN_FAIL=1 -- --force
check "ad-hoc install, signing fails: still deploys" 0 "$rc"
has "ad-hoc install, signing fails: falls back" "codesign --force --sign - --identifier" "$(calls)"

reset
signed_as "$SB/bin/agentd" "$IDREQ"
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 -- --force
c="$(calls)"
check "no identity, identity-signed install: refused" 1 "$rc"
has "no identity, identity-signed install: says why" "No Apple code-signing identity found in the keychain" "$out"
lacks "no identity, identity-signed install: nothing signed" "codesign --force" "$c"
lacks "no identity, identity-signed install: agentd never stopped" "launchctl bootout" "$c"
reset
signed_as "$SB/bin/agentd" "$IDREQ"
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 AGENTD_CODESIGN_ALLOW_ADHOC=1 -- --force
check "no identity, identity-signed install, ALLOW_ADHOC=1: deploys" 0 "$rc"
has "no identity, identity-signed install, ALLOW_ADHOC=1: ad-hoc" "codesign --force --sign - --identifier" "$(calls)"
reset
signed_as "$SB/bin/agentd" 'cdhash H"oldbuild"'
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 -- --force
check "no identity, ad-hoc install: still deploys" 0 "$rc"

# 21c. AGENTD_CODESIGN_IDENTITY=-: an explicit ad-hoc request gets its own
#      notice, not "no identity found", in the deploy and in the preflight.
reset
signed_as "$SB/bin/agentd" "$IDREQ"
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 AGENTD_CODESIGN_IDENTITY=- STUB_IDENTITIES="$IDS" -- --force
check "identity '-': deploys" 0 "$rc"
has "identity '-': requested notice" "Ad-hoc signing requested" "$out"
has "identity '-': grant resets on every deploy" "resets its Local Network permission on every deploy" "$out"
lacks "identity '-': no 'no identity found' warning" "No Apple code-signing identity found" "$out"
lacks "identity '-': no keychain lookup" "security find-identity" "$(calls)"
has "identity '-': signs ad-hoc" "codesign --force --sign - --identifier com.cadence.agentd" "$(calls)"
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 TMPDIR="$PRE" AGENTD_CODESIGN_IDENTITY=- -- --detach
check "preflight identity '-': detaches" 0 "$rc"
has "preflight identity '-': requested notice" "Ad-hoc signing requested" "$out"
lacks "preflight identity '-': no 'no identity found' warning" "No Apple code-signing identity found" "$out"
lacks "preflight identity '-': no scratch signing" "agentd-codesign-preflight" "$(calls)"

# 21d. The staged copy is verified before agentd stops; a failure removes it.
reset
signed_as "$SB/bin/agentd" "$IDREQ"
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_IDENTITIES="$IDS" -- --force
c="$(calls)"
check "staged verify: exit" 0 "$rc"
has "staged verify: verifies the staged copy" "codesign --verify --strict $SB/bin/.agentd.new." "$c"
check "staged verify: before stopping agentd" yes "$(before "codesign --verify --strict $SB/bin/.agentd.new." "launchctl bootout" "$c")"
reset
signed_as "$SB/bin/agentd" "$IDREQ"
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_IDENTITIES="$IDS" STUB_VERIFY_STAGED_FAIL=1 -- --force
c="$(calls)"
check "staged verify fails: refused" 1 "$rc"
has "staged verify fails: message" "failed for the staged copy" "$out"
lacks "staged verify fails: agentd never stopped" "launchctl bootout" "$c"
check "staged verify fails: binary untouched" "old" "$(cat "$SB/bin/agentd")"
check "staged verify fails: staged copy removed" "" "$(find "$SB/bin" -name '.agentd.new.*')"
if [[ "$(id -u)" -ne 0 ]]; then
    reset; adopt_setup; chmod 555 "$UL"
    run AGENTD_DEPLOY_OS=Darwin STUB_IDENTITIES="$IDS" STUB_SUDO_RW_DIR="$UL" -- --force
    check "staged verify via sudo: exit" 0 "$rc"
    has "staged verify via sudo: runs through sudo" "sudo -n codesign --verify --strict $UL/.agentd.new." "$(calls)"
    reset; adopt_setup; chmod 555 "$UL"
    run AGENTD_DEPLOY_OS=Darwin STUB_IDENTITIES="$IDS" STUB_SUDO_RW_DIR="$UL" STUB_VERIFY_STAGED_FAIL=1 -- --force
    check "staged verify via sudo fails: refused" 1 "$rc"
    lacks "staged verify via sudo fails: agentd never stopped" "launchctl bootout" "$(calls)"
    check "staged verify via sudo fails: staged copy removed" "" "$(find "$UL" -name '.agentd.new.*')"
    check "staged verify via sudo fails: binary untouched" "old" "$(cat "$UL/agentd")"
else
    echo "skip - staged verify via sudo (21d): running as root"
fi

# 21e. --detach hands the signing settings to the child, so it signs with the
#      identity (and under the policy) the caller's preflight checked.
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 TMPDIR="$PRE" AGENTD_CODESIGN_IDENTITY="My Cert" AGENTD_CODESIGN_TIMEOUT=7 AGENTD_CODESIGN_ALLOW_ADHOC=1 -- --detach
plist="$(cat "$CALLS.plist" 2>/dev/null || true)"
check "detach forwards signing env: exit" 0 "$rc"
has "detach preflight uses the explicit identity" "codesign --force --sign My Cert --identifier" "$(calls)"
has "detach forwards AGENTD_CODESIGN_IDENTITY" $'<key>AGENTD_CODESIGN_IDENTITY</key>\n    <string>My Cert</string>' "$plist"
has "detach forwards AGENTD_CODESIGN_TIMEOUT" $'<key>AGENTD_CODESIGN_TIMEOUT</key>\n    <string>7</string>' "$plist"
has "detach forwards AGENTD_CODESIGN_ALLOW_ADHOC" $'<key>AGENTD_CODESIGN_ALLOW_ADHOC</key>\n    <string>1</string>' "$plist"
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 TMPDIR="$PRE" STUB_IDENTITIES="$IDS" -- --detach
lacks "detach: unset signing env not forwarded" "AGENTD_CODESIGN_" "$(cat "$CALLS.plist" 2>/dev/null || true)"

# 21f. The preflight refuses, before detaching, whatever the child would refuse.
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 TMPDIR="$PRE" -- --detach
check "preflight, no identity: detaches" 0 "$rc"
has "preflight, no identity: warns" "No Apple code-signing identity found: the deploy will sign agentd ad-hoc" "$out"
lacks "preflight, no identity: no scratch signing" "agentd-codesign-preflight" "$(calls)"
has "preflight, no identity: job started" "launchctl bootstrap" "$(calls)"
reset
signed_as "$SB/bin/agentd" "$IDREQ"
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 TMPDIR="$PRE" -- --detach
check "preflight, no identity, identity-signed install: refused" 1 "$rc"
has "preflight, no identity, identity-signed install: says why" "the detached deploy would sign ad-hoc" "$out"
lacks "preflight, no identity, identity-signed install: nothing launched" "launchctl bootstrap" "$(calls)"
check "preflight, no identity, identity-signed install: no token file left" "" "$(find "$SB/logs" -name 'hub-token-*' 2>/dev/null)"
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 TMPDIR="$PRE" AGENTD_CODESIGN_IDENTITY="My Cert" STUB_CODESIGN_FAIL=1 -- --detach
check "preflight, explicit identity fails: refused" 1 "$rc"
has "preflight, explicit identity fails: says why" "the detached deploy would refuse too" "$out"
lacks "preflight, explicit identity fails: nothing launched" "launchctl bootstrap" "$(calls)"
check "preflight, explicit identity fails: no scratch file left" "" "$(find "$PRE" -mindepth 1)"
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 TMPDIR="$PRE" AGENTD_CODESIGN_IDENTITY="My Cert" AGENTD_CODESIGN_ALLOW_ADHOC=1 STUB_CODESIGN_FAIL=1 -- --detach
check "preflight, explicit identity fails, ALLOW_ADHOC=1: detaches" 0 "$rc"
has "preflight, explicit identity fails, ALLOW_ADHOC=1: warns" "will fall back to ad-hoc signing" "$out"
reset
signed_as "$SB/bin/agentd" "$IDREQ"
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 TMPDIR="$PRE" STUB_IDENTITIES="$IDS" STUB_CODESIGN_FAIL=1 -- --detach
check "preflight, identity-signed install, signing fails: refused" 1 "$rc"
lacks "preflight, identity-signed install, signing fails: nothing launched" "launchctl bootstrap" "$(calls)"

# 21g. --detach on an adopted install.sh install: the preflight runs, and
#      judges the adopted binary (not a decoy at AGENTD_BIN_DIR).
reset; adopt_setup
signed_as "$UL/agentd" "$IDREQ"
signed_as "$SB/bin/agentd" 'cdhash H"decoy"'
run AGENTD_DEPLOY_OS=Darwin TMPDIR="$PRE" STUB_IDENTITIES="$IDS" -- --detach
c="$(calls)"
check "adopt detach preflight: exit" 0 "$rc"
has "adopt detach preflight: signs a scratch copy" "codesign --force --sign $APPDEV --identifier com.cadence.agentd --timestamp=none $PRE/agentd-codesign-preflight." "$c"
has "adopt detach preflight: job started" "launchctl bootstrap" "$c"
unchanged "adopt detach preflight: plist unchanged" "$APLIST" "$TMP/plist.orig"
check "adopt detach preflight: binary untouched" "old" "$(cat "$UL/agentd")"
reset; adopt_setup
signed_as "$UL/agentd" "$IDREQ"
signed_as "$SB/bin/agentd" 'cdhash H"decoy"'
run AGENTD_DEPLOY_OS=Darwin TMPDIR="$PRE" -- --detach
c="$(calls)"
check "adopt detach, no identity: refused" 1 "$rc"
has "adopt detach, no identity: names the adopted binary" "the installed $UL/agentd is signed with an identity" "$out"
has "adopt detach, no identity: reads the adopted binary" "codesign -d -r - $UL/agentd" "$c"
lacks "adopt detach, no identity: never reads AGENTD_BIN_DIR's binary" "codesign -d -r - $SB/bin/agentd" "$c"
lacks "adopt detach, no identity: nothing launched" "launchctl bootstrap" "$c"
reset; adopt_setup
signed_as "$UL/agentd" 'cdhash H"oldbuild"'
signed_as "$SB/bin/agentd" "$IDREQ"
run AGENTD_DEPLOY_OS=Darwin TMPDIR="$PRE" -- --detach
check "adopt detach, no identity, ad-hoc install: detaches" 0 "$rc"

# 21h. A preflight interrupted while codesign hangs stops codesign and still
#      removes its scratch dir (INT/TERM trap in run_with_timeout, EXIT trap
#      in the preflight).
reset
cmd=()
run_cmd AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 TMPDIR="$PRE" STUB_IDENTITIES="$IDS" \
    AGENTD_CODESIGN_TIMEOUT=30 STUB_CODESIGN_HANG=1 -- --detach
"${cmd[@]}" > "$TMP/int.out" 2>&1 < /dev/null &
ipid=$!
for _ in $(seq 1 100); do
    if grep -q "codesign --force --sign $APPDEV" "$CALLS" 2>/dev/null; then break; fi
    sleep 0.1
done
sleep 0.5   # past the trap setup right after codesign starts
check "interrupted preflight: scratch dir existed" yes "$([[ -n "$(find "$PRE" -mindepth 1)" ]] && echo yes || echo no)"
t0="$(date +%s)"
kill -TERM "$ipid"
irc=0; wait "$ipid" || irc=$?
check "interrupted preflight: exit 143" 143 "$irc"
check "interrupted preflight: exits promptly" yes "$([[ $(( $(date +%s) - t0 )) -le 3 ]] && echo yes || echo no)"
check "interrupted preflight: scratch dir removed" "" "$(find "$PRE" -mindepth 1)"
lacks "interrupted preflight: never detached" "launchctl bootstrap" "$(calls)"

# 22. macOS (#835): sessions that survive the restart on a PTY holder lose
#     node's Local Network access. A local Darwin deploy that restarted agentd
#     lists them at the end and says to recreate them.
bash -c 'exec -a "agentd __pty-holder" sleep 300' & FAKE_H3=$!
trap 'kill "$FAKE_HOLDER" "${FAKE_AGENTD:-$FAKE_HOLDER}" "${FAKE_H2:-$FAKE_HOLDER}" "$FAKE_H3" 2>/dev/null; chmod -R u+w "$TMP" 2>/dev/null; rm -rf "$TMP"' EXIT
python3 -c 'import socket, sys; socket.socket(socket.AF_UNIX).bind(sys.argv[1])' "$TMP/h3.sock"
for _ in 1 2 3 4 5 6 7 8 9 10; do
    [[ "$(ps -o command= -p "$FAKE_H3" 2>/dev/null)" == *"agentd __pty-holder"* ]] && break
    sleep 0.1
done
held_session() { printf '{"id":"held-835","name":"lead-835","state":2,"agent_pid":%s,"holder_socket":"%s","holder_pid":%s}' "$$" "$TMP/h3.sock" "$FAKE_H3" > "$SB/sessions/held.json"; }
nohold_session() { printf '{"id":"nohold-835","name":"old-835","state":2,"agent_pid":%s}' "$$" > "$SB/sessions/nohold.json"; }
RUNNING=$'\tstate = running\n\tpid = 4242'

reset; held_session; nohold_session
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_AGENTD_PRINT="$RUNNING" -- --force
check "lost LAN (darwin, live): exit" 0 "$rc"
has "lost LAN (darwin, live): warns" "lost node's Local Network access" "$out"
has "lost LAN (darwin, live): says recreate" "recreate them" "$out"
has "lost LAN (darwin, live): names the badge" '"lost LAN"' "$out"
tail_out="${out#*lost node\'s Local Network access}"
has "lost LAN (darwin, live): lists the held session" "lead-835 (held-835, holder $FAKE_H3, pid $$)" "$tail_out"
# Negative case: nohold_session is a live session (running agent_pid) with no
# holder, so its line has no ", holder N" part; it must be absent from the
# warning block by both id and name.
lacks "lost LAN (darwin, live): no-holder session id not listed (it died)" "nohold-835" "$tail_out"
lacks "lost LAN (darwin, live): no-holder session name not listed" "old-835" "$tail_out"
check "lost LAN (darwin, live): printed after Deploy complete!" yes "$(before "Deploy complete!" "lost node's Local Network access" "$out")"

reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_AGENTD_PRINT="$RUNNING" -- --force
check "lost LAN (darwin, none live): exit" 0 "$rc"
lacks "lost LAN (darwin, none live): no warning" "Local Network access" "$out"

reset; held_session
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 -- --force
check "lost LAN (darwin, not restarted): exit" 0 "$rc"
lacks "lost LAN (darwin, not restarted): no warning" "Local Network access" "$out"

reset; held_session
run AGENTD_DEPLOY_OS=Linux AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_AGENTD_PRINT="$RUNNING" -- --force
check "lost LAN (linux local): exit" 0 "$rc"
lacks "lost LAN (linux local): no warning" "Local Network access" "$out"

reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok STUB_SSH_LIVE="lead-835 (held-835, holder 9, pid 7)" -- --host remote1 --force
check "lost LAN (remote): exit" 0 "$rc"
lacks "lost LAN (remote): no warning" "Local Network access" "$out"
kill "$FAKE_H3" 2>/dev/null || true

if [[ $fails -eq 0 ]]; then echo "all passed"; else echo "$fails failed"; exit 1; fi
