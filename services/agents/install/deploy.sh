#!/usr/bin/env bash
set -euo pipefail

# Deploy agentd to a named host.
# Handles both local (macOS/launchd) and remote (Linux/systemd via SSH) targets.
#
# Usage: bash install/deploy.sh --name <agent-name> [--host <ssh-host>] [--hub-url <ws-url>]
#   --name       Agent name for hub registration (e.g., bootsy, mac)
#   --host       SSH hostname for remote deploy. Omit for local macOS install.
#   --hub-url    Hub WebSocket URL (default: ws://127.0.0.1:4200/ws/agent for local,
#                wss://cadence.whatisbackdoor.com/ws/agent for remote)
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
#                session ($AGENTD_SESSION_ID set): restarting agentd can kill the
#                caller's own session, and with it a non-detached deploy, which can
#                leave agentd stopped. macOS: one-shot launchd job (no KeepAlive).
#                Linux: systemd-run --user --collect.
#                Never use `launchctl submit` for this: submitted jobs are
#                KeepAlive and re-run the deploy (restarting agentd) until removed.
#
#                The self-kill guard keys off $AGENTD_SESSION_ID only: clearing
#                it (env -i, sudo, ssh localhost) bypasses the refusal, leaving
#                just the live-session check (which --force overrides).
#
# Sandbox overrides (testing only; defaults target the real install). Set all
# five or none: a partial set is refused so a test deploy can never stop or
# overwrite the installed agentd. The stale-process kill always matches only
# an agentd whose command line starts with "<agentd> --config <config file>";
# with them set, <agentd> must also be "<bin dir>/agentd".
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
#                             Default: first valid Developer ID Application,
#                             else Apple Development identity in the keychain.
#   AGENTD_CODESIGN_TIMEOUT   seconds to wait for codesign (default 60)
#   AGENTD_DEPLOY_HUB_TOKEN if set, used instead of reading HUB_AGENT_TOKEN over
#                           ssh (a dedicated name: sessions inherit HUB_AGENT_TOKEN
#                           from agentd's env, which must not leak in). --detach
#                           hands it to the child via a 0600 file, never argv/env.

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

# mark_caller <live-sessions-output> — tag the line of the session that started
# this deploy, so the --force listing shows that the caller dies too.
mark_caller() {
    local live="$1"
    if [[ -z "$CALLER_SESSION" || -z "$live" ]]; then
        printf '%s' "$live"
        return 0
    fi
    printf '%s\n' "$live" | CALLER_ID="($CALLER_SESSION," awk '{
        if (index($0, ENVIRON["CALLER_ID"])) print $0 "  <-- caller: the session running this deploy"; else print
    }'
}

# warn_caller <marked-live-sessions-output> — only reached when the guard let
# the deploy continue, i.e. no live sessions or --force.
warn_caller() {
    if [[ -n "$CALLER_SESSION" && "$1" == *"<-- caller"* ]] &&
        ! printf '%s\n' "$1" | grep -qE ', holder [0-9]+, pid [0-9]+\)  <-- caller: [^()]*$'; then
        warn "This includes the calling session $CALLER_SESSION: it has no PTY holder and will die when agentd stops."
    fi
}

check_live_local() {
    local config_file="$1" live status=0
    info "Checking for live sessions..."
    live="$(live_sessions "$config_file")" || status=$?
    live="$(mark_caller "$live")"
    guard_live_sessions "$FORCE" "localhost" "$live" "$status"
    warn_caller "$live"
}

check_live_remote() {
    local remote_config="$1" live status=0
    info "Checking for live sessions on $HOST..."
    live="$(printf '%s\nlive_sessions %q sudo\n' "$(declare -f live_sessions)" "$remote_config" | ssh -- "$HOST" bash -s)" || status=$?
    live="$(mark_caller "$live")"
    # ssh exit 255 means the connection itself failed: guard treats it as a probe failure.
    if [[ "$DETACH" != "true" && -n "${AGENTD_SESSION_ID:-}" && "$live" == *"<-- caller"* ]]; then
        error "This session ($AGENTD_SESSION_ID) runs on $HOST: restarting its agentd can kill this deploy midway. Re-run with --detach."
    fi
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

# --- Refuse to kill our own caller ---
# Restarting the local agentd ends every session that has no PTY holder (#700),
# and the one running this script may be one of them; a foreground deploy then
# dies with it and can leave agentd stopped. Kept even for holder sessions: the
# deploy must not depend on its caller surviving. (Remote deploys are refused
# only if the caller lives on $HOST; see check_live_remote.)
if [[ "$MODE" == "local" && -n "${AGENTD_SESSION_ID:-}" && "$DETACH" != "true" ]]; then
    error "Running inside agentd session $AGENTD_SESSION_ID. Restarting agentd ends this session if it has no PTY holder (started before the holder upgrade), and this deploy would die with it (possibly leaving agentd stopped). Re-run with --detach (plus --force to accept ending sessions without a holder) and read the printed log path. Never use 'launchctl submit': its jobs are KeepAlive and re-run the deploy until removed."
fi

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
#   AGENTD_CODESIGN_IDENTITY  identity name or SHA-1 for codesign; "-" forces
#                             ad-hoc. Default: the first valid "Developer ID
#                             Application:" identity, else "Apple Development:".
#   AGENTD_CODESIGN_TIMEOUT   seconds to wait for codesign (default 60). The
#                             first use of a key can raise a keychain dialog,
#                             and nobody may be there to answer it.
CODESIGN_ID="com.cadence.agentd"
CODESIGN_OS="${AGENTD_DEPLOY_OS:-$(uname -s)}"

pick_codesign_identity() {
    if [[ -n "${AGENTD_CODESIGN_IDENTITY:-}" ]]; then
        printf '%s' "$AGENTD_CODESIGN_IDENTITY"; return
    fi
    local list kind hash
    list="$(security find-identity -v -p codesigning 2>/dev/null || true)"
    for kind in "Developer ID Application:" "Apple Development:"; do
        hash="$(awk -v k="\"$kind" 'index($0, k) && $2 ~ /^[0-9A-F]+$/ && length($2) == 40 { print $2; exit }' <<< "$list")"
        if [[ -n "$hash" ]]; then printf '%s' "$hash"; return; fi
    done
}

# designated_requirement FILE: the code signature's designated requirement,
# or nothing if FILE is missing or unsigned.
designated_requirement() {
    [[ -e "$1" ]] || return 0
    codesign -d -r - "$1" 2>/dev/null | sed -n 's/^designated => //p' || true
}

# run_with_timeout SECONDS CMD...: macOS has no timeout(1). Returns 124 on timeout.
run_with_timeout() {
    local secs="$1"; shift
    "$@" &
    local pid=$! waited=0
    while kill -0 "$pid" 2>/dev/null; do
        if (( waited >= secs )); then
            kill "$pid" 2>/dev/null || true
            wait "$pid" 2>/dev/null || true
            return 124
        fi
        sleep 1; waited=$((waited + 1))
    done
    wait "$pid"
}

# codesign_with IDENTITY FILE: sign with the fixed identifier, under the timeout.
codesign_with() {
    run_with_timeout "${AGENTD_CODESIGN_TIMEOUT:-60}" \
        codesign --force --sign "$1" --identifier "$CODESIGN_ID" --timestamp=none "$2"
}

codesign_failure_hint() { # rc
    if [[ "$1" -eq 124 ]]; then
        warn "codesign did not finish within ${AGENTD_CODESIGN_TIMEOUT:-60}s. A keychain access dialog may be waiting: choose 'Always Allow' and run the deploy again."
    else
        warn "codesign failed (exit $1)."
    fi
}

# sign_binary BINARY INSTALLED: sign the freshly built BINARY; INSTALLED is the
# current install, compared to warn when the code identity changes.
sign_binary() {
    local binary="$1" installed="$2" identity rc=0 old new
    identity="$(pick_codesign_identity)"
    if [[ -z "$identity" || "$identity" == "-" ]]; then
        warn "No Apple code-signing identity found (set AGENTD_CODESIGN_IDENTITY). Signing agentd ad-hoc: macOS treats every deploy as a new program, so agentd loses its Local Network permission each time (sessions then get 'no route to host' / EHOSTUNREACH to LAN hosts)."
        identity="-"
    fi
    info "Signing agentd ($CODESIGN_ID) with identity $identity..."
    codesign_with "$identity" "$binary" || rc=$?
    if [[ $rc -ne 0 ]]; then
        codesign_failure_hint "$rc"
        [[ "$identity" != "-" ]] || error "Ad-hoc signing failed; not installing agentd."
        warn "Falling back to an ad-hoc signature: agentd will lose its Local Network permission on this deploy."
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

# preflight_codesign: before --detach, sign a scratch copy so a keychain prompt
# or a missing identity shows up in the caller, not in the detached log.
preflight_codesign() {
    local identity scratch rc=0
    identity="$(pick_codesign_identity)"
    if [[ -z "$identity" || "$identity" == "-" ]]; then
        warn "No Apple code-signing identity found: the deploy will sign agentd ad-hoc and agentd will lose its Local Network permission (set AGENTD_CODESIGN_IDENTITY)."
        return 0
    fi
    scratch="$(mktemp "${TMPDIR:-/tmp}/agentd-codesign-preflight.XXXXXX")"
    cp /usr/bin/true "$scratch"
    info "Checking that codesign can use identity $identity..."
    codesign_with "$identity" "$scratch" || rc=$?
    rm -f "$scratch"
    if [[ $rc -ne 0 ]]; then
        codesign_failure_hint "$rc"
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
    for v in AGENTD_LABEL AGENTD_BIN_DIR AGENTD_CONFIG_DIR AGENTD_ROOT_DIR AGENTD_PLIST_DIR SSH_AUTH_SOCK \
        GOPATH GOROOT GOFLAGS GOCACHE GOMODCACHE GOTOOLCHAIN; do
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
        local)  check_live_local "$CONFIG_DIR/config.yaml" ;;
        remote) check_live_remote "$REMOTE_CONFIG" ;;
    esac
    if [[ "$MODE" == "local" && "$CODESIGN_OS" == "Darwin" ]]; then
        preflight_codesign
    fi
    detach_deploy
    exit 0
fi

info "Deploying agentd '$NAME' ($MODE)..."

# --- Read HUB_AGENT_TOKEN from hub's env file ---

HUB_AGENT_TOKEN=""
if [[ -n "${AGENTD_DEPLOY_HUB_TOKEN_FILE:-}" ]]; then
    info "Using hub token handed over by --detach."
    HUB_AGENT_TOKEN="$(cat "$AGENTD_DEPLOY_HUB_TOKEN_FILE" 2>/dev/null)" || true
    rm -f "$AGENTD_DEPLOY_HUB_TOKEN_FILE"
    [[ -n "$HUB_AGENT_TOKEN" ]] || error "Hub token file $AGENTD_DEPLOY_HUB_TOKEN_FILE was missing or empty."
elif [[ -n "${AGENTD_DEPLOY_HUB_TOKEN:-}" ]]; then
    info "Using AGENTD_DEPLOY_HUB_TOKEN from the environment."
    HUB_AGENT_TOKEN="$AGENTD_DEPLOY_HUB_TOKEN"
else
    info "Reading HUB_AGENT_TOKEN from $HUB_HOST..."
    HUB_AGENT_TOKEN="$(ssh -- "$HUB_HOST" "set -o pipefail; grep '^HUB_AGENT_TOKEN=' /etc/agent-hub/env | cut -d= -f2-")" || \
        error "SSH to $HUB_HOST failed or env file not found. Deploy agent-hub first."
    if [[ -z "$HUB_AGENT_TOKEN" ]]; then
        error "Could not read HUB_AGENT_TOKEN from $HUB_HOST:/etc/agent-hub/env. Deploy agent-hub first."
    fi
fi
validate_token "$HUB_AGENT_TOKEN"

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
    if [[ "$CODESIGN_OS" == "Darwin" ]]; then
        sign_binary "$SERVICE_DIR/agentd" "$BIN_DIR/agentd"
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

deploy_local() {
    local binary="$SERVICE_DIR/agentd"

    local bin_dir="$BIN_DIR"
    local config_dir="$CONFIG_DIR"
    local config_file="$config_dir/config.yaml"
    local env_file="$config_dir/env"
    local start_script="$config_dir/start.sh"
    local root_dir="$ROOT_DIR"
    local plist_dir="$PLIST_DIR"
    local plist_file="$plist_dir/$LABEL.plist"
    # Match only an agentd running on this deploy's config (the port-conflict
    # case): argv0 anchored at the start, config path exact. Session children
    # survive the bootout below (#701), and a bare "agentd --config" would also
    # hit a session's `bash -c` wrapper or a QA/dev agentd a session runs.
    # Not matched (the label bootout above still stops the launchd-managed one):
    # an agentd whose binary path contains a space ([^ ]* cannot cross it, and
    # .* would let the pattern reach into wrapper command lines again), and an
    # install.sh agentd whose config dir differs from this deploy's.
    # A sandbox deploy must never kill the real agentd: it also pins the binary.
    local stale_bin='([^ ]*/)?agentd'
    if [[ "$SANDBOX" == "true" ]]; then
        stale_bin="$(ere_escape "$bin_dir/agentd")"
    fi
    local stale_pattern
    stale_pattern="^$stale_bin --config $(ere_escape "$config_file")( |\$)"

    # Create directories
    mkdir -p "$bin_dir" "$config_dir" "$root_dir" "$plist_dir"

    # Refuse to kill live sessions unless --force
    check_live_local "$config_file"

    # Kill stale agentd processes (port conflict prevention)
    info "Checking for stale agentd processes..."
    if pgrep -f "$stale_pattern" >/dev/null 2>&1 || launchctl print "gui/$(id -u)/$LABEL" >/dev/null 2>&1; then
        info "Stopping existing agentd processes..."
        launchctl bootout "gui/$(id -u)/$LABEL" 2>/dev/null || true
        sleep 1
        # Kill any remaining agentd processes
        pkill -f "$stale_pattern" 2>/dev/null || true
        sleep 1
    fi

    # Install binary
    # Never overwrite the file in place: PTY holders (`agentd __pty-holder`)
    # keep running from it across the restart, and on macOS rewriting a
    # running binary invalidates its code signature, so the next exec of
    # that inode is SIGKILLed (OS_REASON_CODESIGNING) and agentd crash-loops.
    # A rename gives the new binary its own inode; running holders keep the
    # old one.
    info "Installing binary to $bin_dir/agentd..."
    local tmp_bin
    tmp_bin="$(mktemp "$bin_dir/.agentd.new.XXXXXX")"
    if ! { cp "$binary" "$tmp_bin" && chmod 755 "$tmp_bin" && mv -f "$tmp_bin" "$bin_dir/agentd"; }; then
        rm -f "$tmp_bin"
        error "Failed to install $bin_dir/agentd."
    fi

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
        printf 'exec %q --config %q\n' "$bin_dir/agentd" "$config_file"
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

    # Load plist
    info "Loading launchd service..."
    launchctl bootstrap "gui/$(id -u)" "$plist_file"

    sleep 2
    # A loaded label is not enough: a job that dies at exec stays loaded
    # ("spawn scheduled"). Require a pid.
    # Capture first: `grep -q` can SIGPIPE launchctl, which fails under pipefail.
    local job
    job="$(launchctl print "gui/$(id -u)/$LABEL" 2>/dev/null || true)"
    if grep -qE '^[[:space:]]*pid = [0-9]+' <<< "$job"; then
        info "agentd is running locally."
    else
        warn "agentd is not running (launchd job has no pid). Check: launchctl print gui/$(id -u)/$LABEL and $root_dir/agentd.log"
    fi
    info "Installed agentd version: $("$bin_dir/agentd" --version 2>/dev/null || echo unknown)"
}

# --- Dispatch ---

case "$MODE" in
    remote) deploy_remote ;;
    local)  deploy_local ;;
esac

info "Deploy complete!"
