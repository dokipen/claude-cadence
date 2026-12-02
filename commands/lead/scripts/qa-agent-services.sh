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
#   qa-agent-services.sh up     <worktree-dir>   # build, start, print connection info
#   qa-agent-services.sh status <worktree-dir>   # show pids and hub health
#   qa-agent-services.sh down   <worktree-dir>   # destroy QA sessions, stop, remove state
#
# State lives in <worktree-dir>/.qa-agents/ (gitignored). After `up`, source
# <worktree-dir>/.qa-agents/env for QA_HUB_URL, QA_HUB_API_TOKEN, QA_AGENT_NAME.
#
# Env overrides:
#   QA_HUB_PORT   first port to try for the hub (default 14200; scans upward)
set -euo pipefail

usage() {
    echo "Usage: $0 up|status|down <worktree-dir>" >&2
    exit 2
}

[[ $# -eq 2 ]] || usage
CMD="$1"
WORKTREE_DIR="$2"

case "$WORKTREE_DIR" in
    *..*) echo "ERROR: worktree dir must not contain '..'" >&2; exit 1 ;;
esac
[[ -d "$WORKTREE_DIR/services/agents" && -d "$WORKTREE_DIR/services/agent-hub" ]] || {
    echo "ERROR: $WORKTREE_DIR does not contain services/agents and services/agent-hub" >&2
    exit 1
}
WORKTREE_DIR="$(cd "$WORKTREE_DIR" && pwd)"
QA="$WORKTREE_DIR/.qa-agents"

port_in_use() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }

# pid_is_ours <pidfile>: prints the pid if it is alive and its command line
# points into this QA dir (guards against pid reuse hitting a real process).
pid_is_ours() {
    local pid
    [[ -f "$1" ]] || return 1
    pid="$(cat "$1")"
    [[ "$pid" =~ ^[0-9]+$ ]] || return 1
    ps -p "$pid" -o command= 2>/dev/null | grep -qF "$QA/" || return 1
    echo "$pid"
}

new_token() { od -An -tx1 -N24 /dev/urandom | tr -d ' \n'; }

hub_get() { # path
    curl -fsS -H "Authorization: Bearer $QA_HUB_API_TOKEN" "$QA_HUB_URL$1"
}

cmd_up() {
    if pid_is_ours "$QA/hub.pid" >/dev/null || pid_is_ours "$QA/agentd.pid" >/dev/null; then
        echo "ERROR: a QA pair is already running for this worktree; run '$0 down $WORKTREE_DIR' first" >&2
        exit 1
    fi
    rm -rf "$QA"
    mkdir -p "$QA/bin" "$QA/root" "$QA/sessions" "$QA/logs"
    chmod 700 "$QA"

    echo "Building agentd and agent-hub from $WORKTREE_DIR ..."
    (cd "$WORKTREE_DIR/services/agents" && go build -o "$QA/bin/agentd" ./cmd/agentd)
    (cd "$WORKTREE_DIR/services/agent-hub" && go build -o "$QA/bin/agent-hub" ./cmd/agent-hub)

    local port="${QA_HUB_PORT:-14200}"
    [[ "$port" =~ ^[0-9]+$ ]] || { echo "ERROR: QA_HUB_PORT must be numeric" >&2; exit 1; }
    while port_in_use "$port"; do
        port=$((port + 1))
        [[ $port -lt 65000 ]] || { echo "ERROR: no free port found" >&2; exit 1; }
    done
    local name="qa-$port"
    local api_token agent_token
    api_token="$(new_token)"
    agent_token="$(new_token)"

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
  level: "debug"
  format: "text"
  path: "$QA/logs/hub.log"
EOF

    cat > "$QA/agentd.yaml" <<EOF
root_dir: "$QA/root"
session:
  dir: "$QA/sessions"
log:
  level: "debug"
  format: "text"
  path: "$QA/logs/agentd.log"
hub:
  url: "ws://127.0.0.1:$port/ws/agent"
  name: "$name"
  token_env_var: "QA_HUB_AGENT_TOKEN"
profiles:
  shell:
    type: "shell"
    command: "bash"
    description: "Throwaway QA shell"
EOF

    # Strip inherited agentd/hub identity so the QA processes cannot pick up
    # the caller's session or production tokens.
    local -a clean_env=(env -u AGENTD_SESSION_ID -u HUB_API_TOKEN -u HUB_AGENT_TOKEN
        -u AGENTD_TOKEN -u AGENTD_CONFIG -u AGENT_HUB_CONFIG)

    QA_HUB_API_TOKEN="$api_token" QA_HUB_AGENT_TOKEN="$agent_token" \
        nohup "${clean_env[@]}" "$QA/bin/agent-hub" --config "$QA/hub.yaml" \
        >>"$QA/logs/hub.out" 2>&1 </dev/null &
    echo $! > "$QA/hub.pid"

    local _
    for _ in $(seq 1 50); do
        port_in_use "$port" && break
        sleep 0.2
    done
    port_in_use "$port" || { echo "ERROR: hub did not start; see $QA/logs/" >&2; exit 1; }

    QA_HUB_AGENT_TOKEN="$agent_token" \
        nohup "${clean_env[@]}" "$QA/bin/agentd" --config "$QA/agentd.yaml" \
        >>"$QA/logs/agentd.out" 2>&1 </dev/null &
    echo $! > "$QA/agentd.pid"

    (
        umask 077
        cat > "$QA/env" <<EOF
QA_HUB_URL="http://127.0.0.1:$port"
QA_HUB_API_TOKEN="$api_token"
QA_AGENT_NAME="$name"
EOF
    )

    QA_HUB_URL="http://127.0.0.1:$port"
    QA_HUB_API_TOKEN="$api_token"
    local registered=""
    for _ in $(seq 1 50); do
        if hub_get "/api/v1/agents/$name" >/dev/null 2>&1; then registered=1; break; fi
        sleep 0.2
    done
    [[ -n "$registered" ]] || { echo "ERROR: agentd did not register with the QA hub; see $QA/logs/" >&2; exit 1; }

    cat <<EOF
QA pair is up.
  hub:     $QA_HUB_URL  (pid $(cat "$QA/hub.pid"))
  agentd:  $name  (pid $(cat "$QA/agentd.pid"))
  state:   $QA
  logs:    $QA/logs/

  source "$QA/env"
  curl -H "Authorization: Bearer \$QA_HUB_API_TOKEN" "\$QA_HUB_URL/api/v1/agents/\$QA_AGENT_NAME/sessions"
  curl -X POST -H "Authorization: Bearer \$QA_HUB_API_TOKEN" -H 'Content-Type: application/json' \\
    -d '{"agent_profile":"shell","session_name":"qa-1"}' "\$QA_HUB_URL/api/v1/agents/\$QA_AGENT_NAME/sessions"

Tear down with: $0 down $WORKTREE_DIR
EOF
}

cmd_status() {
    local pid
    if pid="$(pid_is_ours "$QA/hub.pid")"; then echo "hub:    running (pid $pid)"; else echo "hub:    not running"; fi
    if pid="$(pid_is_ours "$QA/agentd.pid")"; then echo "agentd: running (pid $pid)"; else echo "agentd: not running"; fi
    if [[ -f "$QA/env" ]]; then
        # shellcheck source=/dev/null
        . "$QA/env"
        if hub_get "/api/v1/agents/$QA_AGENT_NAME"; then echo; else echo "agent $QA_AGENT_NAME not registered"; fi
    fi
}

cmd_down() {
    [[ -d "$QA" ]] || { echo "No QA state at $QA; nothing to do."; return 0; }

    # Destroy QA sessions through the QA hub so agentd cleans up its PTYs.
    if [[ -f "$QA/env" ]] && pid_is_ours "$QA/agentd.pid" >/dev/null; then
        # shellcheck source=/dev/null
        . "$QA/env"
        local ids id
        ids="$(hub_get "/api/v1/agents/$QA_AGENT_NAME/sessions" 2>/dev/null \
            | jq -r '(.sessions // .)[]?.id // empty' 2>/dev/null || true)"
        for id in $ids; do
            curl -fsS -X DELETE -H "Authorization: Bearer $QA_HUB_API_TOKEN" \
                "$QA_HUB_URL/api/v1/agents/$QA_AGENT_NAME/sessions/$id?force=true" >/dev/null 2>&1 || true
        done
    fi

    local f pid _
    for f in agentd hub; do
        if pid="$(pid_is_ours "$QA/$f.pid")"; then
            kill "$pid" 2>/dev/null || true
            for _ in $(seq 1 25); do kill -0 "$pid" 2>/dev/null || break; sleep 0.2; done
            kill -9 "$pid" 2>/dev/null || true
            echo "stopped $f (pid $pid)"
        fi
    done

    # Leftover processes started under the QA dir, matched by that path only,
    # so nothing outside this worktree's QA dir is touched.
    local left
    left="$(pgrep -f -- "$QA/" || true)"
    if [[ -n "$left" ]]; then
        echo "killing leftover QA processes: $(echo "$left" | tr '\n' ' ')"
        # shellcheck disable=SC2086
        kill $left 2>/dev/null || true
    fi

    rm -rf "$QA"
    echo "QA pair torn down; removed $QA"
}

case "$CMD" in
    up) cmd_up ;;
    status) cmd_status ;;
    down) cmd_down ;;
    *) usage ;;
esac
