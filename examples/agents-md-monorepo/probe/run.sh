#!/usr/bin/env bash
# Prints which AGENTS.md files a coding CLI sends to its model: at launch, and
# after it reads packages/api/src/routes.ts. Run it through the README's
# Docker command: the container has no network and holds no credentials.
#   run.sh <claude|codex|gemini|opencode> <start directory>
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
tool="$1"; start="$2"
export HOME="$(mktemp -d)" CI=1
work="$(mktemp -d)/repo"
cp -r "$here/../repo" "$work"
git init -q "$work"
export FILE="$work/packages/api/src/routes.ts" LOG="$HOME/markers.log"
touch "$LOG"
node "$here/mock.mjs" & mock=$!
trap 'kill $mock 2>/dev/null' EXIT
sleep 1
cd "$work/$start"
api=http://127.0.0.1:9999
prompt="open the routes file"
case "$tool" in
  claude)
    ANTHROPIC_BASE_URL=$api ANTHROPIC_API_KEY=none \
      timeout 60 claude -p "$prompt" --allowedTools Read ;;
  codex)
    mkdir -p "$HOME/.codex"
    printf 'model = "mock"\nmodel_provider = "mock"\n[model_providers.mock]\nname = "mock"\nbase_url = "%s/v1"\nwire_api = "responses"\n' "$api" > "$HOME/.codex/config.toml"
    timeout 60 codex exec --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox "$prompt" < /dev/null ;;
  gemini)
    # Gemini CLI reads GEMINI.md unless it is told the AGENTS.md name.
    mkdir -p "$HOME/.gemini"
    echo '{"security":{"auth":{"selectedType":"gemini-api-key"}},"context":{"fileName":["AGENTS.md","GEMINI.md"]}}' > "$HOME/.gemini/settings.json"
    GEMINI_CLI_TRUST_WORKSPACE=true GOOGLE_GEMINI_BASE_URL=$api GEMINI_API_KEY=none \
      timeout 60 gemini -m gemini-2.5-pro --approval-mode yolo -p "$prompt" ;;
  opencode)
    mkdir -p "$HOME/.config/opencode"
    printf '{"model":"anthropic/claude-sonnet-5-5","provider":{"anthropic":{"options":{"baseURL":"%s/v1","apiKey":"none"}}},"permission":"allow"}' "$api" > "$HOME/.config/opencode/opencode.json"
    timeout 60 opencode run "$prompt" ;;
esac > "$HOME/output.txt" 2>&1 || { echo "$tool failed:"; tail -5 "$HOME/output.txt"; }
echo "$tool started in $start"
cat "$LOG"
