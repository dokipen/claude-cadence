#!/usr/bin/env bash
# Tests for deploy.sh's --detach path, self-kill guard, sandbox overrides and
# macOS code signing.
# deploy.sh runs from a copy of the service tree under a temp dir; launchctl,
# systemd-run, systemctl, ssh, sudo, scp, pgrep, pkill, make, codesign and
# security are stubbed on PATH
# (a canary checks this first), so nothing touches a real agentd.
# Run: bash install/test-deploy.sh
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
lacks() { # desc needle haystack
    if [[ "$3" != *"$2"* ]]; then echo "ok   - $1"; else echo "FAIL - $1: unexpected [$2]"; fails=$((fails + 1)); fi
}
# GNU first: GNU `stat -f` succeeds (it prints filesystem info), BSD `stat -c` fails.
mode() { stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1"; }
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
        [[ -z "${STUB_BOOTSTRAP_FAIL:-}" ]] || exit 5 ;;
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
if [[ "$*" == *"bash -s"* ]]; then printf '%s' "${STUB_SSH_LIVE:-}"; fi
exit 0
EOF
cat > "$STUBS/sudo" <<'EOF'
#!/usr/bin/env bash
echo "sudo $*" >> "$CALLS"
# Only ever reached from the ssh stub's fake-root branch.
: "${REMOTE_ROOT:?sudo stub: REMOTE_ROOT unset}"
[[ -z "${STUB_SUDO_FAIL:-}" ]] || exit 1   # e.g. sudo -n needing a password
[[ "$1" != -n ]] || shift
exec "$@"
EOF
cat > "$STUBS/scp" <<'EOF'
#!/usr/bin/env bash
echo "scp $*" >> "$CALLS"
EOF
cat > "$STUBS/pgrep" <<'EOF'
#!/usr/bin/env bash
echo "pgrep $*" >> "$CALLS"
exit 0
EOF
cat > "$STUBS/pkill" <<'EOF'
#!/usr/bin/env bash
echo "pkill $*" >> "$CALLS"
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
for c in launchctl systemd-run systemctl ssh sudo scp pgrep pkill make codesign security; do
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
    rm -f "$CALLS" "$CALLS.plist" "$SB/sessions"/*.json "$SB/config/env" "$SB/config/start.sh"; rm -rf "$SB/logs"
    rm -f "$SB/bin/agentd.req" "$SVC/agentd.req"
    rm -rf "$REMOTE"; mkdir -p "$UNITDIR"
    printf '%s\n' "[Service]" "ExecStart=/usr/local/bin/agentd --config /etc/agentd/config.yaml" > "$UNIT"
}
live_caller() { printf '{"id":"%s","name":"lead-722","state":2,"agent_pid":%s}' "$CALLER" "$$" > "$SB/sessions/caller.json"; }

# run <env assignments...> -- <deploy args...>; sets rc and out
run() {
    local -a envs=()
    while [[ "$1" != "--" ]]; do envs+=("$1"); shift; done
    shift
    rc=0
    out="$(env -u AGENTD_SESSION_ID -u AGENTD_DEPLOY_CALLER_SESSION -u HUB_AGENT_TOKEN \
        -u AGENTD_DEPLOY_HUB_TOKEN -u AGENTD_DEPLOY_HUB_TOKEN_FILE \
        PATH="$STUBS:$PATH" CALLS="$CALLS" REMOTE_ROOT="$REMOTE" \
        AGENTD_LABEL=com.cadence.agentd-test AGENTD_DEPLOY_LABEL=com.cadence.agentd-deploy-test \
        AGENTD_BIN_DIR="$SB/bin" AGENTD_CONFIG_DIR="$SB/config" AGENTD_ROOT_DIR="$SB/root" \
        AGENTD_PLIST_DIR="$SB/plists" AGENTD_DEPLOY_LOG_DIR="$SB/logs" \
        ${envs[@]+"${envs[@]}"} bash "$DEPLOY" --name test "$@" 2>&1 < /dev/null)" || rc=$?
}
calls() { cat "$CALLS" 2>/dev/null || true; }
logpath() { printf '%s\n' "$out" | sed -n 's/^DEPLOY_LOG=//p'; }

# 1. Inside a session, local, without --detach: refuse before doing anything.
reset
run AGENTD_SESSION_ID="$CALLER" -- --force
check "in-session foreground deploy refused" 1 "$rc"
has "refusal explains --detach" "--detach" "$out"
has "refusal names the session" "$CALLER" "$out"
check "refusal runs no commands" "" "$(calls)"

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
trap 'kill "$FAKE_HOLDER" 2>/dev/null; rm -rf "$TMP"' EXIT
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
if command -v plutil >/dev/null 2>&1; then
    check "agentd plist lints" 0 "$(plutil -lint -s "$SB/plists/com.cadence.agentd-test.plist" >/dev/null 2>&1; echo $?)"
fi
lacks "no ssh token read" "ssh" "$c"
has "job without pid: not reported running" "agentd is not running" "$out"

# 13b. Redeploy over an existing binary (#702): replaced by rename, never
#      rewritten in place (running PTY holders execute the old file); no temp
#      file left; "running" only when launchd shows a pid.
reset
printf 'old' > "$SB/bin/agentd"
exec 9< "$SB/bin/agentd"   # a "running holder" keeps the old inode open
old_ino="$(ls -i "$SB/bin/agentd" | awk '{print $1}')"
run AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_AGENTD_PRINT=$'\tstate = running\n\tpid = 4242' -- --force
check "redeploy exit" 0 "$rc"
check "new binary content installed" "fake" "$(cat "$SB/bin/agentd")"
check "old inode untouched (holder still sees old bytes)" "old" "$(cat <&9)"
exec 9<&-
lacks "binary inode replaced" "$old_ino" "$(ls -i "$SB/bin/agentd" | awk '{print $1}')"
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
has "explains caller runs there" "runs on remote1" "$out"
lacks "nothing stopped" "systemctl stop" "$(calls)"

# 16. Remote, in-session, caller elsewhere: allowed (no self-kill).
reset
run AGENTD_SESSION_ID="$CALLER" AGENTD_DEPLOY_HUB_TOKEN=tok -- --host remote1
check "remote deploy from another host allowed" 0 "$rc"
has "remote deploy completes" "Deploy complete!" "$out"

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

# 20. macOS code signing (#805): a stable Apple identity, picked from the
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
has "prefers Developer ID" "codesign --force --sign $DEVID --identifier com.cadence.agentd --timestamp=none $SVC/agentd" "$c"
has "verifies the signature" "codesign --verify --strict $SVC/agentd" "$c"
check "signs before stopping agentd" yes "$(before "codesign --force" "launchctl bootout" "$c")"
check "installed binary carries the stable requirement" "identifier \"com.cadence.agentd\" and certificate leaf = H\"$DEVID\"" "$(cat "$SVC/agentd.req")"
has "prints the requirement" "agentd designated requirement: identifier \"com.cadence.agentd\"" "$out"
lacks "no identity-change warning on first install" "code identity changed" "$out"

reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_IDENTITIES="  1) $APPDEV \"Apple Development: Dev (TEAM1)\"" -- --force
has "falls back to Apple Development" "codesign --force --sign $APPDEV" "$(calls)"

reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 AGENTD_CODESIGN_IDENTITY="My Cert" STUB_IDENTITIES="$IDS" -- --force
has "explicit identity wins" "codesign --force --sign My Cert --identifier com.cadence.agentd" "$(calls)"
lacks "explicit identity skips the keychain lookup" "security find-identity" "$(calls)"

# Same identity as the installed binary: no re-approval warning; a different one warns.
reset
printf 'identifier "com.cadence.agentd" and certificate leaf = H"%s"' "$DEVID" > "$SB/bin/agentd.req"
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_IDENTITIES="$IDS" -- --force
lacks "same identity: no warning" "code identity changed" "$out"
reset
printf 'cdhash H"oldbuild"' > "$SB/bin/agentd.req"
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 STUB_IDENTITIES="$IDS" -- --force
has "changed identity: Local Network warning" "Privacy & Security > Local Network" "$out"

# No identity: ad-hoc, still deploys, warns about the lost grant.
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 -- --force
check "ad-hoc deploy exit" 0 "$rc"
has "ad-hoc signs with fixed identifier" "codesign --force --sign - --identifier com.cadence.agentd" "$(calls)"
has "ad-hoc warns about Local Network" "loses its Local Network permission" "$out"
has "ad-hoc deploy completes" "Deploy complete!" "$out"

# Identity signing fails or hangs: ad-hoc fallback, still before agentd stops.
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

# --detach: preflight in the caller signs a scratch copy, never the build.
# A private TMPDIR keeps the scratch copies (and the stub's .req sidecars) here.
PRE="$TMP/preflight"; mkdir -p "$PRE"
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 TMPDIR="$PRE" STUB_IDENTITIES="$IDS" -- --detach
check "detach with preflight exit" 0 "$rc"
has "preflight signs a scratch copy" "codesign --force --sign $DEVID --identifier com.cadence.agentd --timestamp=none" "$(calls)"
has "preflight uses a scratch file" "agentd-codesign-preflight." "$(calls)"
lacks "preflight never signs the build" "$SVC/agentd" "$(calls)"
reset
run AGENTD_DEPLOY_OS=Darwin AGENTD_DEPLOY_HUB_TOKEN=tok-123 TMPDIR="$PRE" STUB_IDENTITIES="$IDS" STUB_CODESIGN_FAIL=1 -- --detach
check "failed preflight still detaches" 0 "$rc"
has "failed preflight warns" "will fall back to ad-hoc signing" "$out"
check "no preflight scratch file left" "" "$(find "$PRE" -name 'agentd-codesign-preflight.*' ! -name '*.req')"

if [[ $fails -eq 0 ]]; then echo "all passed"; else echo "$fails failed"; exit 1; fi
