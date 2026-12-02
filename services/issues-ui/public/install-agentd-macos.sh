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

# Prompts in install.sh need a terminal even if this script was piped in.
if [[ ! -t 0 ]]; then
    if [[ -r /dev/tty ]]; then
        exec </dev/tty
    else
        error "No terminal available for interactive prompts. Use: bash -c \"\$(curl -fsSL <url>)\""
    fi
fi

# --- Xcode Command Line Tools ---

if ! xcode-select -p >/dev/null 2>&1; then
    info "Installing Xcode Command Line Tools (a dialog will appear)..."
    xcode-select --install || true
    until xcode-select -p >/dev/null 2>&1; do
        sleep 5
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
    info "Updating $CADENCE_DIR..."
    git -C "$CADENCE_DIR" fetch origin "$CADENCE_BRANCH"
    git -C "$CADENCE_DIR" checkout "$CADENCE_BRANCH"
    git -C "$CADENCE_DIR" pull --ff-only origin "$CADENCE_BRANCH"
else
    info "Cloning claude-cadence into $CADENCE_DIR..."
    mkdir -p "$(dirname "$CADENCE_DIR")"
    git clone --branch "$CADENCE_BRANCH" "$CADENCE_REPO" "$CADENCE_DIR"
fi

# --- Install agentd ---

info "Running agentd installer (you will be prompted for config and your hub token)..."
exec bash "$CADENCE_DIR/services/agents/install/install.sh"
