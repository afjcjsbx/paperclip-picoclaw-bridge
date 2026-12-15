#!/usr/bin/env bash
# End-to-end test: Paperclip (Docker) -> bridge (Go, Docker) -> PicoClaw (Docker)
# -> mock OpenAI-compatible LLM -> PicoClaw exec/curl -> Paperclip API.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
ROOT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$SCRIPT_DIR"

PROJECT="${E2E_PROJECT:-paperclip-picoclaw-bridge-e2e}"
PAPERCLIP_PORT="${PAPERCLIP_PORT:-13100}"
BRIDGE_PORT="${BRIDGE_PORT:-18080}"
MOCK_LLM_PORT="${MOCK_LLM_PORT:-18081}"
PAPERCLIP_PUBLIC_URL="${PAPERCLIP_PUBLIC_URL:-http://localhost:${PAPERCLIP_PORT}}"
PICOCLAW_CONTEXT="${PICOCLAW_CONTEXT:-$ROOT_DIR/../picoclaw}"
E2E_KEEP="${E2E_KEEP:-0}"

export PAPERCLIP_PORT BRIDGE_PORT MOCK_LLM_PORT PAPERCLIP_PUBLIC_URL PICOCLAW_CONTEXT

if [ ! -f "$PICOCLAW_CONTEXT/docker/Dockerfile" ]; then
  echo "PicoClaw checkout not found at $PICOCLAW_CONTEXT (set PICOCLAW_CONTEXT)" >&2
  exit 1
fi

COMPOSE=(docker compose -p "$PROJECT" -f docker-compose.yml)
PC_URL="$PAPERCLIP_PUBLIC_URL"
BRIDGE_URL="http://localhost:${BRIDGE_PORT}"
MOCK_URL="http://localhost:${MOCK_LLM_PORT}"

TMP_DIR="$(mktemp -d)"
COOKIE_JAR="$TMP_DIR/cookies.txt"
RESP_FILE="$TMP_DIR/resp.json"
LAST_CODE=""

log() { echo "[e2e] $*"; }
fail() { echo "[e2e] ERROR: $*" >&2; exit 1; }

cleanup() {
  local rc=$?
  trap - EXIT
  if [ "$rc" -ne 0 ]; then
    echo "[e2e] --- container logs on failure ---" >&2
    "${COMPOSE[@]}" logs --tail=120 >&2 || true
  fi
  if [ "$E2E_KEEP" = "1" ]; then
    log "E2E_KEEP=1: leaving stack running (project=$PROJECT)"
  else
    "${COMPOSE[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
  fi
  rm -rf "$TMP_DIR"
  exit "$rc"
}
trap cleanup EXIT

wait_http() {
  local url="$1" want="$2" attempts="${3:-60}" label="${4:-$url}"
  local code i
  for ((i = 1; i <= attempts; i++)); do
    code="$(curl -s -o /dev/null -w '%{http_code}' "$url" 2>/dev/null || true)"
    if [ "$code" = "$want" ]; then
      return 0
    fi
    sleep 1
  done
  fail "$label did not return HTTP $want at $url"
}

pc_api() {
  local method="$1" path="$2" data="${3-}"
  if [ -n "$data" ]; then
    LAST_CODE="$(curl -sS -o "$RESP_FILE" -w '%{http_code}' \
      -b "$COOKIE_JAR" -c "$COOKIE_JAR" \
      -H 'Content-Type: application/json' -H "Origin: $PC_URL" \
      -X "$method" "$PC_URL$path" --data "$data")"
  else
    LAST_CODE="$(curl -sS -o "$RESP_FILE" -w '%{http_code}' \
      -b "$COOKIE_JAR" -c "$COOKIE_JAR" -H "Origin: $PC_URL" \
      -X "$method" "$PC_URL$path")"
  fi
}

expect_2xx() {
  case "$LAST_CODE" in
    2*) ;;
    *) cat "$RESP_FILE" >&2 || true; fail "${1:-request} failed with HTTP $LAST_CODE" ;;
  esac
}

json_field() {
  python3 -c 'import json,sys; d=json.load(sys.stdin); print(d.get(sys.argv[1], ""))' "$1" < "$RESP_FILE"
}

# A local PicoClaw checkout can be many gigabytes (build outputs, caches, web
# assets) and Docker would otherwise send all of it as build context. Export
# the tracked source into a clean temporary directory when this is a git repo.
if git -C "$PICOCLAW_CONTEXT" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  log "snapshotting PicoClaw tracked source into a clean build context"
  mkdir -p "$TMP_DIR/picoclaw-src"
  git -C "$PICOCLAW_CONTEXT" archive --format=tar HEAD | tar -x -C "$TMP_DIR/picoclaw-src"
  export PICOCLAW_CONTEXT="$TMP_DIR/picoclaw-src"
fi

log "cleaning previous e2e stack"
"${COMPOSE[@]}" down -v --remove-orphans >/dev/null 2>&1 || true

log "building and starting Paperclip, PicoClaw, bridge and mock LLM containers"
"${COMPOSE[@]}" up -d --build

log "waiting for Paperclip health at $PC_URL"
wait_http "$PC_URL/api/health" 200 180 "Paperclip"
log "waiting for bridge readiness at $BRIDGE_URL/readyz"
wait_http "$BRIDGE_URL/readyz" 200 90 "bridge"
log "waiting for mock LLM health at $MOCK_URL/health"
wait_http "$MOCK_URL/health" 200 30 "mock-llm"

log "creating Paperclip admin user and bootstrap CEO invite"
signup_code="$(curl -sS -o "$RESP_FILE" -w '%{http_code}' -c "$COOKIE_JAR" -b "$COOKIE_JAR" \
  -H 'Content-Type: application/json' -H "Origin: $PC_URL" \
  -X POST "$PC_URL/api/auth/sign-up/email" \
  --data '{"name":"Bridge E2E Admin","email":"admin@bridge-e2e.local","password":"paperclip-e2e-password"}')"
case "$signup_code" in
  2*) ;;
  *) cat "$RESP_FILE" >&2; fail "sign-up failed with HTTP $signup_code" ;;
esac

# The bootstrap CLI needs an instance config file even though the server can boot
# from environment variables alone. Write it into the container data volume.
"${COMPOSE[@]}" exec -T -u node paperclip sh -c 'cat > /paperclip/instances/default/config.json' <<'JSON'
{
  "$meta": {"version": 1, "updatedAt": "2026-12-15T00:00:00.000Z", "source": "onboard"},
  "database": {
    "mode": "embedded-postgres",
    "embeddedPostgresDataDir": "/paperclip/instances/default/db",
    "backup": {"enabled": false}
  },
  "logging": {"mode": "file", "logDir": "/paperclip/instances/default/logs"},
  "server": {
    "deploymentMode": "authenticated",
    "exposure": "private",
    "host": "0.0.0.0",
    "port": 3100,
    "allowedHostnames": ["paperclip", "localhost", "127.0.0.1"],
    "serveUi": false
  },
  "auth": {"baseUrlMode": "auto"},
  "telemetry": {"enabled": false},
  "storage": {
    "provider": "local_disk",
    "localDisk": {"baseDir": "/paperclip/instances/default/data/storage"}
  },
  "secrets": {
    "provider": "local_encrypted",
    "strictMode": false,
    "localEncrypted": {"keyFilePath": "/paperclip/instances/default/secrets/master.key"}
  }
}
JSON

bootstrap_out="$("${COMPOSE[@]}" exec -T paperclip node server/node_modules/tsx/dist/cli.mjs cli/src/index.ts auth bootstrap-ceo --data-dir /paperclip --base-url "$PC_URL" 2>&1 || true)"
invite_token="$(printf '%s\n' "$bootstrap_out" | grep -o 'pcp_bootstrap_[A-Za-z0-9]*' | tail -n 1 || true)"
if [ -z "$invite_token" ]; then
  printf '%s\n' "$bootstrap_out" >&2
  fail "could not obtain bootstrap invite token"
fi

pc_api POST "/api/invites/${invite_token}/accept" '{"requestType":"human"}'
expect_2xx "accept bootstrap invite"

pc_api POST "/api/companies" '{"name":"Bridge E2E","description":"paperclip-picoclaw-bridge integration test"}'
expect_2xx "create company"
company_id="$(json_field id)"
[ -n "$company_id" ] || fail "empty company id"

log "company created: $company_id"

pc_api POST "/api/companies/${company_id}/agents" '{
  "name":"Pico Employee",
  "role":"engineer",
  "title":"Bridge Engineer",
  "adapterType":"http",
  "adapterConfig":{
    "url":"http://bridge:8080/wake",
    "timeoutMs":120000,
    "headers":{"Authorization":"Bearer e2e-bridge-token"}
  }
}'
expect_2xx "create agent"
agent_id="$(json_field id)"
[ -n "$agent_id" ] || fail "empty agent id"

pc_api POST "/api/agents/${agent_id}/keys" '{"name":"picoclaw-e2e"}'
expect_2xx "create agent API key"
agent_api_key="$(json_field token)"
[ -n "$agent_api_key" ] || fail "empty agent API key"

# Re-save the adapter config with the per-agent Paperclip API key in headers.
# The bridge forwards it to PicoClaw; the X-Paperclip-Api-Key header is how a
# single bridge can serve multiple Paperclip agents.
adapter_config="$(python3 -c 'import json,sys; print(json.dumps({"url":"http://bridge:8080/wake","timeoutMs":120000,"headers":{"Authorization":"Bearer e2e-bridge-token","X-Paperclip-Api-Key":sys.argv[1]}}))' "$agent_api_key")"
pc_api PATCH "/api/agents/${agent_id}" "{\"adapterConfig\":${adapter_config}}"
expect_2xx "update agent adapter config"

log "waiting for Paperclip agent lifecycle verification to reach ready"
agent_ready=0
for i in $(seq 1 45); do
  pc_api GET "/api/agents/${agent_id}"
  expect_2xx "get agent"
  lifecycle_state="$(json_field lifecycleState)"
  agent_status="$(json_field status)"
  lifecycle_error="$(json_field lifecycleError)"
  if [ "$lifecycle_state" = "ready" ] && { [ "$agent_status" = "idle" ] || [ "$agent_status" = "active" ]; }; then
    agent_ready=1
    break
  fi
  if [ -n "$lifecycle_error" ] && [ $((i % 3)) -eq 0 ]; then
    pc_api POST "/api/agents/${agent_id}/lifecycle/retry" '{}' || true
  fi
  sleep 1
done
if [ "$agent_ready" != "1" ]; then
  log "agent state: lifecycleState=$lifecycle_state status=$agent_status error=$lifecycle_error"
  fail "agent did not become ready (check PAPERCLIP_HTTP_ADAPTER_PRIVATE_ENDPOINT_ALLOWLIST and bridge readiness)"
fi
log "agent ready: $agent_id"

log "creating an issue assigned to the PicoClaw agent (triggers a Paperclip heartbeat)"
issue_body="$(python3 -c 'import json,sys; print(json.dumps({"title":"E2E bridge verification task","description":"Verify Paperclip -> bridge -> PicoClaw -> Paperclip API. Mark this issue done with a comment.","status":"todo","priority":"high","assigneeAgentId":sys.argv[1]}))' "$agent_id")"
pc_api POST "/api/companies/${company_id}/issues" "$issue_body"
expect_2xx "create issue"
issue_id="$(json_field id)"
[ -n "$issue_id" ] || fail "empty issue id"
log "issue created: $issue_id"

log "waiting for PicoClaw to complete the issue through the Paperclip API"
done_flag=0
issue_status=""
for i in $(seq 1 90); do
  pc_api GET "/api/issues/${issue_id}"
  expect_2xx "get issue"
  issue_status="$(json_field status)"
  if [ "$issue_status" = "done" ]; then
    done_flag=1
    break
  fi
  sleep 1
done
if [ "$done_flag" != "1" ]; then
  log "issue status: $issue_status"
  fail "issue was not marked done by PicoClaw within 90s"
fi

pc_api GET "/api/issues/${issue_id}/comments"
expect_2xx "list issue comments"
if ! grep -q "E2E: completed by PicoClaw via paperclip-picoclaw-bridge" "$RESP_FILE"; then
  cat "$RESP_FILE" >&2
  fail "expected completion comment not found on issue"
fi

curl -sS -o "$TMP_DIR/requests.json" "$MOCK_URL/requests"
python3 - "$TMP_DIR/requests.json" "http://paperclip:${PAPERCLIP_PORT}" <<'PY'
import json, sys

data = json.load(open(sys.argv[1]))
expected_api_url = sys.argv[2]
requests = data.get("requests", [])
assert data.get("count", 0) >= 2, f"expected at least 2 LLM requests, got {data.get('count')}"
modes = [r.get("mode") for r in requests]
assert "tool_call" in modes, f"mock LLM never issued the exec tool call: {modes}"
assert "final" in modes, f"mock LLM never received the final turn: {modes}"

prompts = [json.dumps(r.get("body", {})) for r in requests]
tool_prompt = next((p for r, p in zip(requests, prompts) if r.get("mode") == "tool_call"), "")
for needle in [
    f"PAPERCLIP_API_URL={expected_api_url}",
    "E2E bridge verification task",
    "PAPERCLIP_API_KEY=",
    "Mark this issue done with a comment",
]:
    assert needle in tool_prompt, f"prompt to PicoClaw missing {needle!r}"
final_req = next(r for r in requests if r.get("mode") == "final")
assert final_req.get("toolResultSeen"), "final LLM request did not contain the exec tool result"
final_prompt = json.dumps(final_req.get("body", {}))
assert "E2E: completed by PicoClaw via paperclip-picoclaw-bridge" in final_prompt, \
    "exec tool result did not contain the curl output / request body"
print(f"[e2e] mock LLM observed {len(requests)} requests (tool_call + final) and the exec tool result")
PY

pc_api GET "/api/companies/${company_id}/heartbeat-runs?agentId=${agent_id}&summary=true"
expect_2xx "list heartbeat runs"
python3 - "$RESP_FILE" "$issue_id" <<'PY'
import json, sys

data = json.load(open(sys.argv[1]))
issue_id = sys.argv[2]
runs = data if isinstance(data, list) else data.get("runs") or data.get("items") or data.get("heartbeatRuns") or []
matching = [r for r in runs if r.get("issueId") == issue_id or r.get("taskId") == issue_id or not issue_id]
if not matching:
    raise SystemExit(f"no heartbeat runs found for issue {issue_id}: {json.dumps(data)[:500]}")
# Prefer the latest run for the issue; it must have succeeded.
latest = sorted(matching, key=lambda r: r.get("createdAt") or r.get("startedAt") or "")[-1]
status = latest.get("status")
if status != "succeeded":
    raise SystemExit(f"latest heartbeat run status = {status!r}, expected 'succeeded': {json.dumps(latest)[:800]}")
print(f"[e2e] latest heartbeat run {latest.get('id')} status=succeeded")
PY

log "SUCCESS: Paperclip -> bridge -> PicoClaw -> Paperclip API round trip verified"
log "  paperclip:  $PC_URL"
log "  bridge:     $BRIDGE_URL"
log "  companyId:  $company_id"
log "  agentId:    $agent_id"
log "  issueId:    $issue_id"
