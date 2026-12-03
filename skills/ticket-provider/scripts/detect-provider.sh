#!/usr/bin/env bash
# detect-provider.sh — Extract ticket provider configuration from the repo's
# agent config files
#
# Reads the ## Ticket Provider section from the first of CLAUDE.md, AGENTS.md
# or GEMINI.md that holds a real (non-fenced) one, and outputs the
# configuration as JSON for programmatic consumption. Parsing is shared with
# the other cadence parsers: see docs/repo-config.md.
#
# Configuration precedence (highest to lowest):
#   1. Per-repo overrides in ~/.claude/cadence.json (.repos["owner/repo"])
#   2. ## Ticket Provider section (CLAUDE.md, else AGENTS.md, else GEMINI.md)
#   3. Global defaults in ~/.claude/cadence.json (top-level provider/project_id/api_url)
#   4. Built-in default: provider=github
#
# Global defaults apply when no config file has a ## Ticket Provider section.
# Per-repo overrides always take precedence, even over the config files.
# ISSUES_API_URL env var overrides api_url for QA/local testing.
#
# ~/.claude/cadence.json format:
#   {
#     "provider": "issues-api",       # global default provider
#     "project_id": "my-project",     # global default project
#     "api_url": "https://...",        # global default api_url
#     "repos": {
#       "owner/repo": {               # per-repo override (takes precedence over CLAUDE.md)
#         "provider": "github",
#         "project_id": "other-project"
#       }
#     }
#   }
#
# Usage:
#   PROVIDER_CONFIG=$(bash skills/ticket-provider/scripts/detect-provider.sh)
#   PROVIDER=$(echo "$PROVIDER_CONFIG" | jq -r '.provider')
#   PROJECT=$(echo "$PROVIDER_CONFIG" | jq -r '.project')
#   API_URL=$(echo "$PROVIDER_CONFIG" | jq -r '.api_url')
#
# Output fields:
#   provider — "github" (default) or "issues-api"
#   project  — project_id value, or "" if not set
#   api_url  — api_url value, or "" if not set
#   config_file — file the section came from ("CLAUDE.md", "AGENTS.md",
#                 "GEMINI.md"), or "" if none has one

set -euo pipefail

# Find the ## Ticket Provider section in CLAUDE.md, AGENTS.md or GEMINI.md
# (first file holding a real, non-fenced section wins) via the shared parser;
# see docs/repo-config.md for the rules.
_script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_CONFIG="$_script_dir/../../project-ops/scripts/repo-config.sh"
if [ ! -f "$REPO_CONFIG" ]; then
  echo "ERROR: shared config parser not found at $REPO_CONFIG" >&2
  exit 1
fi

CONFIG_FILE=$(bash "$REPO_CONFIG" file "Ticket Provider")
PROVIDER=""
PROJECT=""
API_URL=""
if [ -n "$CONFIG_FILE" ]; then
  PROVIDER=$(bash "$REPO_CONFIG" get "Ticket Provider" provider)
  PROJECT=$(bash "$REPO_CONFIG" get "Ticket Provider" project_id)
  API_URL=$(bash "$REPO_CONFIG" get "Ticket Provider" api_url)
fi

_cadence_cfg="${HOME}/.claude/cadence.json"

# Global fallback from ~/.claude/cadence.json top-level fields.
# Only applies when no config file has a ## Ticket Provider section at all.
if [ -z "$CONFIG_FILE" ] && [ -f "$_cadence_cfg" ]; then
  _global_provider=$(jq -r '.provider // empty' "$_cadence_cfg" 2>/dev/null || true)
  _global_project=$(jq -r '.project_id // empty' "$_cadence_cfg" 2>/dev/null || true)
  _global_api_url=$(jq -r '.api_url // empty' "$_cadence_cfg" 2>/dev/null || true)
  [ -n "$_global_provider" ] && PROVIDER="$_global_provider"
  [ -n "$_global_project" ] && PROJECT="$_global_project"
  [ -n "$_global_api_url" ] && API_URL="$_global_api_url"
fi

PROVIDER="${PROVIDER:-github}"

# Per-repo overrides from ~/.claude/cadence.json.
# Derive owner/repo slug from git remote origin (handles HTTPS and SSH formats).
if [ -f "$_cadence_cfg" ]; then
  _remote=$(git remote get-url origin 2>/dev/null || true)
  # Normalize: strip scheme/host prefix and .git suffix to get owner/repo
  _slug=$(printf '%s' "$_remote" \
    | sed 's|^https://[^/]*/||; s|^git@[^:]*:||; s|\.git$||')
  if [ -n "$_slug" ]; then
    _override_provider=$(jq -r --arg r "$_slug" '.repos[$r].provider // empty' "$_cadence_cfg" 2>/dev/null || true)
    _override_project=$(jq -r --arg r "$_slug" '.repos[$r].project_id // empty' "$_cadence_cfg" 2>/dev/null || true)
    [ -n "$_override_provider" ] && PROVIDER="$_override_provider"
    [ -n "$_override_project" ] && PROJECT="$_override_project"
  fi
fi

# ISSUES_API_URL env var overrides api_url for QA/local testing
API_URL="${ISSUES_API_URL:-$API_URL}"

jq -n \
  --arg provider "$PROVIDER" \
  --arg project "${PROJECT:-}" \
  --arg api_url "${API_URL:-}" \
  --arg config_file "${CONFIG_FILE:-}" \
  '{"provider": $provider, "project": $project, "api_url": $api_url, "config_file": $config_file}'
