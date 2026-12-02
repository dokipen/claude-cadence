#!/usr/bin/env bash
set -euo pipefail

# Bootstrap a fresh macOS machine with agentd.
#
# Usage (one-liner; keeps stdin attached to the terminal so prompts work):
#   bash -c "$(curl -fsSL https://cadence.whatisbackdoor.com/install-agentd-macos.sh)"
#
# What it does:
#   1. Installs Xcode Command Line Tools and Homebrew if missing
#   2. Installs git, go, gh, node via Homebrew
#   3. Installs the Claude Code CLI (non-fatal on failure)
#   4. Clones/updates claude-cadence into $CADENCE_DIR
#   5. Runs services/agents/install/install.sh (builds agentd, registers launchd)
#
# Environment overrides:
#   CADENCE_DIR     Clone location (default: $HOME/.cadence/claude-cadence)
#   CADENCE_REPO    Git URL (default: https://github.com/dokipen/claude-cadence.git)
#   CADENCE_BRANCH  Branch to check out (default: main)

CADENCE_DIR="${CADENCE_DIR:-$HOME/.cadence/claude-cadence}"
CADENCE_REPO="${CADENCE_REPO:-https://github.com/dokipen/claude-cadence.git}"
CADENCE_BRANCH="${CADENCE_BRANCH:-main}"

info()  { printf "\033[1;34m==>\033[0m %s\n" "$1"; }
warn()  { printf "\033[1;33mWarning:\033[0m %s\n" "$1"; }
error() { printf "\033[1;31mError:\033[0m %s\n" "$1" >&2; exit 1; }

[[ "$(uname -s)" == "Darwin" ]] || error "This bootstrap script only supports macOS."
[[ "$(id -u)" -ne 0 ]] || error "Do not run as root; the script uses sudo where needed."

# install.sh prompts need a terminal. Piping this script into bash (curl | bash)
# takes over stdin, and non-interactive shells (Claude Code's `!` prefix, CI,
# ssh without -t) have none, so require the bash -c form in a real terminal.
if [[ ! -t 0 ]]; then
    printf "\033[1;31mError:\033[0m %s\n" "stdin is not a terminal; the installer asks questions and reads a hidden token." >&2
    printf '%s\n' \
        "Open Terminal.app (or another terminal window) and run:" \
        "  bash -c \"\$(curl -fsSL https://cadence.whatisbackdoor.com/install-agentd-macos.sh)\"" \
        "Don't pipe it into bash (curl | bash), and don't run it from a non-interactive shell" \
        "such as Claude Code's ! prefix, CI, or ssh without -t." >&2
    exit 1
fi

# --- Xcode Command Line Tools ---

if ! xcode-select -p >/dev/null 2>&1; then
    info "Installing Xcode Command Line Tools (a dialog will appear)..."
    xcode-select --install || true
    info "Waiting for the Command Line Tools install to finish (up to 30 minutes)..."
    waited=0
    until xcode-select -p >/dev/null 2>&1; do
        if (( waited >= 1800 )); then
            error "Command Line Tools were not installed. Install them (xcode-select --install) and re-run."
        fi
        sleep 5
        waited=$((waited + 5))
    done
fi

# --- Homebrew ---

load_brew() {
    if [[ -x /opt/homebrew/bin/brew ]]; then
        eval "$(/opt/homebrew/bin/brew shellenv)"
    elif [[ -x /usr/local/bin/brew ]]; then
        eval "$(/usr/local/bin/brew shellenv)"
    fi
}

load_brew
if ! command -v brew >/dev/null 2>&1; then
    info "Installing Homebrew..."
    /bin/bash -c "$(curl -fsSL https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh)"
    load_brew
    command -v brew >/dev/null 2>&1 || error "Homebrew installed but brew not found on PATH."
fi

# --- Dependencies ---

info "Installing dependencies via Homebrew (git, go, gh, node)..."
brew install git go gh node

# Fresh Macs (especially Apple Silicon) often lack /usr/local/bin, where install.sh puts agentd.
sudo mkdir -p /usr/local/bin

if ! command -v claude >/dev/null 2>&1; then
    info "Installing Claude Code CLI..."
    npm install -g @anthropic-ai/claude-code \
        || warn "Could not install Claude Code CLI; install it manually (npm install -g @anthropic-ai/claude-code)."
fi

if ! gh auth status >/dev/null 2>&1; then
    warn "gh is not authenticated. Run 'gh auth login' afterwards if agents need GitHub access."
fi

# --- Clone / update repo ---

if [[ -d "$CADENCE_DIR/.git" ]]; then
    origin="$(git -C "$CADENCE_DIR" remote get-url origin 2>/dev/null || true)"
    [[ "$origin" == "$CADENCE_REPO" ]] \
        || error "$CADENCE_DIR is a git clone of '$origin', not $CADENCE_REPO. Set CADENCE_DIR to another path."
    [[ -z "$(git -C "$CADENCE_DIR" status --porcelain)" ]] \
        || error "$CADENCE_DIR has uncommitted changes. Commit or stash them, or set CADENCE_DIR to another path."
    info "Updating $CADENCE_DIR..."
    git -C "$CADENCE_DIR" fetch origin -- "$CADENCE_BRANCH"
    git -C "$CADENCE_DIR" checkout "$CADENCE_BRANCH" --
    git -C "$CADENCE_DIR" merge --ff-only FETCH_HEAD \
        || error "Cannot fast-forward $CADENCE_DIR to origin/$CADENCE_BRANCH. Resolve manually or remove the directory."
elif [[ -e "$CADENCE_DIR" ]] && [[ -n "$(ls -A "$CADENCE_DIR" 2>/dev/null)" ]]; then
    error "$CADENCE_DIR exists and is not a git clone. Remove it or set CADENCE_DIR to another path."
else
    info "Cloning claude-cadence into $CADENCE_DIR..."
    mkdir -p "$(dirname "$CADENCE_DIR")"
    git clone --branch "$CADENCE_BRANCH" -- "$CADENCE_REPO" "$CADENCE_DIR"
fi

# --- Install agentd ---

info "Running agentd installer (you will be prompted for config and your hub token)..."
exec bash "$CADENCE_DIR/services/agents/install/install.sh"
