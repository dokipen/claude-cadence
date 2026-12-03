#!/usr/bin/env bash
# Start or stop a throwaway agentd + agent-hub pair built from a worktree, for
# /lead Phase 6 QA of services/agents/ and services/agent-hub/ changes.
#
# The pair never touches the installed services: both binaries are built from
# the worktree into a private state dir, run as plain background processes
# (no launchd label, no systemd unit), bind to loopback on a free port, use
# freshly generated tokens and their own root_dir/session dir/logs. The
# installed agentd (com.cadence.agentd), bootsy's agentd and the production
# hub are never contacted, restarted or redeployed.
#
# Usage:
#   qa-agent-services.sh up      [--config-write] <worktree-dir>  # fresh state: build, configure, start
#   qa-agent-services.sh restart <worktree-dir>  # stop, rebuild, start; keeps configs, tokens, sessions dir
#   qa-agent-services.sh status  <worktree-dir>  # show pids and agent registration
#   qa-agent-services.sh down    <worktree-dir>  # destroy QA sessions, stop, remove state
#
# up --config-write also enables agentd config writes on the pair: the hub
# gets a config_write principal "qa-writer" with its own generated token and
# an audit log under .qa-agents/audit/, and agentd sets
# hub.allow_config_write: true. restart keeps it enabled.
#
# Tokens reach the processes only through their environment, never through a
# command line, and are never exported into the caller's environment.
#
# State lives in <worktree-dir>/.qa-agents/ (gitignored):
#   hub_url, agent_name   plain values for scripting
#   curl.cfg              curl config carrying the API token (mode 600); use
#                         `curl -K .qa-agents/curl.cfg ...` so the token never
#                         appears on a command line
#   write.cfg             (--config-write only) curl config carrying the
#                         config-write principal's token (mode 600), for
#                         PUT .../config and POST .../config/revert
#   audit/                (--config-write only, mode 700) the hub's config
#                         audit log: config-audit.jsonl and
#                         config-audit.jsonl.denied
#   agentd.yaml, hub.yaml configs; edit them, then `restart`
#   holder_dir            only when <state>/sessions/holders is too long for
#                         unix sockets: the short private /tmp/cqa.* dir used
#                         as pty.holder_dir instead (removed on down)
#   logs/                 hub.out and agentd.out: each process's stderr, in
#                         slog JSON. log.path in each config points at its
#                         .out file because the diagnostics endpoints parse
#                         log.path as JSON (the services log only to stderr)
#
# Env overrides:
#   QA_HUB_PORT   first port to try for the hub (default 14200; scans upward)
set -euo pipefail

usage() {
    echo "Usage: $0 up [--config-write] <worktree-dir>" >&2
    echo "       $0 restart|status|down <worktree-dir>" >&2
    exit 2
}

CONFIG_WRITE=""
if [[ $# -eq 3 && "$1" == "up" && "$2" == "--config-write" ]]; then
    CONFIG_WRITE=1
    set -- "$1" "$3"
fi
[[ $# -eq 2 ]] || usage
CMD="$1"
WORKTREE_DIR="$2"
[[ "$WORKTREE_DIR" != -* ]] || usage

# The path is interpolated into YAML and curl config, and printed inside
# double quotes for copy-paste, so keep it plain. Checked on the argument and
# again once resolved, since "." can resolve to anything.
plain_path() {
    [[ ! "$1" =~ (^|/)\.\.(/|$) && "$1" != *[\"\\\$\`]* && "$1" != *$'\n'* && "$1" != *$'\r'* ]]
}
plain_path "$WORKTREE_DIR" || {
    echo "ERROR: worktree dir must not contain '..' components, quotes, backslashes, \$, backticks or line breaks" >&2
    exit 1
}
[[ -d "$WORKTREE_DIR/services/agents" && -d "$WORKTREE_DIR/services/agent-hub" ]] || {
    echo "ERROR: $WORKTREE_DIR does not contain services/agents and services/agent-hub" >&2
    exit 1
}
WORKTREE_DIR="$(cd "$WORKTREE_DIR" && pwd)"
plain_path "$WORKTREE_DIR" || {
    echo "ERROR: resolved worktree dir must not contain quotes, backslashes, \$, backticks or line breaks" >&2
    exit 1
}
QA="$WORKTREE_DIR/.qa-agents"

for tool in go curl jq od; do
    command -v "$tool" >/dev/null 2>&1 || { echo "ERROR: $tool is required" >&2; exit 1; }
done

port_in_use() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }

pid_started_alive() {
    # pid_started_alive <name>: true while the pid just launched into
    # $QA/<name>.pid is alive. Use only during startup, before the binary
    # has exec'd; afterwards use pid_is_ours.
    local pid
    [[ -f "$QA/$1.pid" ]] || return 1
    pid="$(cat "$QA/$1.pid")"
    [[ "$pid" =~ ^[0-9]+$ ]] && kill -0 "$pid" 2>/dev/null
}

# pid_is_ours <name>: prints the pid from $QA/<name>.pid if that process is
# alive and was started from $QA/bin/<binary> (guards against pid reuse).
pid_is_ours() {
    local name="$1" bin pid cmdline
    case "$name" in
        hub) bin="$QA/bin/agent-hub" ;;
        agentd) bin="$QA/bin/agentd" ;;
        *) return 1 ;;
    esac
    [[ -f "$QA/$name.pid" ]] || return 1
    pid="$(cat "$QA/$name.pid")"
    [[ "$pid" =~ ^[0-9]+$ ]] || return 1
    cmdline="$(ps -p "$pid" -o command= 2>/dev/null || true)"
    [[ "$cmdline" == "$bin "* ]] || return 1
    echo "$pid"
}

new_token() { od -An -tx1 -N24 /dev/urandom | tr -d ' \n'; }

read_state() {
    QA_HUB_URL="$(cat "$QA/hub_url")"
    QA_AGENT_NAME="$(cat "$QA/agent_name")"
}

hub() { # curl args...; authenticated against the QA hub
    curl -fsS -K "$QA/curl.cfg" "$@"
}

build() {
    echo "Building agentd and agent-hub from $WORKTREE_DIR ..."
    # Stamp version and commit time like the Makefiles do, so the pair reports
    # real build versions to the UI's version check (#809).
    local version commit_time hub_pkg="github.com/dokipen/claude-cadence/services/agents/internal/hub"
    version="$(git -C "$WORKTREE_DIR" describe --tags --always --dirty 2>/dev/null || echo dev)"
    commit_time="$(git -C "$WORKTREE_DIR" log -1 --format=%cI 2>/dev/null || true)"
    (cd "$WORKTREE_DIR/services/agents" && go build -ldflags "-X $hub_pkg.Version=$version -X $hub_pkg.CommitTime=$commit_time" -o "$QA/bin/agentd" ./cmd/agentd)
    (cd "$WORKTREE_DIR/services/agent-hub" && go build -ldflags "-X main.Version=$version -X main.CommitTime=$commit_time" -o "$QA/bin/agent-hub" ./cmd/agent-hub)
}

stop_processes() {
    local f pid _
    for f in agentd hub; do
        if pid="$(pid_is_ours "$f")"; then
            kill "$pid" 2>/dev/null || true
            for _ in $(seq 1 25); do kill -0 "$pid" 2>/dev/null || break; sleep 0.2; done
            kill -9 "$pid" 2>/dev/null || true
            echo "stopped $f (pid $pid)"
        fi
    done
}

# Run a QA binary with an allowlisted environment, so the caller's agentd
# session id, production tokens and other credentials are not inherited.
# Extra VAR=value pairs are passed through. The environment is built in a
# subshell with builtins only (export/unset), not with `env -i VAR=value`,
# so tokens never appear in any process's argv (visible to ps).
run_clean() { # logname binary args... -- VAR=value...
    local log="$1"; shift
    local -a args=() extra=()
    while [[ $# -gt 0 && "$1" != "--" ]]; do args+=("$1"); shift; done
    [[ $# -gt 0 ]] && shift
    extra=("$@")
    (
        keep=" PATH HOME USER LOGNAME SHELL LANG TERM TMPDIR "
        export PATH HOME USER="${USER:-}" LOGNAME="${LOGNAME:-}" \
            SHELL="${SHELL:-/bin/bash}" LANG="${LANG:-C}" \
            TERM="${TERM:-xterm-256color}" TMPDIR="${TMPDIR:-/tmp}"
        for v in $(compgen -e); do
            [[ "$keep" == *" $v "* ]] || unset "$v" 2>/dev/null || true
        done
        # Exported shell functions travel in the environment too.
        for v in $(compgen -A function); do export -n -f "${v?}"; done
        for v in ${extra[@]+"${extra[@]}"}; do export "${v?}"; done
        # SHELLOPTS and BASHOPTS are readonly, so unset above fails on them;
        # env -u drops them if the caller exported them (no values in argv).
        exec env -u SHELLOPTS -u BASHOPTS nohup "${args[@]}" >>"$QA/logs/$log.out" 2>&1 </dev/null
    ) &
    echo $!
}

start_processes() {
    local port api_token agent_token _ ok=""
    read_state
    port="${QA_HUB_URL##*:}"
    api_token="$(cat "$QA/api.token")"
    agent_token="$(cat "$QA/agent.token")"

    if port_in_use "$port"; then
        echo "ERROR: port $port is already in use; run '$0 down $WORKTREE_DIR' and 'up' again" >&2
        return 1
    fi

    # The config-write principal's token, when up --config-write made one.
    # Passed on every start, so restart keeps config writes working.
    local -a hub_env=(QA_HUB_API_TOKEN="$api_token" QA_HUB_AGENT_TOKEN="$agent_token")
    if [[ -f "$QA/write.token" ]]; then
        hub_env+=(QA_HUB_WRITE_TOKEN="$(cat "$QA/write.token")")
    fi

    run_clean hub "$QA/bin/agent-hub" --config "$QA/hub.yaml" -- "${hub_env[@]}" > "$QA/hub.pid"

    # The hub is up when it answers an authenticated request with our token,
    # which also proves the listener on this port is our hub. While waiting,
    # stop only if the launched pid has died. Right after launch its command
    # line can still read this script's, "env ..." or "nohup ...", before exec, so
    # pid_is_ours would wrongly fail. Seen on Linux.
    for _ in $(seq 1 50); do
        pid_started_alive hub || break
        if hub "$QA_HUB_URL/api/v1/agents" >/dev/null 2>&1; then ok=1; break; fi
        sleep 0.2
    done
    [[ -n "$ok" ]] && pid_is_ours hub >/dev/null || ok=""
    [[ -n "$ok" ]] || { echo "ERROR: QA hub did not start; see $QA/logs/" >&2; return 1; }

    run_clean agentd "$QA/bin/agentd" --config "$QA/agentd.yaml" -- \
        QA_HUB_AGENT_TOKEN="$agent_token" > "$QA/agentd.pid"

    ok=""
    for _ in $(seq 1 50); do
        pid_started_alive agentd || break
        if hub "$QA_HUB_URL/api/v1/agents/$QA_AGENT_NAME" >/dev/null 2>&1; then ok=1; break; fi
        sleep 0.2
    done
    [[ -n "$ok" ]] && pid_is_ours agentd >/dev/null || ok=""
    [[ -n "$ok" ]] || { echo "ERROR: QA agentd did not register with the QA hub; see $QA/logs/" >&2; return 1; }
}

print_info() {
    cat <<EOF
QA pair is up.
  hub:     $QA_HUB_URL  (pid $(cat "$QA/hub.pid"))
  agentd:  $QA_AGENT_NAME  (pid $(cat "$QA/agentd.pid"))
  state:   $QA
  logs:    $QA/logs/

  QA_HUB_URL=\$(cat "$QA/hub_url"); QA_AGENT_NAME=\$(cat "$QA/agent_name")
  curl -K "$QA/curl.cfg" "\$QA_HUB_URL/api/v1/agents/\$QA_AGENT_NAME/sessions"
  curl -K "$QA/curl.cfg" -X POST -H 'Content-Type: application/json' \\
    -d '{"agent_profile":"shell","session_name":"qa-1"}' "\$QA_HUB_URL/api/v1/agents/\$QA_AGENT_NAME/sessions"
EOF
    if [[ -f "$QA/write.cfg" ]]; then
        cat <<EOF

Config writes enabled (principal qa-writer; audit log in $QA/audit/):
  (umask 077; curl -K "$QA/curl.cfg" "\$QA_HUB_URL/api/v1/agents/\$QA_AGENT_NAME/config" | jq '{config: .config}' > "$QA/cfg.json")
  curl -K "$QA/write.cfg" -X PUT -H 'Content-Type: application/json' \\
    --data @"$QA/cfg.json" "\$QA_HUB_URL/api/v1/agents/\$QA_AGENT_NAME/config"
EOF
    fi
    cat <<EOF

Restart after edits/rebuild: "$0" restart "$WORKTREE_DIR"
Tear down with:              "$0" down "$WORKTREE_DIR"
EOF
}

# Holder sockets are <holder_dir>/<16 hex>.sock and must stay under the
# 104-byte unix socket path limit (pty.HolderDirFits), so the holder dir must
# be shorter than 104 - 22 = 82 bytes. The default (<session.dir>/holders)
# under a .worktrees/<branch> path is too long, and agentd would then run
# without holders, so QA sessions could never survive a restart (#777).
HOLDER_DIR_MAX=81
HOLDER_TMP_RE='^/(private/)?tmp/cqa\.[A-Za-z0-9]+$'

# Print the holder dir to configure: empty for agentd's default when it fits,
# otherwise a fresh private dir under /tmp, recorded in $QA/holder_dir.
make_holder_dir() {
    local default="$QA/sessions/holders" dir
    if (( ${#default} <= HOLDER_DIR_MAX )); then
        return 0
    fi
    local made
    made="$(mktemp -d /tmp/cqa.XXXXXX)"
    chmod 700 "$made"
    # agentd refuses a symlinked holder dir; macOS /tmp is a symlink.
    dir="$(cd -P "$made" && pwd -P)"
    if [[ ! "$dir" =~ $HOLDER_TMP_RE ]]; then
        rmdir "$made" 2>/dev/null || true
        echo "ERROR: unexpected holder dir $dir" >&2
        exit 1
    fi
    printf '%s\n' "$dir" > "$QA/holder_dir"
    printf '%s\n' "$dir"
}

# Remove the short holder dir recorded by make_holder_dir, if any.
remove_holder_dir() {
    [[ -f "$QA/holder_dir" ]] || return 0
    local dir
    dir="$(cat "$QA/holder_dir")"
    if [[ "$dir" =~ $HOLDER_TMP_RE ]]; then
        rm -rf "$dir"
    else
        echo "warning: not removing unexpected holder dir $dir" >&2
    fi
}

# On a failed start, stop whatever did start rather than leaving it running.
on_start_error() {
    echo "Start failed; stopping any QA processes that came up." >&2
    stop_processes >&2 || true
}

cmd_up() {
    if pid_is_ours hub >/dev/null || pid_is_ours agentd >/dev/null; then
        echo "ERROR: a QA pair is already running for this worktree; use 'restart', or 'down' first" >&2
        exit 1
    fi
    [[ -d "$QA" ]] && remove_holder_dir
    rm -rf "$QA"
    mkdir -m 700 "$QA"
    mkdir -p "$QA/bin" "$QA/root" "$QA/sessions" "$QA/logs"
    build

    local port="${QA_HUB_PORT:-14200}"
    [[ "$port" =~ ^[0-9]+$ ]] || { echo "ERROR: QA_HUB_PORT must be numeric" >&2; exit 1; }
    while port_in_use "$port"; do
        port=$((port + 1))
        [[ $port -lt 65000 ]] || { echo "ERROR: no free port found" >&2; exit 1; }
    done
    local name="qa-$port"

    (
        umask 077
        new_token > "$QA/api.token"
        new_token > "$QA/agent.token"
        printf 'header = "Authorization: Bearer %s"\n' "$(cat "$QA/api.token")" > "$QA/curl.cfg"
        if [[ -n "$CONFIG_WRITE" ]]; then
            new_token > "$QA/write.token"
            printf 'header = "Authorization: Bearer %s"\n' "$(cat "$QA/write.token")" > "$QA/write.cfg"
            mkdir -m 700 "$QA/audit"
        fi
    )
    printf 'http://127.0.0.1:%s\n' "$port" > "$QA/hub_url"
    printf '%s\n' "$name" > "$QA/agent_name"

    cat > "$QA/hub.yaml" <<EOF
host: "127.0.0.1"
port: $port
auth:
  mode: "token"
  token_env_var: "QA_HUB_API_TOKEN"
hub_auth:
  token_env_var: "QA_HUB_AGENT_TOKEN"
heartbeat:
  interval: "30s"
  timeout: "10s"
agent_ttl: "5m"
log:
  level: "info"
  format: "json"
  path: "$QA/logs/hub.out"
EOF

    local allow_write_yaml=""
    if [[ -n "$CONFIG_WRITE" ]]; then
        cat >> "$QA/hub.yaml" <<EOF
config_write:
  principals:
    - name: "qa-writer"
      token_env_var: "QA_HUB_WRITE_TOKEN"
audit:
  path: "$QA/audit/config-audit.jsonl"
EOF
        allow_write_yaml="  allow_config_write: true"
    fi

    local holder_dir pty_yaml=""
    holder_dir="$(make_holder_dir)"
    [[ -n "$holder_dir" ]] && pty_yaml=$'pty:\n  holder_dir: "'"$holder_dir"'"'

    cat > "$QA/agentd.yaml" <<EOF
root_dir: "$QA/root"
session:
  dir: "$QA/sessions"
$pty_yaml
log:
  level: "debug"
  format: "json"
  path: "$QA/logs/agentd.out"
hub:
  url: "ws://127.0.0.1:$port/ws/agent"
  name: "$name"
  token_env_var: "QA_HUB_AGENT_TOKEN"
$allow_write_yaml
profiles:
  shell:
    type: "shell"
    command: "bash"
    description: "Throwaway QA shell"
EOF

    trap on_start_error ERR
    start_processes
    trap - ERR
    print_info
}

cmd_restart() {
    [[ -f "$QA/hub.yaml" && -f "$QA/agentd.yaml" ]] || {
        echo "ERROR: no QA state at $QA; run 'up' first" >&2
        exit 1
    }
    stop_processes
    build
    trap on_start_error ERR
    start_processes
    trap - ERR
    print_info
}

cmd_status() {
    local pid
    if pid="$(pid_is_ours hub)"; then echo "hub:    running (pid $pid)"; else echo "hub:    not running"; fi
    if pid="$(pid_is_ours agentd)"; then echo "agentd: running (pid $pid)"; else echo "agentd: not running"; fi
    if [[ -f "$QA/hub_url" && -f "$QA/curl.cfg" ]]; then
        read_state
        if hub "$QA_HUB_URL/api/v1/agents/$QA_AGENT_NAME"; then echo; else echo "agent $QA_AGENT_NAME not registered"; fi
    fi
}

cmd_down() {
    [[ -d "$QA" ]] || { echo "No QA state at $QA; nothing to do."; return 0; }

    # Destroy QA sessions through the QA hub so agentd cleans up its PTYs.
    # Remember their pids so any survivors can be stopped afterwards.
    local -a session_pids=()
    if [[ -f "$QA/hub_url" && -f "$QA/curl.cfg" ]] && pid_is_ours agentd >/dev/null; then
        read_state
        local sessions id spid
        sessions="$(hub "$QA_HUB_URL/api/v1/agents/$QA_AGENT_NAME/sessions" 2>/dev/null || true)"
        while IFS=$'\t' read -r id spid; do
            [[ -n "$id" ]] || continue
            [[ "$spid" =~ ^[0-9]+$ && "$spid" -gt 1 ]] && session_pids+=("$spid")
            hub -X DELETE "$QA_HUB_URL/api/v1/agents/$QA_AGENT_NAME/sessions/$id?force=true" >/dev/null 2>&1 \
                || echo "warning: could not destroy QA session $id" >&2
        done < <(printf '%s' "$sessions" | jq -r '.sessions[]? | [.id, (.agent_pid // 0 | tostring)] | @tsv' 2>/dev/null || true)
    fi

    stop_processes

    local spid
    for spid in ${session_pids[@]+"${session_pids[@]}"}; do
        if kill -0 "$spid" 2>/dev/null; then
            echo "stopping leftover QA session process $spid"
            kill "$spid" 2>/dev/null || true
        fi
    done

    remove_holder_dir
    rm -rf "$QA"
    echo "QA pair torn down; removed $QA"
}

case "$CMD" in
    up) cmd_up ;;
    restart) cmd_restart ;;
    status) cmd_status ;;
    down) cmd_down ;;
    *) usage ;;
esac
