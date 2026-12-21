#!/usr/bin/env bash
# Exercise the real Claude Code and Codex CLIs through llm-proxy and OpenCode
# Zen's free tier, or use --mock for a deterministic local Chat backend.
set -euo pipefail

if [[ $# -gt 1 || ( $# -eq 1 && $1 != --mock ) ]]; then
  echo "usage: $0 [--mock]" >&2
  exit 2
fi

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
mkdir -p "${AGENT_E2E_WORK:-/tmp}"
WORK=$(mktemp -d "$(realpath "${AGENT_E2E_WORK:-/tmp}")/llm-proxy-agents.XXXXXX")
MOCK_PID=""
PORT=${AGENT_E2E_PORT:-18091}
BASE="http://127.0.0.1:$PORT"
PROXY_PID=""

cleanup() {
  if [[ $? != 0 && -n "$MOCK_PID" ]]; then
    tail -30 "$WORK/mock.log" "$WORK/proxy.log" >&2 || true
  fi
  [ -n "$PROXY_PID" ] && kill "$PROXY_PID" 2>/dev/null || true
  [ -n "$MOCK_PID" ] && kill "$MOCK_PID" 2>/dev/null || true
  if [ "${KEEP_AGENT_E2E_WORK:-0}" != "1" ]; then
    # Codex leaves detached git helpers writing under its home; retry once
    # and never let a cleanup race fail an otherwise passing run.
    rm -rf "$WORK" 2>/dev/null || { sleep 1; rm -rf "$WORK" || true; }
  else
    echo "E2E artifacts kept in $WORK"
  fi
}
trap cleanup EXIT

for command in go curl jq claude codex timeout; do
  command -v "$command" >/dev/null || {
    echo "required command not found: $command" >&2
    exit 1
  }
done

mkdir -p "$WORK/codex-home" "$WORK/project" "$WORK/home"
PROMPT="Reply with exactly: E2E_OK"
go -C "$ROOT" build -o "$WORK/llm-proxy" .
if [[ ${1:-} == --mock ]]; then
  # Keep user configuration and credentials out of the local exercise.
  export HOME="$WORK/home"
  for name in ${!LLM_PROXY_@}; do unset "$name"; done
  MOCK_PORT=${AGENT_MOCK_PORT:-19912}
  PROMPT="PROXY_TEST: check the local test fixture."
  echo CLAUDE_FIXTURE > "$WORK/project/marker.txt"
  python3 "$ROOT/scripts/e2e/mock_upstream.py" "$MOCK_PORT" --agent-project "$WORK/project" >"$WORK/mock.log" 2>&1 &
  MOCK_PID=$!
  curl --retry 5 --retry-connrefused -fs "http://127.0.0.1:$MOCK_PORT/v1/models" >/dev/null
  kill -0 "$MOCK_PID"
  export MOCK_KEY=unused
  MODEL=venice/stealth-mock
  cat > "$WORK/config.yaml" <<EOF
server:
  listen: 127.0.0.1:$PORT
backends:
  - type: venice
    api_key_env: MOCK_KEY
    base_url: http://127.0.0.1:$MOCK_PORT/v1
default_route:
  backend: venice
EOF
else
  cat > "$WORK/config.yaml" <<EOF
server:
  listen: 127.0.0.1:$PORT
log_level: info
backends:
  - type: opencode
default_route:
  backend: opencode
EOF
fi

"$WORK/llm-proxy" serve --config "$WORK/config.yaml" > "$WORK/proxy.log" 2>&1 &
PROXY_PID=$!
for _ in $(seq 1 100); do
  curl -fsS "$BASE/healthz" >/dev/null 2>&1 && break
  sleep 0.2
done
curl -fsS "$BASE/healthz" >/dev/null

if [[ -z ${MOCK_PID} ]]; then
  # Select only a model explicitly advertised as free. A preferred model may be
  # supplied for reproducibility, but it is rejected unless the live catalog
  # still marks it free.
  curl -fsS "$BASE/v1/models?backend=opencode" > "$WORK/models.json"
  if [ -n "${OPENCODE_FREE_MODEL:-}" ]; then
    CANDIDATES=$(jq -r --arg id "opencode/$OPENCODE_FREE_MODEL" \
      '.data[] | select(.id == $id and (.id | endswith("-free"))) | .id' "$WORK/models.json")
  else
    CANDIDATES=$(jq -r '.data[] | select(.id | endswith("-free")) | .id' "$WORK/models.json")
  fi
  if [ -z "$CANDIDATES" ]; then
    echo "OpenCode catalog contains no matching free model" >&2
    exit 1
  fi

  # Free preview models occasionally remain catalogued during a provider outage.
  # Probe candidates in catalog order and use the first one currently serving.
  MODEL=""
  while IFS= read -r candidate; do
    body=$(jq -nc --arg model "$candidate" \
      '{model:$model,max_tokens:16,messages:[{role:"user",content:"Reply with exactly: E2E_OK"}]}')
    code=$(curl -sS --max-time 120 -o "$WORK/probe.json" -w '%{http_code}' \
      "$BASE/v1/chat/completions" -H "Content-Type: application/json" -d "$body" || true)
    if [ "$code" = "200" ] && grep -q "E2E_OK" "$WORK/probe.json"; then
      MODEL=$candidate
      break
    fi
    echo "Skipping unavailable free model $candidate (HTTP ${code:-000})"
  done <<< "$CANDIDATES"
  if [ -z "$MODEL" ]; then
    echo "No OpenCode free model completed the availability probe" >&2
    exit 1
  fi
fi
kill -0 "$PROXY_PID"

cd "$WORK/project"
export HOME="$WORK/home" CLAUDE_CONFIG_DIR="$WORK/home/.claude"
export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
unset ANTHROPIC_API_KEY CLAUDE_CODE_OAUTH_TOKEN
claude --version
codex --version

ANTHROPIC_BASE_URL="$BASE" \
ANTHROPIC_AUTH_TOKEN=local-proxy-token \
  timeout 120 claude --model "$MODEL" -p "$PROMPT" </dev/null \
  | tee "$WORK/claude.out"
grep -Fxq E2E_OK "$WORK/claude.out"

cat > "$WORK/codex-home/config.toml" <<EOF
model = "$MODEL"
model_provider = "llm_proxy"

[model_providers.llm_proxy]
name = "llm-proxy"
base_url = "$BASE/v1"
env_key = "CODEX_PROVIDER_KEY"
wire_api = "responses"
requires_openai_auth = false
EOF
CODEX_HOME="$WORK/codex-home" CODEX_PROVIDER_KEY=local-proxy-token \
  timeout 120 codex exec --skip-git-repo-check "$PROMPT" </dev/null \
  | tee "$WORK/codex.out"
grep -Fxq E2E_OK "$WORK/codex.out"

if [[ -n "$MOCK_PID" ]]; then
  curl -fsS "$BASE/api/shapes" | jq -e '
    [.shapes[] | select(.status == "200" and .kind == "openai-chat") | .client_kind]
    | (map(select(. == "anthropic")) | length >= 2)
      and (map(select(. == "openai-responses")) | length >= 2)
  ' >/dev/null
fi
echo "Claude Code and Codex E2E passed with $MODEL"
