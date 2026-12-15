#!/usr/bin/env bash
set -euo pipefail

# Deploy agentd to a named host.
# Handles both local (macOS/launchd) and remote (Linux/systemd via SSH) targets.
#
# Usage: bash install/deploy.sh --name <agent-name> [--host <ssh-host>] [--hub-url <ws-url>]
#   --name       Agent name for hub registration (e.g., bootsy, mac)
#   --host       SSH hostname for remote deploy. Omit for local macOS install.
#   --hub-url    Hub WebSocket URL (default: wss://cadence.whatisbackdoor.com/ws/agent
#                for local, ws://127.0.0.1:4200/ws/agent for remote: the hub runs
#                on the remote host itself)
#   --hub-env    Path to agent-hub env file to read HUB_AGENT_TOKEN from.
#                For remote: reads from --hub-host:/etc/agent-hub/env
#   --hub-host   SSH host where agent-hub runs, for reading tokens (default: bootsy)
#   --force      Proceed even if live sessions without a PTY holder exist.
#                Sessions with a live holder (#700) survive the restart and are
#                only listed. Sessions without one (started before the holder
#                upgrade) lose their terminal when agentd stops (Claude Code
#                exits; other processes are orphaned); without --force the
#                deploy refuses while any are live.
#   --detach     Run the deploy once, detached from the caller's process tree, and
#                print the log path. Required when run from inside an agentd
#                session ($AGENTD_SESSION_ID set) that has no PTY holder, or whose
#                holder can't be checked: restarting agentd kills such a session,
#                and with it a non-detached deploy, which can leave agentd stopped.
#                A session with a holder (#700) survives the restart and can
#                deploy in the foreground (#851). For --host, this applies when
#                the caller's session runs on that host.
#                macOS: one-shot launchd job (no KeepAlive).
#                Linux: systemd-run --user --collect.
#                Never use `launchctl submit` for this: submitted jobs are
#                KeepAlive and re-run the deploy (restarting agentd) until removed.
#
#                The self-kill guard keys off $AGENTD_SESSION_ID only: clearing
#                it (env -i, sudo, ssh localhost) bypasses the refusal, leaving
#                just the live-session check (which --force overrides).
#
# Upgrading an install.sh install (local, #810): when <plist dir>/<label>.plist
# runs "<path>/agentd --config <config>" (the shape agentd.plist.tmpl renders)
# instead of deploy.sh's "/bin/bash <config dir>/start.sh", the deploy upgrades
# that install in place: it replaces the binary at the plist's path (temp file
# + rename), keeps the plist, config, root_dir (WorkingDirectory), hub url and
# HUB_AGENT_TOKEN (the plist's EnvironmentVariables) as they are, and restarts
# the existing launchd job. --hub-url, --hub-host and any handed-over token are
# not used (no ssh); to rotate the token, edit the plist as install.sh says.
# When the binary's dir is not writable (install.sh's /usr/local/bin is
# root-owned) it uses `sudo -n`, prompts for sudo on a terminal, or, with no
# terminal (e.g. --detach), stops before changing anything and prints the
# commands to run by hand. sudo tickets are per terminal on macOS, so a
# caller's cached `sudo -n` may not carry over to the --detach child; the child
# then stops with the "needs root" message before anything is stopped. Without
# NOPASSWD sudo, run the deploy from a terminal instead of with --detach.
# A plist of any other shape is refused untouched. When sudo is needed, the
# binary's path must not run through a symlink that isn't root-owned; the
# binary must always be a plain file. In both local shapes everything that can
# fail (sudo, staging the new binary, the config edit) runs before agentd is
# stopped; if anything after the stop fails, a job this deploy booted out is
# bootstrapped again.
#
# Sandbox overrides (testing only; defaults target the real install). Set all
# five or none: a partial set is refused so a test deploy can never stop or
# overwrite the installed agentd. The stale-process kill always matches only
# an agentd whose command line starts with "<agentd> --config <config file>";
# with them set, <agentd> must also be "<bin dir>/agentd". When a sandbox plist
# has the install.sh shape, its binary and config dirs must both resolve
# (symlinks followed) to paths under the resolved "$(dirname AGENTD_PLIST_DIR)"
# (the sandbox dir, which must not resolve to /), else the deploy is refused.
#   AGENTD_LABEL            launchd label of agentd (default com.cadence.agentd)
#   AGENTD_BIN_DIR          binary dir (default ~/bin)
#   AGENTD_CONFIG_DIR       config dir (default ~/.config/agentd)
#   AGENTD_ROOT_DIR         root_dir (default ~/lib/agentd)
#   AGENTD_PLIST_DIR        plist dir (default ~/Library/LaunchAgents)
#   AGENTD_DEPLOY_LABEL     --detach launchd label / systemd unit prefix
#                           (default com.cadence.agentd-deploy)
#   AGENTD_DEPLOY_LOG_DIR   --detach log dir (default ~/.local/state/agentd-deploy)
#   AGENTD_DEPLOY_OS        override `uname -s` for --detach and for macOS code
#                           signing (Darwin|Linux)
#
# macOS signing (local deploys; see "macOS code signing" below):
#   AGENTD_CODESIGN_IDENTITY  codesign identity name or SHA-1; "-" = ad-hoc.
#                             Default: first valid Apple Development, else
#                             Developer ID Application identity in the keychain.
#   AGENTD_CODESIGN_TIMEOUT   seconds to wait for codesign (default 60)
#   AGENTD_CODESIGN_ALLOW_ADHOC  set to 1 to let a failed identity signing fall
#                             back to ad-hoc when it would otherwise refuse (an
#                             explicit identity, or an identity-signed install)
#   AGENTD_DEPLOY_HUB_TOKEN if set, used instead of reading HUB_AGENT_TOKEN over
#                           ssh (a dedicated name: sessions inherit HUB_AGENT_TOKEN
#                           from agentd's env, which must not leak in). --detach
#                           hands it to the child via a 0600 file, never argv/env.
#   AGENTD_DEPLOY_PLUTIL    plutil to read plists with (default plutil); a
#                           missing command forces the python3 plistlib fallback

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
SERVICE_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

NAME=""
HOST=""
HUB_URL=""
HUB_HOST="bootsy"
FORCE="false"
DETACH="false"
LABEL="${AGENTD_LABEL:-com.cadence.agentd}"
DEPLOY_LABEL="${AGENTD_DEPLOY_LABEL:-com.cadence.agentd-deploy}"
# Session ID of the agent that started this deploy: set directly when run in a
# session, or handed to the detached child (which runs outside any session).
CALLER_SESSION="${AGENTD_DEPLOY_CALLER_SESSION:-${AGENTD_SESSION_ID:-}}"

# --- Helpers ---

info()  { printf "\033[1;34m==>\033[0m %s\n" "$1"; }
warn()  { printf "\033[1;33mWarning:\033[0m %s\n" "$1"; }

# strip_ttyd_block FILE — remove a deprecated top-level `ttyd:` block (the key
# line plus its indented/blank/comment continuation lines) from FILE, keeping a
# .bak copy. Direct terminal mode via ttyd.advertise_address is deprecated; a
# stale value silently breaks terminal connects (see #682). Relay is the default.
strip_ttyd_block() {
    local file="$1"
    grep -q '^ttyd:' "$file" 2>/dev/null || return 0
    warn "Deprecated 'ttyd:' block (e.g. ttyd.advertise_address) found in $file; removing it so terminal connections use the hub relay. Backup: $file.bak"
    cp -p "$file" "$file.bak"
    # Only indented lines belong to the block; a column-0 comment or blank line
    # ends it. Write back in place (cat >) to preserve the file's mode/owner.
    awk '
        /^ttyd:/ { skip=1; next }
        skip && /^[[:space:]]+[^[:space:]]/ { next }
        skip && /^[[:space:]]*$/ { next }
        { skip=0; print }
    ' "$file.bak" > "$file.tmp" && cat "$file.tmp" > "$file" && rm -f "$file.tmp"
}

error() { printf "\033[1;31mError:\033[0m %s\n" "$1" >&2; exit 1; }

# shellcheck source=lib-sessions.sh
source "$SCRIPT_DIR/lib-sessions.sh"

sed_escape() {
    printf '%s' "$1" | sed 's/[&/|\\]/\\&/g'
}

xml_escape() {
    printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g' -e 's/"/\&quot;/g'
}

# Appended to the caller's line in live-session listings.
CALLER_MARK="  <-- caller: the session running this deploy"

# mark_caller <live-sessions-output> — tag the line of the session that started
# this deploy, so the --force listing shows that the caller dies too.
mark_caller() {
    local live="$1"
    if [[ -z "$CALLER_SESSION" || -z "$live" ]]; then
        printf '%s' "$live"
        return 0
    fi
    # Match the id only in the line's last "(...)" group, the one
    # live_sessions writes, so a session NAME containing "(<id>," can't
    # be mistaken for the caller (#851).
    printf '%s\n' "$live" | CALLER_ID="($CALLER_SESSION," awk '{
        p = 0
        while ((i = index(substr($0, p + 1), "(")) > 0) p += i
        if (p > 0 && index(substr($0, p), ENVIRON["CALLER_ID"]) == 1) print $0 CALLER_MARK; else print
    }' CALLER_MARK="$CALLER_MARK"
}

# warn_caller <marked-live-sessions-output> — only reached when the guard let
# the deploy continue, i.e. no live sessions or --force.
warn_caller() {
    if [[ -n "$CALLER_SESSION" ]] && caller_lacks_holder "$1"; then
        warn "This includes the calling session $CALLER_SESSION: it has no PTY holder and will die when agentd stops."
    fi
}

# caller_lacks_holder <marked-live-sessions-output> — true if any line
# marked as the caller is listed as live without a PTY holder.
caller_lacks_holder() {
    # No pipe into grep -q: under pipefail an early exit could SIGPIPE the
    # writer and turn "lacks a holder" into a non-zero (held) result.
    local marked
    marked="$(printf '%s\n' "$1" | grep -F -- "$CALLER_MARK")" || return 1
    grep -qvE ", holder [0-9]+, pid [0-9]+\)$CALLER_MARK\$" <<< "$marked"
}

# caller_marked <marked-live-sessions-output> — true if the caller is listed.
caller_marked() {
    [[ "$1" == *"$CALLER_MARK" || "$1" == *"$CALLER_MARK"$'\n'* ]]
}

# refuse_unheld_caller <marked-live-sessions-output> <where> — a foreground
# deploy run from a session WITHOUT a PTY holder dies with that session when
# agentd stops, and can leave agentd stopped. Sessions with a holder (#700)
# survive the restart, so a foreground deploy from one is allowed (#851).
refuse_unheld_caller() {
    [[ "$DETACH" != "true" && -n "${AGENTD_SESSION_ID:-}" ]] || return 0
    if caller_lacks_holder "$1"; then
        error "This session ($AGENTD_SESSION_ID) runs on $2 and has no PTY holder: restarting agentd ends it, and this deploy would die with it (possibly leaving agentd stopped). Re-run with --detach (plus --force to accept ending sessions without a holder) and read the printed log path. Never use 'launchctl submit': its jobs are KeepAlive and re-run the deploy until removed."
    fi
}

# refuse_unchecked_caller <probe-status|unlisted> <where> — fail closed for a
# foreground in-session deploy when the probe can't say whether the caller
# has a PTY holder (#851).
refuse_unchecked_caller() {
    [[ "$DETACH" != "true" && -n "${AGENTD_SESSION_ID:-}" && "$1" != "0" ]] || return 0
    local why="live-session probe status $1"
    [[ "$1" == "unlisted" ]] && why="its session file exists but the probe did not list it"
    error "Running inside agentd session $AGENTD_SESSION_ID and could not check whether it has a PTY holder on $2 ($why). Re-run with --detach and read the printed log path."
}

check_live_local() {
    local config_file="$1" live status=0
    info "Checking for live sessions..."
    live="$(live_sessions "$config_file")" || status=$?
    live="$(mark_caller "$live")"
    refuse_unchecked_caller "$status" "localhost"
    # The probe skips session files it can't read or whose agent isn't alive.
    # If the caller's own file is there but unlisted, its holder is unknown.
    if [[ "$DETACH" != "true" && -n "${AGENTD_SESSION_ID:-}" ]] && ! caller_marked "$live"; then
        local sdir
        if sdir="$(session_dir "$config_file")" && [[ -e "$sdir/$AGENTD_SESSION_ID.json" ]]; then
            refuse_unchecked_caller "unlisted" "localhost"
        fi
    fi
    refuse_unheld_caller "$live" "localhost"
    guard_live_sessions "$FORCE" "localhost" "$live" "$status"
    warn_caller "$live"
    if [[ "$status" -eq 0 ]]; then LIVE_BEFORE_RESTART="$live"; fi
}

# Set by check_live_local and deploy_local, read by warn_lost_lan (#835).
LIVE_BEFORE_RESTART=""
AGENTD_RESTARTED="false"

# warn_lost_lan — macOS only (#835): a session that survives the agentd
# restart on its PTY holder (#700) loses node's Local Network access (node
# gets EHOSTUNREACH to LAN hosts; curl still works), even with stable signing.
# Only recreating the session fixes it. Sessions without a holder died with
# the restart and are not listed. Printed last, so it is not scrolled away.
warn_lost_lan() {
    [[ "$MODE" == "local" && "$CODESIGN_OS" == "Darwin" && "$AGENTD_RESTARTED" == "true" ]] || return 0
    local held count
    held="$(printf '%s\n' "$LIVE_BEFORE_RESTART" | sed 's/  <-- caller: [^()]*$//' |
        grep -E ', holder [0-9]+, pid [0-9]+\)$' || true)"
    [[ -n "$held" ]] || return 0
    count="$(printf '%s\n' "$held" | grep -c .)"
    warn "$count session(s) were live before this agentd restart and have lost node's Local Network access (node gets EHOSTUNREACH to LAN hosts; curl still works). Granting the permission does not repair them: recreate them. The hub session list and the UI mark them \"lost LAN\" (stale_network):"
    printf '%s\n' "$held" | sed 's/^/    /' >&2
}

check_live_remote() {
    local remote_config="$1" live status=0
    info "Checking for live sessions on $HOST..."
    live="$(printf '%s\n%s\nlive_sessions %q sudo\n' "$(declare -f session_dir)" "$(declare -f live_sessions)" "$remote_config" | ssh -- "$HOST" bash -s)" || status=$?
    live="$(mark_caller "$live")"
    # ssh exit 255 means the connection itself failed: guard treats it as a probe failure.
    refuse_unchecked_caller "$status" "$HOST"
    refuse_unheld_caller "$live" "$HOST"
    guard_live_sessions "$FORCE" "$HOST" "$live" "$status"
    warn_caller "$live"
}

# validate_token TOKEN — the token is written into env files that start.sh /
# systemd read; reject anything that could break out of a KEY=value line.
validate_token() {
    if [[ ! "$1" =~ ^[A-Za-z0-9._~+/=-]+$ ]]; then
        error "Hub token contains unexpected characters; refusing to write it to env files."
    fi
}

# ere_escape STRING — escape ERE metacharacters for pgrep/pkill -f.
ere_escape() {
    printf '%s' "$1" | sed 's/[][\.*^$+?(){}|]/\\&/g'
}

validate_yaml_string() {
    local value="$1" field="$2"
    if [[ "$value" == *'"'* || "$value" == *$'\n'* || "$value" == *$'\r'* || "$value" == *'\'* ]]; then
        error "$field must not contain double-quotes, newlines, carriage returns, or backslashes"
    fi
}

# plist_get FILE KEYPATH — print the scalar at KEYPATH in plist FILE.
# KEYPATH is dot-separated; integer components index arrays (plutil's keypath
# syntax, e.g. ProgramArguments.0). A missing key prints nothing and returns
# nonzero. Scalars only: for a dict/array plutil prints its keys/count while
# the fallback fails, and no caller asks for one. plutil ships with macOS; the python3
# plistlib fallback (-I: ignore the environment and cwd) covers hosts without it.
# AGENTD_DEPLOY_PLUTIL (testing only) names another plutil, e.g. a missing one
# to force the fallback.
plist_get() {
    local file="$1" keypath="$2" out plutil="${AGENTD_DEPLOY_PLUTIL:-plutil}"
    if command -v "$plutil" >/dev/null 2>&1; then
        out="$("$plutil" -extract "$keypath" raw -o - "$file" 2>/dev/null)" || return 1
    else
        out="$(python3 -I -c '
import plistlib, sys
with open(sys.argv[1], "rb") as f:
    v = plistlib.load(f)
for k in sys.argv[2].split("."):
    v = v[int(k)] if isinstance(v, list) else v[k]
if isinstance(v, (dict, list)):
    sys.exit(1)
print(("true" if v else "false") if isinstance(v, bool) else v)
' "$file" "$keypath" 2>/dev/null)" || return 1
    fi
    printf '%s\n' "$out"
}

# phys_dir DIR — print DIR with every symlink resolved; fails if it can't be
# entered (missing, not a dir, no permission).
phys_dir() {
    (cd -- "$1" 2>/dev/null && pwd -P)
}

# user_symlink_in PATH — print the first component of absolute PATH that is a
# symlink not owned by root, and succeed; fail if there is none. Root-owned
# links (macOS /var, /tmp, /etc) can only be retargeted by root; any other
# link could steer a root-owned write somewhere else.
user_symlink_in() {
    local p="" part
    local -a parts
    IFS=/ read -r -a parts <<< "${1#/}"
    for part in "${parts[@]}"; do
        [[ -n "$part" ]] || continue
        p="$p/$part"
        # find -P (the default) tests the link itself, not its target.
        if [[ -L "$p" && -z "$(find "$p" -maxdepth 0 -user 0 2>/dev/null)" ]]; then
            printf '%s\n' "$p"
            return 0
        fi
    done
    return 1
}

# needs_root_error BIN — BIN's dir is not writable (e.g. root-owned) and sudo can't
# be used here (no cached credentials and no terminal to prompt on). Stops
# before anything is changed and says exactly what to run instead.
needs_root_error() {
    # Every path is %q-quoted so the command pastes into bash or zsh as is;
    # the temp name comes from mktemp, like the deploy's own (no predictable
    # name a planted symlink could redirect the root-owned copy through).
    local bin="$1" svc tmpl target
    svc="$(printf '%q' "$SERVICE_DIR")"
    tmpl="$(printf '%q' "$(dirname "$bin")/.agentd.new.XXXXXX")"
    target="$(printf '%q' "gui/$(id -u)/$LABEL")"
    error "Replacing $bin needs root ($(dirname "$bin") is not writable) and sudo cannot prompt here (no terminal); nothing was changed. Run deploy.sh from a terminal instead, or by hand: make -C $svc build && t=\"\$(sudo mktemp $tmpl)\" && sudo cp $svc/agentd \"\$t\" && sudo chmod 755 \"\$t\" && sudo mv -f \"\$t\" $(printf '%q' "$bin") && launchctl kickstart -k $target"
}

# --- Argument parsing ---

while [[ $# -gt 0 ]]; do
    case "$1" in
        --name) NAME="$2"; shift 2 ;;
        --host) HOST="$2"; shift 2 ;;
        --hub-url) HUB_URL="$2"; shift 2 ;;
        --hub-host) HUB_HOST="$2"; shift 2 ;;
        --force) FORCE="true"; shift ;;
        --detach) DETACH="true"; shift ;;
        -h|--help)
            echo "Usage: $(basename "$0") --name <agent-name> [--host <ssh-host>] [--hub-url <ws-url>] [--hub-host <ssh-host>] [--force] [--detach]"
            exit 0
            ;;
        *) error "Unknown argument: $1" ;;
    esac
done

[[ -z "$NAME" ]] && error "--name is required"

# Validate NAME — alphanumeric, hyphens, underscores only
if [[ ! "$NAME" =~ ^[a-zA-Z0-9_-]+$ ]]; then
    error "Invalid name '$NAME'. Must match [a-zA-Z0-9_-]+"
fi

# --- Detect deploy mode ---

if [[ -n "$HOST" ]]; then
    MODE="remote"
    [[ -z "$HUB_URL" ]] && HUB_URL="ws://127.0.0.1:4200/ws/agent"
else
    MODE="local"
    [[ -z "$HUB_URL" ]] && HUB_URL="wss://cadence.whatisbackdoor.com/ws/agent"
fi

validate_yaml_string "$HUB_URL" "hub-url"

# A deploy run from inside an agentd session is refused only if that session
# has no PTY holder (refuse_unheld_caller, called from check_live_local and
# check_live_remote before anything is stopped, #851).

# --- Sandbox overrides: all or nothing; labels must be plain names ---
SANDBOX="false"
sandbox_set=0
for v in AGENTD_LABEL AGENTD_BIN_DIR AGENTD_CONFIG_DIR AGENTD_ROOT_DIR AGENTD_PLIST_DIR; do
    if [[ -n "${!v:-}" ]]; then sandbox_set=$((sandbox_set + 1)); fi
done
if [[ $sandbox_set -eq 5 ]]; then
    SANDBOX="true"
elif [[ $sandbox_set -ne 0 ]]; then
    error "Partial sandbox override: set all of AGENTD_LABEL, AGENTD_BIN_DIR, AGENTD_CONFIG_DIR, AGENTD_ROOT_DIR, AGENTD_PLIST_DIR, or none."
fi
for v in LABEL DEPLOY_LABEL; do
    if [[ ! "${!v}" =~ ^[A-Za-z0-9._-]+$ || "${!v}" == *..* ]]; then
        error "Invalid $v '${!v}'. Must match [A-Za-z0-9._-]+ without '..'."
    fi
done

# --- Local paths (overridable for sandbox testing; see header) ---

BIN_DIR="${AGENTD_BIN_DIR:-$HOME/bin}"
CONFIG_DIR="${AGENTD_CONFIG_DIR:-$HOME/.config/agentd}"
ROOT_DIR="${AGENTD_ROOT_DIR:-$HOME/lib/agentd}"
PLIST_DIR="${AGENTD_PLIST_DIR:-$HOME/Library/LaunchAgents}"
REMOTE_CONFIG="/etc/agentd/config.yaml"
DROPIN_DIR="/etc/systemd/system/agentd.service.d"
KILLMODE_DROPIN="# Managed by deploy.sh (#701): stop/restart signal only agentd, not session children.
[Service]
KillMode=process"

# --- Local: upgrade an install.sh install in place (#810; see header) ---
# Decided before --detach so the caller's live-session check reads the adopted
# config, and before the token read so an adopted install needs no ssh.
ADOPT="false"
ADOPT_BIN=""
ADOPT_CONFIG=""
ADOPT_ROOT=""
PLIST="$PLIST_DIR/$LABEL.plist"
if [[ "$MODE" == "local" && -f "$PLIST" ]]; then
    plist_args=()
    while [[ ${#plist_args[@]} -lt 16 ]] && arg="$(plist_get "$PLIST" "ProgramArguments.${#plist_args[@]}")"; do
        plist_args+=("$arg")
    done
    if [[ "${plist_args[0]:-}" == "/bin/bash" ]]; then
        :   # deploy.sh's own plist (start.sh): the regular local deploy below
    elif [[ ${#plist_args[@]} -eq 3 && "${plist_args[0]}" == */agentd &&
            "${plist_args[1]}" == "--config" && -n "${plist_args[2]}" ]]; then
        ADOPT="true"
        ADOPT_BIN="${plist_args[0]}"
        ADOPT_CONFIG="${plist_args[2]}"
        ADOPT_ROOT="$(plist_get "$PLIST" WorkingDirectory)" || ADOPT_ROOT=""
    else
        # Only argv0 and the count: later arguments can carry secrets.
        error "Unrecognized launchd plist $PLIST (ProgramArguments: ${#plist_args[@]} argument(s), the first '${plist_args[0]:-<none>}'). Refusing to overwrite it; expected deploy.sh's '/bin/bash <start.sh>' or install.sh's '<dir>/agentd --config <config>'. Move it aside (launchctl bootout gui/$(id -u)/$LABEL first) to let deploy.sh install its own."
    fi
fi
if [[ "$ADOPT" == "true" ]]; then
    for v in ADOPT_BIN ADOPT_CONFIG; do
        # These reach mktemp/mv/pkill patterns: plain absolute paths only.
        if [[ "${!v}" != /* || "${!v}" == *[[:cntrl:]]* ||
                "${!v}" == */../* || "${!v}" == */.. ]]; then
            error "Launchd plist $PLIST has an unusable path in ProgramArguments; expected an absolute path without '..' or control characters."
        fi
    done
    # WorkingDirectory is only printed, but must not smuggle terminal escapes.
    if [[ "$ADOPT_ROOT" == *[[:cntrl:]]* ]]; then
        error "Launchd plist $PLIST has control characters in WorkingDirectory."
    fi
    # Checked first so a missing dir says so (a stat only; nothing is touched).
    adopt_bin_dir="$(dirname "$ADOPT_BIN")"
    [[ -d "$adopt_bin_dir" ]] ||
        error "Binary dir $adopt_bin_dir (from $PLIST) does not exist; nothing was changed. Re-run install.sh, or fix the plist."
    # A test plist must never make deploy.sh adopt the real install: in sandbox
    # mode the plist's binary and config must live under the sandbox dir (the
    # parent of AGENTD_PLIST_DIR), or a stray /usr/local/bin/agentd in a test
    # plist would replace and restart the installed agentd. Compared after
    # resolving symlinks, so a link inside the sandbox can't point out of it;
    # anything that can't be resolved is refused.
    if [[ "$SANDBOX" == "true" ]]; then
        sandbox_root="$(phys_dir "$(dirname "$AGENTD_PLIST_DIR")")" ||
            error "Sandbox deploy: cannot resolve the sandbox dir $(dirname "$AGENTD_PLIST_DIR"). Refusing to adopt $PLIST."
        [[ "$sandbox_root" != "/" ]] ||
            error "Sandbox deploy: the sandbox dir resolves to /, so nothing would be outside the sandbox. Refusing to adopt $PLIST."
        for v in ADOPT_BIN ADOPT_CONFIG; do
            resolved="$(phys_dir "$(dirname "${!v}")")" ||
                error "Sandbox deploy: cannot resolve $(dirname "${!v}") from $PLIST; refusing it as outside the sandbox ($sandbox_root)."
            if [[ "$resolved/" != "$sandbox_root/"* ]]; then
                error "Sandbox deploy: $PLIST points at ${!v}, outside the sandbox ($sandbox_root). Refusing to adopt it."
            fi
        done
        # strip_ttyd_block writes through a symlinked config, i.e. possibly
        # outside the sandbox.
        if [[ -L "$ADOPT_CONFIG" ]]; then
            error "Sandbox deploy: config $ADOPT_CONFIG (from $PLIST) is a symlink, which could lead outside the sandbox ($sandbox_root). Refusing to adopt it."
        fi
    fi
    # When the binary will be replaced as root (its dir isn't writable), the
    # path must not run through a link a non-root user could retarget. This
    # guards against a confused or edited plist steering a root write, not a
    # race: a user-owned dir in the path can still be swapped after the check,
    # but only by this same user, who could run the commands anyway. A
    # writable dir (e.g. a symlinked ~/bin) needs no sudo, so it's fine.
    if [[ ! -w "$adopt_bin_dir" ]] && link="$(user_symlink_in "$adopt_bin_dir")"; then
        error "Binary dir $adopt_bin_dir (from $PLIST) goes through symlink $link, which is not owned by root. Refusing to replace a binary through it; nothing was changed."
    fi
    # Never write through a symlink, as root or not.
    if [[ -e "$ADOPT_BIN" || -L "$ADOPT_BIN" ]] && [[ ! -f "$ADOPT_BIN" || -L "$ADOPT_BIN" ]]; then
        error "$ADOPT_BIN (from $PLIST) is not a regular file (or is a symlink). Refusing to replace it; nothing was changed."
    fi
    info "Found an install.sh install ($PLIST): upgrading $ADOPT_BIN in place."
    # The token lives in the plist's EnvironmentVariables and stays there.
    if [[ -n "${AGENTD_DEPLOY_HUB_TOKEN:-}" ]]; then
        warn "AGENTD_DEPLOY_HUB_TOKEN ignored: this install keeps HUB_AGENT_TOKEN in $PLIST (EnvironmentVariables). To rotate it, edit the plist and restart agentd, as install.sh says."
        unset AGENTD_DEPLOY_HUB_TOKEN
    fi
fi

# ===========================================================================
# macOS code signing (#805)
# ===========================================================================

# Local Network privacy tracks a launchd agent by its code signature (Apple
# TN3179), and every process an agent session starts (node, the issues CLI,
# MCP servers) is attributed to agentd. Go's default ad-hoc signature is a bare
# cdhash that changes with every build, so each deploy would be a new program
# and silently lose the Local Network grant (EHOSTUNREACH to LAN hosts).
# Signing with a stable Apple-issued identity and a fixed identifier keeps the
# designated requirement the same across builds.
#
#   AGENTD_CODESIGN_IDENTITY  identity name or SHA-1 for codesign; "-" asks for
#                             ad-hoc. Default: the first valid "Apple
#                             Development:" identity, else "Developer ID
#                             Application:". Apple Development is preferred: a
#                             Developer ID key signs distributable code, and a
#                             keychain "Always Allow" would let any process of
#                             this user sign with it. Name one explicitly to
#                             use Developer ID anyway.
#   AGENTD_CODESIGN_TIMEOUT   seconds to wait for codesign (default 60). The
#                             first use of a key can raise a keychain dialog,
#                             and nobody may be there to answer it.
#   AGENTD_CODESIGN_ALLOW_ADHOC  1 = when signing with an identity fails, fall
#                             back to ad-hoc even if the identity was named
#                             explicitly or the installed binary is
#                             identity-signed. Without it those cases refuse,
#                             before agentd is stopped: a silent downgrade
#                             would cost the Local Network grant.
CODESIGN_ID="com.cadence.agentd"
CODESIGN_OS="${AGENTD_DEPLOY_OS:-$(uname -s)}"
SIGN_IDENTITY=""        # set by pick_codesign_identity
SIGN_IDENTITY_LABEL=""  # the identity as printed: "<name> (<SHA-1>)" when known

# pick_codesign_identity: set SIGN_IDENTITY (empty when none is found) and
# SIGN_IDENTITY_LABEL. Runs in the current shell (no $(...)) to set both.
pick_codesign_identity() {
    SIGN_IDENTITY=""
    SIGN_IDENTITY_LABEL=""
    if [[ -n "${AGENTD_CODESIGN_IDENTITY:-}" ]]; then
        SIGN_IDENTITY="$AGENTD_CODESIGN_IDENTITY"
        # Printed, so control characters are dropped; codesign gets it as is.
        SIGN_IDENTITY_LABEL="$(printf '%s' "$AGENTD_CODESIGN_IDENTITY" | tr -d '[:cntrl:]')"
        return 0
    fi
    local list kind line name
    list="$(security find-identity -v -p codesigning 2>/dev/null || true)"
    for kind in "Apple Development:" "Developer ID Application:"; do
        line="$(awk -v k="\"$kind" 'index($0, k) && $2 ~ /^[0-9A-F]+$/ && length($2) == 40 { print; exit }' <<< "$list")"
        if [[ -n "$line" ]]; then
            SIGN_IDENTITY="$(awk '{ print $2 }' <<< "$line")"
            # The quoted name; control characters dropped (it is printed).
            name="$(sed -n 's/^[^"]*"\(.*\)".*$/\1/p' <<< "$line" | tr -d '[:cntrl:]')"
            SIGN_IDENTITY_LABEL="$SIGN_IDENTITY"
            [[ -z "$name" ]] || SIGN_IDENTITY_LABEL="$name ($SIGN_IDENTITY)"
            return 0
        fi
    done
}

# designated_requirement FILE: the code signature's designated requirement,
# or nothing if FILE is missing or unsigned.
designated_requirement() {
    [[ -e "$1" ]] || return 0
    codesign -d -r - "$1" 2>/dev/null | sed -n 's/^designated => //p' || true
}

# adhoc_refusal INSTALLED: print why an ad-hoc signature must not replace
# INSTALLED (the binary this deploy replaces), or nothing when it may: an
# explicitly named identity, or an installed binary that is identity-signed
# (its requirement is not a bare cdhash). AGENTD_CODESIGN_ALLOW_ADHOC=1 allows it.
adhoc_refusal() {
    [[ "${AGENTD_CODESIGN_ALLOW_ADHOC:-}" != "1" ]] || return 0
    if [[ -n "${AGENTD_CODESIGN_IDENTITY:-}" && "$AGENTD_CODESIGN_IDENTITY" != "-" ]]; then
        printf 'AGENTD_CODESIGN_IDENTITY names an identity explicitly'
        return 0
    fi
    local req
    req="$(designated_requirement "$1")"
    if [[ -n "$req" && "$req" != cdhash* ]]; then
        printf 'the installed %s is signed with an identity (%s)' "$1" "$req"
    fi
}

adhoc_refusal_error() { # what-failed reason
    error "$1, and $2. Refusing to replace it with an ad-hoc signature, which would cost agentd its Local Network permission; nothing was changed (agentd was not stopped). Fix signing (see the hint above), or set AGENTD_CODESIGN_ALLOW_ADHOC=1 to deploy ad-hoc anyway."
}

adhoc_requested_notice() {
    warn "Ad-hoc signing requested (AGENTD_CODESIGN_IDENTITY=-): agentd's code identity changes with every build, so macOS resets its Local Network permission on every deploy (sessions then get 'no route to host' / EHOSTUNREACH to LAN hosts until it is enabled again)."
}

# stop_pid PID: SIGTERM, up to ~2 s to exit, then SIGKILL; reaps PID. Signals
# are sent only while PID is still alive, so an exited child gets neither.
stop_pid() {
    local pid="$1"
    if kill -0 "$pid" 2>/dev/null && kill -TERM "$pid" 2>/dev/null; then
        for _ in 1 2 3 4 5 6 7 8 9 10; do
            kill -0 "$pid" 2>/dev/null || break
            sleep 0.2
        done
        if kill -0 "$pid" 2>/dev/null; then kill -KILL "$pid" 2>/dev/null || true; fi
    fi
    wait "$pid" 2>/dev/null || true
}

# restore_trap SIGNAL SAVED: put back a trap saved with $(trap -p SIGNAL).
restore_trap() {
    if [[ -n "$2" ]]; then eval "$2"; else trap - "$1"; fi
}

# run_with_timeout SECONDS CMD...: macOS has no timeout(1). Returns 124 on
# timeout. CMD runs in the background (polled every 0.2 s) and is stopped
# (TERM, then KILL) on timeout, or when the deploy gets INT or TERM meanwhile.
# Only the INT and TERM traps are replaced, and restored afterwards; EXIT is
# left alone.
run_with_timeout() {
    local secs="$1"; shift
    local prev_int prev_term pid rc=0 ticks=0
    prev_int="$(trap -p INT)"
    prev_term="$(trap -p TERM)"
    "$@" &
    pid=$!
    # shellcheck disable=SC2064  # expand now: pid is local
    trap "stop_pid $pid; exit 130" INT
    # shellcheck disable=SC2064
    trap "stop_pid $pid; exit 143" TERM
    while kill -0 "$pid" 2>/dev/null; do
        if (( ticks >= secs * 5 )); then
            stop_pid "$pid"
            rc=124
            break
        fi
        sleep 0.2
        ticks=$((ticks + 1))
    done
    # Restore before the final wait: once PID is reaped, a late INT/TERM must
    # not call stop_pid on it.
    restore_trap INT "$prev_int"
    restore_trap TERM "$prev_term"
    if [[ $rc -eq 0 ]]; then wait "$pid" || rc=$?; fi
    return "$rc"
}

# codesign_with IDENTITY FILE: sign with the fixed identifier, under the timeout.
codesign_with() {
    local secs="${AGENTD_CODESIGN_TIMEOUT:-60}"
    [[ "$secs" =~ ^[0-9]+$ ]] || error "AGENTD_CODESIGN_TIMEOUT must be a whole number of seconds (got '$secs')."
    secs=$((10#$secs))  # decimal: a leading zero ("08") is not octal
    run_with_timeout "$secs" \
        codesign --force --sign "$1" --identifier "$CODESIGN_ID" --timestamp=none "$2"
}

codesign_failure_hint() { # rc
    if [[ "$1" -eq 124 ]]; then
        warn "codesign did not finish within ${AGENTD_CODESIGN_TIMEOUT:-60}s. A keychain access dialog may be waiting at the Mac. 'Allow' lets this one signing through (you are asked again on each deploy); 'Always Allow' lets any process running as this user, agent sessions included, sign with that key without asking, so give it only to a dedicated, non-distribution identity (see the deploy-agentd skill)."
    else
        warn "codesign failed (exit $1)."
    fi
}

# sign_binary BINARY INSTALLED: sign the freshly built BINARY; INSTALLED is the
# current install, compared to warn when the code identity changes and to
# refuse an ad-hoc downgrade of an identity-signed install.
sign_binary() {
    local binary="$1" installed="$2" identity label rc=0 old new why
    pick_codesign_identity
    identity="$SIGN_IDENTITY"
    label="$SIGN_IDENTITY_LABEL"
    if [[ "$identity" == "-" ]]; then
        adhoc_requested_notice
        label="- (ad-hoc)"
    elif [[ -z "$identity" ]]; then
        why="$(adhoc_refusal "$installed")"
        [[ -z "$why" ]] || adhoc_refusal_error "No Apple code-signing identity found in the keychain" "$why"
        warn "No Apple code-signing identity found (set AGENTD_CODESIGN_IDENTITY). Signing agentd ad-hoc: macOS treats every deploy as a new program, so agentd loses its Local Network permission each time (sessions then get 'no route to host' / EHOSTUNREACH to LAN hosts)."
        identity="-"
        label="- (ad-hoc)"
    fi
    info "Signing agentd ($CODESIGN_ID) with identity $label..."
    codesign_with "$identity" "$binary" || rc=$?
    if [[ $rc -ne 0 ]]; then
        codesign_failure_hint "$rc"
        [[ "$identity" != "-" ]] || error "Ad-hoc signing failed; not installing agentd."
        why="$(adhoc_refusal "$installed")"
        [[ -z "$why" ]] || adhoc_refusal_error "Signing with $label failed" "$why"
        warn "FALLING BACK TO AN AD-HOC SIGNATURE: agentd will lose its Local Network permission on this deploy, and on every deploy until signing with an identity works again."
        rc=0
        codesign_with - "$binary" || rc=$?
        [[ $rc -eq 0 ]] || error "Ad-hoc signing failed (exit $rc); not installing agentd."
    fi
    codesign --verify --strict "$binary" || error "codesign --verify failed for $binary; not installing agentd."
    new="$(designated_requirement "$binary")"
    info "agentd designated requirement: ${new:-unknown}"
    old="$(designated_requirement "$installed")"
    if [[ -n "$old" && "$old" != "$new" ]]; then
        warn "agentd's code identity changed, so macOS treats it as a new program. After the deploy, enable agentd in System Settings > Privacy & Security > Local Network (it may be listed as 'agentd' or 'a.out')."
    fi
}

# preflight_codesign INSTALLED: before --detach, sign a scratch copy so a
# keychain prompt or a missing identity shows up in the caller, not in the
# detached log. Whatever the child would refuse (see adhoc_refusal), the
# caller refuses here, before detaching.
PREFLIGHT_DIR=""
preflight_cleanup() {
    if [[ -n "$PREFLIGHT_DIR" ]]; then rm -rf "$PREFLIGHT_DIR"; PREFLIGHT_DIR=""; fi
}
preflight_codesign() {
    local installed="$1" identity label rc=0 why prev_exit
    pick_codesign_identity
    identity="$SIGN_IDENTITY"
    label="$SIGN_IDENTITY_LABEL"
    if [[ "$identity" == "-" ]]; then
        adhoc_requested_notice
        return 0
    fi
    if [[ -z "$identity" ]]; then
        why="$(adhoc_refusal "$installed")"
        [[ -z "$why" ]] || adhoc_refusal_error "No Apple code-signing identity found in the keychain, so the detached deploy would sign ad-hoc" "$why"
        warn "No Apple code-signing identity found: the deploy will sign agentd ad-hoc and agentd will lose its Local Network permission (set AGENTD_CODESIGN_IDENTITY)."
        return 0
    fi
    # A private dir, removed on every path (also on error or INT/TERM, which
    # exit through the EXIT trap): nothing signed is left behind in TMPDIR.
    prev_exit="$(trap -p EXIT)"
    trap preflight_cleanup EXIT
    PREFLIGHT_DIR="$(mktemp -d "${TMPDIR:-/tmp}/agentd-codesign-preflight.XXXXXX")"
    cp /usr/bin/true "$PREFLIGHT_DIR/agentd"
    info "Checking that codesign can use identity $label..."
    codesign_with "$identity" "$PREFLIGHT_DIR/agentd" || rc=$?
    preflight_cleanup
    restore_trap EXIT "$prev_exit"
    if [[ $rc -ne 0 ]]; then
        codesign_failure_hint "$rc"
        why="$(adhoc_refusal "$installed")"
        [[ -z "$why" ]] || adhoc_refusal_error "Signing a test copy with $label failed, so the detached deploy would refuse too" "$why"
        warn "The detached deploy will fall back to ad-hoc signing unless this is fixed first."
    fi
}

# ===========================================================================
# Detached deploy (--detach)
# ===========================================================================

# Re-runs this script without --detach, once, outside the caller's process
# tree (and outside the agentd launchd job / systemd unit), logging to a file.
DETACH_ARGS=()
DETACH_ENV=()

detach_launchd() {
    local log="$1" plist="$2" domain target
    domain="gui/$(id -u)"
    target="$domain/$DEPLOY_LABEL"
    if launchctl print "$target" >/dev/null 2>&1; then
        if launchctl print "$target" 2>/dev/null | grep -qE '^[[:space:]]*pid = [0-9]+'; then
            error "A detached deploy ($DEPLOY_LABEL) is still running; wait for it to finish (logs in $(dirname "$log"))."
        fi
        # A finished one-shot job stays loaded; remove it before reusing the label.
        launchctl bootout "$target" 2>/dev/null || true
        for _ in 1 2 3 4 5 6 7 8 9 10; do
            launchctl print "$target" >/dev/null 2>&1 || break
            sleep 0.5
        done
    fi

    local a e
    (
        umask 077
        {
            cat <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>$(xml_escape "$DEPLOY_LABEL")</string>
  <key>ProgramArguments</key>
  <array>
PLIST
            for a in "${DETACH_ARGS[@]}"; do
                printf '    <string>%s</string>\n' "$(xml_escape "$a")"
            done
            printf '  </array>\n  <key>EnvironmentVariables</key>\n  <dict>\n'
            for e in "${DETACH_ENV[@]}"; do
                printf '    <key>%s</key>\n    <string>%s</string>\n' "$(xml_escape "${e%%=*}")" "$(xml_escape "${e#*=}")"
            done
            cat <<PLIST
  </dict>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <false/>
  <key>LaunchOnlyOnce</key>
  <true/>
  <key>AbandonProcessGroup</key>
  <true/>
  <key>StandardOutPath</key>
  <string>$(xml_escape "$log")</string>
  <key>StandardErrorPath</key>
  <string>$(xml_escape "$log")</string>
</dict>
</plist>
PLIST
        } > "$plist"
    )
    if ! launchctl bootstrap "$domain" "$plist"; then
        rm -f "$plist"
        error "launchctl bootstrap of $DEPLOY_LABEL failed."
    fi
    rm -f "$plist"
}

detach_systemd() {
    local log="$1" unit="$2" e
    if [[ -n "$(systemctl --user list-units "${DEPLOY_LABEL}-*" --state=active --no-legend 2>/dev/null)" ]]; then
        error "A detached deploy (${DEPLOY_LABEL}-*) is still running; wait for it to finish (logs in $(dirname "$log"))."
    fi
    local -a cmd=(systemd-run --user --quiet --collect "--unit=$unit"
        "--property=StandardOutput=append:$log" "--property=StandardError=append:$log")
    for e in "${DETACH_ENV[@]}"; do
        cmd+=("--setenv=$e")
    done
    "${cmd[@]}" "${DETACH_ARGS[@]}" || \
        error "systemd-run --user failed (no user systemd manager? try 'loginctl enable-linger')."
}

detach_deploy() {
    local ts log_dir log os v
    ts="$(date +%Y%m%d-%H%M%S)"
    os="${AGENTD_DEPLOY_OS:-$(uname -s)}"
    log_dir="${AGENTD_DEPLOY_LOG_DIR:-$HOME/.local/state/agentd-deploy}"
    # shellcheck disable=SC2174  # -m on the deepest (log) dir is what we want
    mkdir -p -m 700 "$log_dir"
    # Tighten our default dir even if it pre-existed (not a user-chosen one).
    [[ -n "${AGENTD_DEPLOY_LOG_DIR:-}" ]] || chmod 700 "$log_dir"
    log="$log_dir/deploy-$ts-$$.log"
    (umask 077 && : > "$log")

    DETACH_ARGS=(/bin/bash "$SCRIPT_DIR/deploy.sh" --name "$NAME" --hub-url "$HUB_URL" --hub-host "$HUB_HOST")
    if [[ -n "$HOST" ]]; then DETACH_ARGS+=(--host "$HOST"); fi
    if [[ "$FORCE" == "true" ]]; then DETACH_ARGS+=(--force); fi

    # The child runs outside any session: AGENTD_SESSION_ID is deliberately not
    # forwarded; the caller's ID travels as AGENTD_DEPLOY_CALLER_SESSION.
    DETACH_ENV=("HOME=$HOME" "PATH=$PATH")
    if [[ -n "$CALLER_SESSION" ]]; then DETACH_ENV+=("AGENTD_DEPLOY_CALLER_SESSION=$CALLER_SESSION"); fi
    # The signing settings travel too, so the child signs with the identity
    # (and under the policy) the caller's preflight checked.
    for v in AGENTD_LABEL AGENTD_BIN_DIR AGENTD_CONFIG_DIR AGENTD_ROOT_DIR AGENTD_PLIST_DIR SSH_AUTH_SOCK \
        GOPATH GOROOT GOFLAGS GOCACHE GOMODCACHE GOTOOLCHAIN \
        AGENTD_CODESIGN_IDENTITY AGENTD_CODESIGN_TIMEOUT AGENTD_CODESIGN_ALLOW_ADHOC; do
        if [[ -n "${!v:-}" ]]; then DETACH_ENV+=("$v=${!v}"); fi
    done
    # Secrets never go in argv or the job environment: hand over a 0600 file
    # that the child reads and deletes.
    local token_file=""
    if [[ -n "${AGENTD_DEPLOY_HUB_TOKEN:-}" ]]; then
        validate_token "$AGENTD_DEPLOY_HUB_TOKEN"
        token_file="$log_dir/hub-token-$ts-$$"
        (umask 077 && printf '%s' "$AGENTD_DEPLOY_HUB_TOKEN" > "$token_file")
        DETACH_ENV+=("AGENTD_DEPLOY_HUB_TOKEN_FILE=$token_file")
        # shellcheck disable=SC2064  # expand now: token_file is local
        trap "rm -f $(printf '%q' "$token_file")" EXIT
    fi

    case "$os" in
        Darwin)
            detach_launchd "$log" "$log_dir/$DEPLOY_LABEL.plist"
            info "Started one-shot launchd job $DEPLOY_LABEL (no KeepAlive; runs once)."
            ;;
        Linux)
            detach_systemd "$log" "$DEPLOY_LABEL-$ts"
            info "Started transient systemd user unit $DEPLOY_LABEL-$ts (runs once)."
            ;;
        *) error "--detach is not supported on $os." ;;
    esac
    trap - EXIT   # the child owns (and deletes) the token file now
    if [[ -n "$CALLER_SESSION" ]]; then
        warn "If this deploy restarts the agentd hosting session $CALLER_SESSION, that session will end; the deploy keeps running."
    fi
    info "Log: $log"
    printf 'DEPLOY_LOG=%s\n' "$log"
}

if [[ "$DETACH" == "true" ]]; then
    # Fail fast in the caller instead of inside the detached log.
    case "$MODE" in
        local)
            if [[ "$ADOPT" == "true" ]]; then
                check_live_local "$ADOPT_CONFIG"
                detach_bin="$ADOPT_BIN"
            else
                check_live_local "$CONFIG_DIR/config.yaml"
                detach_bin="$BIN_DIR/agentd"
            fi
            # The detached child has no terminal to prompt for sudo on. A bin
            # dir that doesn't exist yet is created by the (unprivileged) deploy.
            if [[ -d "$(dirname "$detach_bin")" && ! -w "$(dirname "$detach_bin")" ]] &&
                ! sudo -n true 2>/dev/null; then
                needs_root_error "$detach_bin"
            fi
            ;;
        remote) check_live_remote "$REMOTE_CONFIG" ;;
    esac
    if [[ "$MODE" == "local" && "$CODESIGN_OS" == "Darwin" ]]; then
        preflight_codesign "$detach_bin"
    fi
    detach_deploy
    exit 0
fi

info "Deploying agentd '$NAME' ($MODE)..."

# --- Read HUB_AGENT_TOKEN from hub's env file ---

HUB_AGENT_TOKEN=""
# The handed-over file is one --detach wrote itself: anything that isn't a
# plain file (a symlink, a dir, a fifo) was put there by someone else, and is
# neither read nor deleted. A missing file is reported as such below.
token_file_bad="false"
if [[ -n "${AGENTD_DEPLOY_HUB_TOKEN_FILE:-}" && ( -L "$AGENTD_DEPLOY_HUB_TOKEN_FILE" ||
        ( -e "$AGENTD_DEPLOY_HUB_TOKEN_FILE" && ! -f "$AGENTD_DEPLOY_HUB_TOKEN_FILE" ) ) ]]; then
    token_file_bad="true"
fi
if [[ "$ADOPT" == "true" ]]; then
    # The install keeps its token in the plist; consume (delete) a handed-over
    # file anyway so it never lingers on disk. AGENTD_DEPLOY_HUB_TOKEN was
    # already warned about and unset above.
    if [[ "$token_file_bad" == "true" ]]; then
        warn "Hub token file $AGENTD_DEPLOY_HUB_TOKEN_FILE is not a regular file (or is a symlink); leaving it alone. It is not needed: this install keeps HUB_AGENT_TOKEN in $PLIST."
    elif [[ -n "${AGENTD_DEPLOY_HUB_TOKEN_FILE:-}" ]]; then
        rm -f "$AGENTD_DEPLOY_HUB_TOKEN_FILE"
        warn "Hub token handed over by --detach ignored: this install keeps HUB_AGENT_TOKEN in $PLIST (EnvironmentVariables)."
    fi
elif [[ "$token_file_bad" == "true" ]]; then
    error "Hub token file $AGENTD_DEPLOY_HUB_TOKEN_FILE is not a regular file (or is a symlink); refusing to read or delete it."
elif [[ -n "${AGENTD_DEPLOY_HUB_TOKEN_FILE:-}" ]]; then
    info "Using hub token handed over by --detach."
    HUB_AGENT_TOKEN="$(cat "$AGENTD_DEPLOY_HUB_TOKEN_FILE" 2>/dev/null)" || true
    rm -f "$AGENTD_DEPLOY_HUB_TOKEN_FILE"
    [[ -n "$HUB_AGENT_TOKEN" ]] || error "Hub token file $AGENTD_DEPLOY_HUB_TOKEN_FILE was missing or empty."
elif [[ -n "${AGENTD_DEPLOY_HUB_TOKEN:-}" ]]; then
    info "Using AGENTD_DEPLOY_HUB_TOKEN from the environment."
    HUB_AGENT_TOKEN="$AGENTD_DEPLOY_HUB_TOKEN"
else
    info "Reading HUB_AGENT_TOKEN from $HUB_HOST..."
    # The hub's env file is mode 0600 and may be owned by root (#809): read it with sudo.
    HUB_AGENT_TOKEN="$(ssh -- "$HUB_HOST" "set -o pipefail; sudo -n grep '^HUB_AGENT_TOKEN=' /etc/agent-hub/env | cut -d= -f2-")" || \
        error "Could not read HUB_AGENT_TOKEN from $HUB_HOST:/etc/agent-hub/env: ssh failed, the file is missing (deploy agent-hub first), or passwordless sudo is unavailable there (set AGENTD_DEPLOY_HUB_TOKEN instead)."
    if [[ -z "$HUB_AGENT_TOKEN" ]]; then
        error "Could not read HUB_AGENT_TOKEN from $HUB_HOST:/etc/agent-hub/env. Deploy agent-hub first."
    fi
fi
if [[ "$ADOPT" != "true" ]]; then validate_token "$HUB_AGENT_TOKEN"; fi

# --- Build from the current checkout ---
# Always rebuild so a stale binary left in the service dir is never shipped
# (#721). Go's build cache keeps this cheap when nothing changed.

build_binary() {
    local target="$1"
    command -v go >/dev/null 2>&1 || error "go is required to build agentd from this checkout."
    info "Building agentd ($target) from $(git -C "$SERVICE_DIR" describe --tags --always --dirty 2>/dev/null || echo dev)..."
    make -C "$SERVICE_DIR" --no-print-directory "$target" || error "Build failed ('make $target' in $SERVICE_DIR)."
}

if [[ "$MODE" == "remote" ]]; then
    build_binary build-linux
else
    build_binary build
    # Sign before deploy_local stops the running agentd, so a stuck keychain
    # prompt or a signing error never leaves agentd stopped.
    # Compare against the binary this deploy replaces: an adopted install.sh
    # install lives at its plist's path, not under $BIN_DIR.
    if [[ "$CODESIGN_OS" == "Darwin" ]]; then
        if [[ "$ADOPT" == "true" ]]; then
            sign_binary "$SERVICE_DIR/agentd" "$ADOPT_BIN"
        else
            sign_binary "$SERVICE_DIR/agentd" "$BIN_DIR/agentd"
        fi
    fi
fi

# ===========================================================================
# Remote deploy (Linux/systemd via SSH)
# ===========================================================================

deploy_remote() {
    local binary="$SERVICE_DIR/agentd-linux"

    local remote_binary="/usr/local/bin/agentd"
    local remote_config_dir="/etc/agentd"
    local remote_config="$REMOTE_CONFIG"
    local remote_env="$remote_config_dir/env"

    # Refuse to kill live sessions unless --force
    check_live_remote "$remote_config"

    # EnvironmentFile lives in a managed drop-in that every run overwrites, like
    # 10-killmode.conf (#799). Earlier deploys appended it to the unit instead:
    # their unprivileged grep could not read the root-only unit, so each run
    # appended another copy. Strip those lines (and the template's own one) so
    # the drop-in is the only place the env file is set. The check runs under
    # sudo, and a failure to read (no sudo: exit 3; grep exit 2; ssh 255) stops
    # the deploy here, before anything is changed or stopped, instead of
    # passing for "not present" (grep exit 1, which sudo's own failure would
    # mimic without the `sudo -n true` probe).
    # $remote_env goes into the ERE and a '...' / \#...# remote command as is:
    # it must stay a plain constant path (no ' # . or regex metacharacters).
    local unit="/etc/systemd/system/agentd.service" env_line_ere grep_rc=0
    env_line_ere="^EnvironmentFile=-?($remote_env|__ENV_PATH__)\$"
    ssh -- "$HOST" "sudo -n true || exit 3; sudo -n grep -Eq '$env_line_ere' \"$unit\"" || grep_rc=$?
    if [[ "$grep_rc" -ne 0 && "$grep_rc" -ne 1 ]]; then
        error "Could not read $HOST:$unit (exit $grep_rc). Check that agentd is installed there and that passwordless sudo works over ssh; nothing was changed."
    fi
    # Drop-in first, then strip: a failure in between leaves the setting twice
    # (harmless), never zero. Unlike the template's '-' form the drop-in makes
    # the file required: it is written below, before the restart, and agentd
    # without HUB_AGENT_TOKEN should fail to start rather than run unregistered.
    info "Ensuring EnvironmentFile drop-in on $HOST..."
    printf '%s\n' "# Managed by deploy.sh (#799): agentd's env file (HUB_AGENT_TOKEN)." \
        "[Service]" "EnvironmentFile=$remote_env" \
        | ssh -- "$HOST" "sudo mkdir -p \"$DROPIN_DIR\" && sudo tee \"$DROPIN_DIR/20-env.conf\" > /dev/null"
    if [[ "$grep_rc" -eq 0 ]]; then
        info "Removing EnvironmentFile lines from $HOST:$unit (moved to a drop-in)..."
        # -i.suffix: the one in-place form GNU and BSD sed share.
        ssh -- "$HOST" "sudo sed -E -i.deploy-bak '\\#$env_line_ere#d' \"$unit\" && sudo rm -f \"$unit.deploy-bak\""
    fi

    # KillMode=process, so stop/restart signal only agentd and leave session
    # children alone (#701). A drop-in reaches units rendered before the template
    # had it (this path never re-renders the unit). systemd stops a unit with the
    # definition it has loaded, so daemon-reload must come BEFORE the stop below,
    # or this first deploy would still kill every session in the cgroup.
    info "Ensuring KillMode=process drop-in on $HOST..."
    printf '%s\n' "$KILLMODE_DROPIN" | ssh -- "$HOST" "sudo mkdir -p \"$DROPIN_DIR\" && sudo tee \"$DROPIN_DIR/10-killmode.conf\" > /dev/null && sudo systemctl daemon-reload"

    # Stop service
    info "Stopping agentd on $HOST..."
    ssh -- "$HOST" "sudo systemctl stop agentd 2>/dev/null || true"

    # Copy binary
    info "Copying binary to $HOST:$remote_binary..."
    scp -- "$binary" "$HOST:/tmp/agentd"
    ssh -- "$HOST" "sudo mv /tmp/agentd \"$remote_binary\" && sudo chmod 755 \"$remote_binary\""

    # Ensure config dir
    ssh -- "$HOST" "sudo mkdir -p \"$remote_config_dir\""

    # Write env file - preserve existing values, only update HUB_AGENT_TOKEN
    info "Writing env file..."
    if ssh -- "$HOST" "sudo test -f \"$remote_env\""; then
        {
            ssh -- "$HOST" "sudo grep -v '^HUB_AGENT_TOKEN=' \"$remote_env\" || true"
            printf 'HUB_AGENT_TOKEN=%s\n' "$HUB_AGENT_TOKEN"
        } | ssh -- "$HOST" "sudo tee \"${remote_env}.tmp\" > /dev/null && sudo chmod 600 \"${remote_env}.tmp\" && sudo mv \"${remote_env}.tmp\" \"$remote_env\""
    else
        printf 'HUB_AGENT_TOKEN=%s\n' "$HUB_AGENT_TOKEN" | ssh -- "$HOST" "sudo tee \"$remote_env\" > /dev/null && sudo chmod 600 \"$remote_env\""
    fi

    # Warn about a deprecated ttyd: block (not auto-stripped over ssh)
    if ssh -- "$HOST" "sudo grep -q '^ttyd:' \"$remote_config\" 2>/dev/null"; then
        warn "Deprecated 'ttyd:' block (e.g. ttyd.advertise_address) found in $HOST:$remote_config. Remove it so terminal connections use the hub relay; a stale address breaks terminal connects."
    fi

    # Add hub section to config if missing
    if ssh -- "$HOST" "grep -q '^hub:' \"$remote_config\" 2>/dev/null"; then
        info "Hub config already present in $HOST:$remote_config"
    else
        info "Adding hub section to $HOST:$remote_config..."
        # shellcheck disable=SC2087  # EOF unquoted intentionally: $HUB_URL and $NAME expand on client side
        ssh -- "$HOST" "sudo tee -a \"$remote_config\" > /dev/null" <<EOF

hub:
  url: "$HUB_URL"
  name: "$NAME"
  token_env_var: "HUB_AGENT_TOKEN"
  reconnect_interval: "5s"
EOF
    fi

    # Restart
    info "Restarting agentd on $HOST..."
    ssh -- "$HOST" "sudo systemctl daemon-reload && sudo systemctl enable agentd && sudo systemctl restart agentd"

    sleep 2
    if ssh -- "$HOST" "systemctl is-active agentd >/dev/null 2>&1"; then
        info "agentd is running on $HOST."
    else
        warn "agentd may not have started. Check: ssh $HOST journalctl -u agentd -n 20"
    fi
    info "Installed agentd version on $HOST: $(ssh -- "$HOST" "$remote_binary --version" 2>/dev/null || echo unknown)"
}

# ===========================================================================
# Local deploy (macOS/launchd)
# ===========================================================================

SUDO_CMD=()      # (sudo -n) / (sudo) when the binary dir needs root
STAGED_BIN=""    # staged new binary, not yet renamed into place
RESTORE_PLIST="" # set once agentd was booted out, cleared after the bootstrap

# restore_launchd_job — EXIT trap of deploy_local (the --detach caller exits
# before it, so it never replaces that path's token-file trap). On a failure
# after staging it removes the staged binary; on one after the bootout it
# bootstraps the plist again, so a failed deploy doesn't leave agentd down.
restore_launchd_job() {
    local rc=$?
    if [[ -n "$STAGED_BIN" ]] && ! ${SUDO_CMD[@]+"${SUDO_CMD[@]}"} rm -f "$STAGED_BIN" 2>/dev/null; then
        # e.g. the sudo timestamp expired during the deploy
        warn "Could not remove the staged binary $STAGED_BIN; delete it by hand: ${SUDO_CMD[*]+sudo }rm -f $(printf '%q' "$STAGED_BIN")"
    fi
    if [[ -n "$RESTORE_PLIST" && ! -f "$RESTORE_PLIST" ]]; then
        warn "Deploy failed before $RESTORE_PLIST was written (first install?): agentd is not running. Fix the error above and deploy again."
    elif [[ -n "$RESTORE_PLIST" ]]; then
        warn "Deploy failed after agentd was stopped; bootstrapping $RESTORE_PLIST again..."
        local job
        if launchctl bootstrap "gui/$(id -u)" "$RESTORE_PLIST" 2>/dev/null; then
            warn "agentd was restarted from $RESTORE_PLIST (the binary may be the old or the new one). Fix the error above and deploy again."
        # bootstrap also fails when the job is still (or again) loaded.
        elif job="$(launchctl print "gui/$(id -u)/$LABEL" 2>/dev/null)"; then
            if grep -qE '^[[:space:]]*pid = [0-9]+' <<< "$job"; then
                warn "agentd is still loaded and running (gui/$(id -u)/$LABEL; bootstrap of $RESTORE_PLIST was refused). Fix the error above and deploy again."
            else
                warn "agentd is loaded but has no pid (gui/$(id -u)/$LABEL). Fix the error above, then run: launchctl kickstart -k gui/$(id -u)/$LABEL"
            fi
        else
            warn "AGENTD IS NOT RUNNING: could not bootstrap $RESTORE_PLIST. Fix the error above, then run: launchctl bootstrap gui/$(id -u) $RESTORE_PLIST"
        fi
    fi
    exit "$rc"
}

deploy_local() {
    local binary="$SERVICE_DIR/agentd"

    local bin_dir="$BIN_DIR"
    local config_dir="$CONFIG_DIR"
    local config_file="$config_dir/config.yaml"
    local env_file="$config_dir/env"
    local start_script="$config_dir/start.sh"
    local root_dir="$ROOT_DIR"
    local plist_dir="$PLIST_DIR"
    local plist_file="$PLIST"
    local bin_path="$bin_dir/agentd"
    # An adopted install.sh install (see header) keeps its own paths.
    if [[ "$ADOPT" == "true" ]]; then
        bin_path="$ADOPT_BIN"
        bin_dir="$(dirname "$ADOPT_BIN")"
        config_file="$ADOPT_CONFIG"
        info "Keeping $plist_file, $config_file and root_dir ${ADOPT_ROOT:-(no WorkingDirectory)} as they are."
    fi
    # Match only an agentd running on this deploy's config (the port-conflict
    # case): argv0 anchored at the start, config path exact. Session children
    # survive the bootout below (#701), and a bare "agentd --config" would also
    # hit a session's `bash -c` wrapper or a QA/dev agentd a session runs.
    # An adopted install.sh agentd is matched on its own plist's config path.
    # Not matched (the label bootout above still stops the launchd-managed one):
    # an agentd whose binary path contains a space ([^ ]* cannot cross it, and
    # .* would let the pattern reach into wrapper command lines again), and an
    # agentd on any other config file.
    # A sandbox deploy must never kill the real agentd: it also pins the binary.
    local stale_bin='([^ ]*/)?agentd'
    if [[ "$SANDBOX" == "true" ]]; then
        stale_bin="$(ere_escape "$bin_path")"
    fi
    local stale_pattern
    stale_pattern="^$stale_bin --config $(ere_escape "$config_file")( |\$)"

    # Create directories (an adopted install already has its own)
    if [[ "$ADOPT" != "true" ]]; then
        mkdir -p "$bin_dir" "$config_dir" "$root_dir" "$plist_dir"
    fi

    # Refuse to kill live sessions unless --force
    check_live_local "$config_file"

    # Everything that can fail runs before agentd is stopped: settle sudo,
    # stage the new binary, edit the adopted config. After the stop only the
    # atomic rename (and, for deploy.sh's own install, its file writes) is
    # left, and restore_launchd_job puts the job back if any of it fails.

    # Unwritable binary dir (install.sh's root-owned /usr/local/bin, or a
    # ~/bin that lost its write bit): settle how to write it now, so a missing
    # sudo never leaves agentd down. With sudo the new binary ends up
    # root-owned, as install.sh leaves it; for a deploy.sh ~/bin that lost
    # its write bit this changes the binary's owner from the user to root.
    if [[ ! -w "$bin_dir" ]]; then
        info "$bin_dir is not writable; sudo is needed to replace $bin_path."
        if sudo -n true 2>/dev/null; then
            SUDO_CMD=(sudo -n)
        elif [[ -t 0 ]]; then
            sudo -v || error "sudo failed; nothing was changed."
            SUDO_CMD=(sudo)
        else
            needs_root_error "$bin_path"
        fi
        info "Replacing $bin_path as root (${SUDO_CMD[*]})."
    fi

    # Stage the new binary beside the old one.
    # Never overwrite the file in place: PTY holders (`agentd __pty-holder`)
    # keep running from it across the restart, and on macOS rewriting a
    # running binary invalidates its code signature, so the next exec of
    # that inode is SIGKILLed (OS_REASON_CODESIGNING) and agentd crash-loops.
    # A rename gives the new binary its own inode; running holders keep the
    # old one. With sudo this mirrors install.sh (mktemp: an unpredictable
    # name, so a planted symlink can't redirect the root-owned copy).
    # ${SUDO_CMD[@]+...}: an empty array is "unbound" under set -u in bash < 4.4.
    info "Staging binary for $bin_path..."
    STAGED_BIN="$(${SUDO_CMD[@]+"${SUDO_CMD[@]}"} mktemp "$bin_dir/.agentd.new.XXXXXX")" || {
        STAGED_BIN=""
        error "Cannot create a temp file in $bin_dir; nothing was changed."
    }
    trap restore_launchd_job EXIT   # from here on, removes the staged file on failure
    if ! { ${SUDO_CMD[@]+"${SUDO_CMD[@]}"} cp "$binary" "$STAGED_BIN" &&
        ${SUDO_CMD[@]+"${SUDO_CMD[@]}"} chmod 755 "$STAGED_BIN"; }; then
        error "Failed to stage the new binary in $bin_dir; nothing was changed."
    fi
    # The copy (not just the build) must carry a valid signature: a damaged
    # copy would be SIGKILLed at exec, after agentd was stopped. On failure the
    # EXIT trap removes the staged file.
    if [[ "$CODESIGN_OS" == "Darwin" ]] &&
        ! ${SUDO_CMD[@]+"${SUDO_CMD[@]}"} codesign --verify --strict "$STAGED_BIN"; then
        error "codesign --verify failed for the staged copy $STAGED_BIN; nothing was changed (agentd was not stopped)."
    fi

    if [[ "$ADOPT" == "true" ]]; then
        # Config edits stay limited to the ttyd deprecation fix; the hub
        # section is install.sh's (or the operator's) to write. The strip
        # writes .bak/.tmp beside the config: skip it (the config stays as it
        # is, which is fine) rather than fail when that isn't possible.
        if grep -q '^ttyd:' "$config_file" 2>/dev/null &&
            [[ ! -w "$config_file" || ! -w "$(dirname "$config_file")" ]]; then
            warn "Deprecated 'ttyd:' block found in $config_file, but it (or its dir) is not writable; leaving it. Remove the block by hand so terminal connections use the hub relay."
        else
            strip_ttyd_block "$config_file"
        fi
        if ! grep -q '^hub:' "$config_file" 2>/dev/null; then
            warn "$config_file has no 'hub:' section, so this agentd is not connected to a hub. deploy.sh does not add one to an install.sh install; re-run install.sh or add it by hand (see INSTALL.md section 10)."
        fi
    fi

    # Kill stale agentd processes (port conflict prevention)
    info "Checking for stale agentd processes..."
    local job_loaded="false"
    if launchctl print "gui/$(id -u)/$LABEL" >/dev/null 2>&1; then
        job_loaded="true"
    fi
    if [[ "$job_loaded" == "true" ]] || pgrep -f "$stale_pattern" >/dev/null 2>&1; then
        info "Stopping existing agentd processes..."
        launchctl bootout "gui/$(id -u)/$LABEL" 2>/dev/null || true
        # Only a launchd job this deploy booted out is put back on failure.
        # A stray agentd that only matched the stale pattern (no job loaded)
        # is not something to start again, and an unloaded job stays unloaded.
        if [[ "$job_loaded" == "true" ]]; then
            RESTORE_PLIST="$plist_file"
        fi
        sleep 1
        # Kill any remaining agentd processes
        pkill -f "$stale_pattern" 2>/dev/null || true
        sleep 1
    fi

    # Install binary: only the atomic rename is left.
    info "Installing binary to $bin_path..."
    ${SUDO_CMD[@]+"${SUDO_CMD[@]}"} mv -f "$STAGED_BIN" "$bin_path" || error "Failed to install $bin_path."
    STAGED_BIN=""

    if [[ "$ADOPT" != "true" ]]; then
        # Write env file - preserve existing values, only update HUB_AGENT_TOKEN
        info "Writing env file..."
        if [[ -f "$env_file" ]]; then
            install -m 600 /dev/null "${env_file}.tmp"
            {
                grep -v '^HUB_AGENT_TOKEN=' "$env_file" || true
                printf 'HUB_AGENT_TOKEN=%s\n' "$HUB_AGENT_TOKEN"
            } >> "${env_file}.tmp"
            mv "${env_file}.tmp" "$env_file"
        else
            install -m 600 /dev/null "$env_file"
            printf 'HUB_AGENT_TOKEN=%s\n' "$HUB_AGENT_TOKEN" > "$env_file"
        fi

        # Write config if missing
        if [[ -f "$config_file" ]]; then
            strip_ttyd_block "$config_file"
            # Add hub section if missing
            if grep -q '^hub:' "$config_file" 2>/dev/null; then
                info "Hub config already present in $config_file"
            else
                info "Adding hub section to $config_file..."
                cat >> "$config_file" <<EOF

hub:
  url: "$HUB_URL"
  name: "$NAME"
  token_env_var: "HUB_AGENT_TOKEN"
  reconnect_interval: "5s"
EOF
            fi
        else
            info "Installing default config to $config_file..."
            cp "$SERVICE_DIR/config.example.yaml" "$config_file"
            # Override defaults for macOS
            cat >> "$config_file" <<EOF

# Hub registration
hub:
  url: "$HUB_URL"
  name: "$NAME"
  token_env_var: "HUB_AGENT_TOKEN"
  reconnect_interval: "5s"
EOF
            # Update root_dir to macOS path
            sed -i '' "s|root_dir: \"/var/lib/agentd\"|root_dir: \"$root_dir\"|" "$config_file"
        fi

        # Write start script (launchd doesn't support EnvironmentFile)
        info "Writing start script..."
        {
            printf '#!/bin/bash\nset -a\n'
            printf 'source %q\n' "$env_file"
            printf 'set +a\n'
            printf 'exec %q --config %q\n' "$bin_path" "$config_file"
        } > "$start_script"
        chmod 755 "$start_script"

        # Write launchd plist
        info "Installing launchd plist..."
        cat > "$plist_file" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>$LABEL</string>
  <key>ProgramArguments</key>
  <array>
    <string>/bin/bash</string>
    <string>$(xml_escape "$start_script")</string>
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <!-- Interactive scheduling tier (#864): as a daemon (the default) agentd runs
       below ordinary user work and misses hub liveness checks under load.
       Keep in sync with agentd.plist.tmpl. -->
  <key>ProcessType</key>
  <string>Interactive</string>
  <!-- No AbandonProcessGroup: session children have their own session and
       process group, so bootout/kickstart -k do not reach them (#698/#701).
       Keep in sync with agentd.plist.tmpl (#700 may need to add it to both). -->
  <key>WorkingDirectory</key>
  <string>$(xml_escape "$root_dir")</string>
  <key>StandardOutPath</key>
  <string>$(xml_escape "$root_dir/agentd.log")</string>
  <key>StandardErrorPath</key>
  <string>$(xml_escape "$root_dir/agentd.log")</string>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key>
    <string>/usr/local/bin:/usr/bin:/bin:/opt/homebrew/bin:$(xml_escape "$HOME/.local/bin:$HOME/bin")</string>
    <key>HOME</key>
    <string>$(xml_escape "$HOME")</string>
    <key>LANG</key>
    <string>en_US.UTF-8</string>
  </dict>
</dict>
</plist>
PLIST
    fi

    # Load plist (an adopted install's own, unchanged)
    info "Loading launchd service..."
    launchctl bootstrap "gui/$(id -u)" "$plist_file"
    RESTORE_PLIST=""
    trap - EXIT

    sleep 2
    # A loaded label is not enough: a job that dies at exec stays loaded
    # ("spawn scheduled"). Require a pid.
    # Capture first: `grep -q` can SIGPIPE launchctl, which fails under pipefail.
    local job
    job="$(launchctl print "gui/$(id -u)/$LABEL" 2>/dev/null || true)"
    if grep -qE '^[[:space:]]*pid = [0-9]+' <<< "$job"; then
        info "agentd is running locally."
        AGENTD_RESTARTED="true"
    else
        local log_hint="$root_dir/agentd.log"
        if [[ "$ADOPT" == "true" ]]; then
            log_hint="$(plist_get "$plist_file" StandardErrorPath)" || log_hint="the log paths in $plist_file"
        fi
        warn "agentd is not running (launchd job has no pid). Check: launchctl print gui/$(id -u)/$LABEL and $log_hint"
    fi
    info "Installed agentd version: $("$bin_path" --version 2>/dev/null || echo unknown)"
}

# --- Dispatch ---

case "$MODE" in
    remote) deploy_remote ;;
    local)  deploy_local ;;
esac

info "Deploy complete!"
warn_lost_lan
