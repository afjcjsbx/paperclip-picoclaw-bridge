# paperclip-picoclaw-bridge

A small Go bridge that lets [Paperclip](https://github.com/paperclipai/paperclip) hire and wake [PicoClaw](https://github.com/afjcjsbx/picoclaw) as an agent employee.

Paperclip already talks to external agents through its built-in `http` adapter. PicoClaw already exposes an inbound [A2A 1.0](https://a2a-protocol.org/latest/specification/) JSON-RPC channel with bearer auth and persistent `contextId` conversations. This bridge translates between the two:

```
Paperclip heartbeat
  -> HTTP POST /wake (Paperclip "http" adapter, with x-paperclip-api-key header)
  -> Go bridge: builds the heartbeat prompt, maps issue/run/agent to an A2A contextId
  -> PicoClaw A2A channel (JSON-RPC SendMessage + SubscribeToTask over SSE)
  -> PicoClaw agent (LLM + tools; uses exec/curl to call the Paperclip API,
     or MCP tools like mcp_paperclip_list_assigned_tools -> bridge /mcp/paperclip)
  -> Paperclip API: checkout, comments, status done/blocked, interactions...
  <- bridge returns the PicoClaw reply as the HTTP adapter run result
```

Paperclip needs no code changes (only the optional external adapter and an agent API key). PicoClaw only needs its built-in `a2a` channel and one static MCP server entry pointing at the bridge.

## Features

- Standard-library-only Go binary (no runtime dependencies).
- Paperclip `http` adapter compatible: `POST /wake`, `HEAD /wake` probe support, `X-Paperclip-Run-Id`, configurable headers.
- PicoClaw A2A client: Agent Card discovery, `SendMessage` (idempotent by Paperclip run id), `SubscribeToTask` SSE streaming, fallback to `GetTask` polling, remote `CancelTask` when Paperclip cancels a run.
- Session continuity strategies: `issue` (one PicoClaw conversation per Paperclip issue, default), `fixed`, or `run`.
- Paperclip Agent Chat support: conversation turns get a compact reply-only prompt and the bridge posts PicoClaw's final reply back to the conversation as an agent comment (attributed to the current run id), instead of Paperclip's generic `HTTP POST ...` adapter summary.
- External Paperclip adapter `picoclaw_gateway` (`paperclip-adapter/`): waits for long PicoClaw runs without the built-in `http` adapter's 30s/300s response-header ceiling and without the SSRF private-endpoint allowlist. Recommended for real workloads; the compose files mount it at `/opt/paperclip-adapter`. It forwards both `paperclipRuntimeTools` and the run's assigned MCP servers (`paperclipRuntimeMcpServers`, e.g. Supabase).
- Run-scoped MCP proxy (`POST /mcp/paperclip`): PicoClaw connects once to a stable MCP server and discovers four stable tools (`connections_search`, `connection_request`, `list_assigned_tools`, `call_assigned_tool`). While a Paperclip wake is executing, the bridge resolves those tools against that run's ephemeral Paperclip runtime MCP tokens: `connections_search`/`connection_request` go to Paperclip's `/mcp/runtime-tools`, `list_assigned_tools` lists the assigned integration tools (for example Supabase), and `call_assigned_tool` forwards calls to the assigned `/mcp/gateways/...` MCP server. Assigned integration tools require the external `picoclaw_gateway` adapter, which forwards `ctx.runtimeMcp.getServers()`; with Paperclip's built-in `http` adapter only `connections_search`/`connection_request` are available through the proxy. Tokens stay in bridge memory, are stripped from prompts, and are removed when the run ends or is cancelled. Loopback Paperclip URLs (for example `http://localhost:3100/...` built from `PAPERCLIP_PUBLIC_URL`) are rewritten to the bridge's reachable `PAPERCLIP_API_URL` origin, so the proxy also works when Paperclip and the bridge run in different containers.
- Resolves agent identity through `GET /api/agents/me`, injects Paperclip API URL/key/run/task context into a heartbeat prompt, and forwards per-agent API keys from the adapter headers.
- Liveness/readiness endpoints (`/healthz`, `/readyz`) that check PicoClaw's Agent Card.
- Docker Compose stack and a real end-to-end test with Paperclip and PicoClaw in Docker containers.

## Quick start with Docker Compose

Prerequisites:

- Docker with Compose v2.
- A checkout of your PicoClaw fork next to this repository (default build context: `../picoclaw`), or set `PICOCLAW_CONTEXT` in `.env`.

1. Create the environment file:

   ```sh
   cp .env.example .env
   ```

   Edit `.env`: generate strong values for `BETTER_AUTH_SECRET`, `PAPERCLIP_TOOL_ACTION_SIGNING_SECRET`, `BRIDGE_AUTH_TOKEN`, `BRIDGE_MCP_TOKEN`, and `PICOCLAW_A2A_TOKEN`.

2. Configure PicoClaw:

   Edit `examples/picoclaw/config.json` (or point `PICOCLAW_CONFIG_DIR` to your own directory) and replace `YOUR_OPENAI_API_KEY` / the model entry with your provider settings. Set the same `PICOCLAW_A2A_TOKEN` value in `examples/picoclaw/.security.yml`, and set the `paperclip` MCP server's `Authorization` header to `Bearer <BRIDGE_MCP_TOKEN>` (the example uses the `.env.example` placeholder `change-me-bridge-mcp-token`):
   also note that `tools.exec.allow_remote` must stay `true` so PicoClaw can call the Paperclip API through `curl` from the A2A channel.

3. Start the stack:

   ```sh
   docker compose up -d --build
   ```

   Services:

   | Service | Purpose | Port |
   | --- | --- | --- |
   | `paperclip` | Paperclip server + UI + embedded PostgreSQL (`ghcr.io/paperclipai/paperclip:latest`) | `PAPERCLIP_PORT` (default `3100`) |
   | `bridge` | This Go bridge | `BRIDGE_PORT` (default `8080`) |
   | `picoclaw` | PicoClaw gateway with the A2A channel on port 9900 | internal only |

   The compose file sets `PAPERCLIP_HTTP_ADAPTER_PRIVATE_ENDPOINT_ALLOWLIST=http://172.31.0.11:8080` and gives the bridge the fixed IP `172.31.0.11` on the compose network. Paperclip's HTTP adapter blocks private-network endpoints by default, so the allowlist entry is required; the IP-literal URL also avoids Paperclip's 30-second response-header timeout on its SSRF-guarded hostname path, so long PicoClaw runs are bounded by `adapterConfig.timeoutMs` instead. If you change the bridge IP/port seen by Paperclip, update the allowlist with the exact URL origin.

4. Bootstrap/sign in to Paperclip, create a company, and hire an agent with the `http` adapter pointing at the bridge:

   ```json
   {
     "adapterType": "http",
     "adapterConfig": {
       "url": "http://172.31.0.11:8080/wake",
       "timeoutMs": 900000,
       "headers": {
         "Authorization": "Bearer <BRIDGE_AUTH_TOKEN>",
         "X-Paperclip-Api-Key": "<agent API key>"
       }
     }
   }
   ```

   - Create a Paperclip agent API key (`POST /api/agents/{agentId}/keys` or the UI/CLI) and put it in the `X-Paperclip-Api-Key` header. That key is forwarded to PicoClaw so it can call the Paperclip API. Alternatively, set `PAPERCLIP_API_KEY` on the `bridge` service as a default key.
   - When you save an agent with the `http` adapter, Paperclip runs a lifecycle check that sends `HEAD /wake` to the URL. The bridge answers `200 OK`, so the agent reaches `ready/idle` as long as the allowlist above is set and the bridge is up.
   - `timeoutMs` is the Paperclip-side request timeout; make it at least as large as `BRIDGE_MAX_WAIT` and PicoClaw's `channel_list.a2a.settings.task_timeout_seconds`.

5. Create an issue assigned to the agent. Paperclip wakes the agent, the bridge renders the heartbeat prompt, PicoClaw runs it and calls the Paperclip API (checkout, comments, status updates), and the run finishes when PicoClaw replies.

### Recommended: the `picoclaw_gateway` external adapter

The built-in `http` adapter is fine for fast smoke tests, but Paperclip enforces a response-header timeout on it (30s on the guarded hostname path, about 300s on the IP-literal path from Node fetch defaults). Real PicoClaw tasks with tool calls and slow LLM turns can exceed that, which makes Paperclip cancel the request, time out the run, and schedule recovery wakes while PicoClaw is still working.

`paperclip-adapter/` is a tiny dependency-free Paperclip external adapter (`type: "picoclaw_gateway"`) installed into the Paperclip container from `/opt/paperclip-adapter`. It calls the same bridge `/wake` endpoint over `node:http` and waits for `adapterConfig.timeoutSec` (default 900s), so runs are bounded by the configured timeout instead of Paperclip's fetch timeout.

Install it once in the running Paperclip container (the compose files already mount the directory read-only):

```sh
curl -sS -X POST http://localhost:3100/api/adapters/install \
  -H "Origin: http://localhost:3100" -H "Content-Type: application/json" \
  -b cookies.txt \
  -d '{"packageName":"/opt/paperclip-adapter","isLocalPath":true}'
```

Then configure the agent with `adapterType: "picoclaw_gateway"`:

```json
{
  "adapterType": "picoclaw_gateway",
  "adapterConfig": {
    "url": "http://172.31.0.11:8080/wake",
    "timeoutSec": 900,
    "headers": {
      "Authorization": "Bearer <BRIDGE_AUTH_TOKEN>",
      "X-Paperclip-Api-Key": "<agent API key>"
    }
  }
}
```

Use `http://172.30.0.11:8080/wake` with `docker-compose.remote.yml`. Keep the bridge `BRIDGE_MAX_WAIT` and PicoClaw's A2A `task_timeout_seconds` aligned with `timeoutSec`.

## Controlling a remote PicoClaw (for example on a Raspberry Pi)

`docker-compose.remote.yml` runs only Paperclip and the bridge on this machine and points the bridge at an already-running PicoClaw A2A endpoint elsewhere (e.g. `http://picoclaw-host:9900`). The remote PicoClaw must:

- have `channel_list.a2a.enabled: true`, `settings.host: "0.0.0.0"`, a token in `.security.yml`, and port `9900` reachable from the bridge container;
- allow `exec` from remote channels (`tools.exec.allow_remote: true`) and permit `curl` calls to the Paperclip API (the example `command_rules` entry `^curl\b.*` does this);
- be able to reach the Paperclip URL configured in `PAPERCLIP_API_URL` (this is the URL handed to PicoClaw, not the browser URL); add that hostname/IP to `PAPERCLIP_ALLOWED_HOSTNAMES` on Paperclip;
- be able to reach the bridge's MCP proxy at `http://<mac-ip>:${BRIDGE_PORT:-8080}/mcp/paperclip`; set `BRIDGE_BIND_ADDR=0.0.0.0` (or the Mac LAN/Tailscale IP) in `.env` so Docker publishes the bridge beyond loopback;
- have the static `paperclip` MCP server configured in PicoClaw (see below).

PicoClaw config on the remote host (for example `/root/.picoclaw/config.json`):

```json
{
  "tools": {
    "mcp": {
      "enabled": true,
      "servers": {
        "paperclip": {
          "enabled": true,
          "type": "http",
          "url": "http://192.168.1.50:8080/mcp/paperclip",
          "headers": {
            "Authorization": "Bearer <BRIDGE_MCP_TOKEN>"
          }
        }
      }
    }
  }
}
```

Use `type: "http"` (Streamable HTTP request/response mode), not `sse`. PicoClaw discovers the bridge's four stable proxy tools when its gateway starts and registers them as `mcp_paperclip_connections_search`, `mcp_paperclip_connection_request`, `mcp_paperclip_list_assigned_tools`, and `mcp_paperclip_call_assigned_tool`. Restart the gateway/launcher after adding the server. While no wake is active, the proxy tools return a clear tool error explaining that no Paperclip run is active; while a wake runs, they forward using the run's ephemeral Paperclip tokens and disappear automatically when the run ends or is cancelled.

```sh
cp .env.example .env   # then set the remote values, or edit the existing .env
# include BRIDGE_MCP_TOKEN=<strong-token> and BRIDGE_BIND_ADDR=0.0.0.0
docker compose --env-file .env -f docker-compose.remote.yml up -d --build
```

The remote compose file fixes the bridge at `172.30.0.11` on a private compose network and uses `http://172.30.0.11:8080/wake` as the Paperclip adapter URL (and allowlist entry). That IP-literal URL is intentional: Paperclip's SSRF-guarded hostname path enforces a 30-second response-header timeout, which is too short for real PicoClaw runs; the IP-literal path is bounded by `adapterConfig.timeoutMs` (keep it under 300 seconds because of Node's fetch defaults unless you front the bridge differently). Update the fixed IP, allowlist, and agent `adapterConfig.url` together if you change the network.

## Bridge configuration

All settings are environment variables:

| Variable | Default | Description |
| --- | --- | --- |
| `BRIDGE_ADDR` | `:8080` | Listen address of the bridge HTTP server. |
| `BRIDGE_AUTH_TOKEN` | empty | When set, `POST /wake` requires `Authorization: Bearer <token>` or `X-Bridge-Token: <token>`. Strongly recommended. |
| `BRIDGE_MCP_TOKEN` | empty | Static bearer token PicoClaw sends to `POST /mcp/paperclip`. Falls back to `BRIDGE_AUTH_TOKEN` when empty. Keep it in sync with PicoClaw's `paperclip` MCP server header. |
| `PICOCLAW_A2A_URL` | `http://picoclaw:9900` | Base URL of PicoClaw's A2A listener (with or without `/a2a`). |
| `PICOCLAW_A2A_TOKEN` | empty | Bearer token for PicoClaw's A2A channel (must match `.security.yml`). |
| `PAPERCLIP_API_URL` | `http://paperclip:3100` | Paperclip base URL (no `/api` suffix) passed to PicoClaw. Can be overridden per request with `X-Paperclip-Api-Url`. |
| `PAPERCLIP_API_KEY` | empty | Default Paperclip agent API key passed to PicoClaw. Overridden per request by `X-Paperclip-Api-Key`. |
| `BRIDGE_SESSION_STRATEGY` | `issue` | `issue`: one PicoClaw conversation per issue; `fixed`: one conversation per agent + `BRIDGE_SESSION_KEY`; `run`: one conversation per run. |
| `BRIDGE_SESSION_KEY` | `paperclip` | Conversation suffix used by `fixed` (and by `issue` when a wake has no issue). |
| `BRIDGE_MAX_WAIT` | `15m` | Maximum time the bridge waits for one PicoClaw task. `0` disables the bound. |
| `BRIDGE_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, or `error`. |

### HTTP API

- `POST /wake` (alias `POST /v1/wake`) — called by Paperclip's `http` adapter.

  Request body: the Paperclip HTTP adapter payload, e.g. `agentId`, `runId`, `context`, `connectionInstructions`, `paperclipRuntimeTools`, `paperclipRuntimeMcpServers`. The run id is also read from `X-Paperclip-Run-Id`.

  Optional headers:
  - `Authorization: Bearer <BRIDGE_AUTH_TOKEN>` (or `X-Bridge-Token`)
  - `X-Paperclip-Api-Key: <agent API key>`
  - `X-Paperclip-Api-Url: <Paperclip base URL>`

  Response `200`:

  ```json
  {
    "ok": true,
    "runId": "...",
    "agentId": "...",
    "contextId": "pc-<agent>-issue-<issue>",
    "taskId": "...",
    "state": "TASK_STATE_COMPLETED",
    "output": "final PicoClaw reply",
    "durationMs": 1234
  }
  ```

  Errors: `400` invalid/missing fields or missing API key, `401` bad bridge token, `409` PicoClaw context busy, `502` PicoClaw/task failure, `504` wait timeout.

- `HEAD /wake` — probe answered with `200` for Paperclip's adapter environment check.
- `POST /mcp/paperclip` — stateless MCP Streamable HTTP proxy for PicoClaw, authenticated with `Authorization: Bearer <BRIDGE_MCP_TOKEN>` (or `BRIDGE_AUTH_TOKEN` fallback). It returns a stable tool list (`connections_search`, `connection_request`, `list_assigned_tools`, `call_assigned_tool`) and forwards calls to the active Paperclip run's runtime MCP endpoints using the ephemeral run tokens received by `/wake`. `GET`/`DELETE` return `405` (no standalone SSE stream).
- `GET /healthz` — liveness.
- `GET /readyz` — readiness; fetches PicoClaw's Agent Card, reports `runtime_mcp_active`, and returns `503` if PicoClaw is unreachable.
- `GET /` — endpoint summary.

## How a wake is handled

1. The bridge parses the Paperclip HTTP adapter body and header: `runId`, `agentId`, issue id, wake reason, comment/approval ids, and raw context.
2. It resolves the agent name/company id via `GET {PAPERCLIP_API_URL}/api/agents/me` using the agent API key (best effort).
3. It derives an A2A `contextId` from the session strategy and sanitizes it to PicoClaw's `[A-Za-z0-9._-]{1,128}` rule.
4. It builds a heartbeat prompt containing:
   - the agent identity and current issue summary extracted from `paperclipWake.issue`;
   - `PAPERCLIP_API_URL`, `PAPERCLIP_API_KEY`, agent/company/run/task/wake ids;
   - HTTP rules (Authorization + `X-Paperclip-Run-Id` on mutations) and an example `curl` command;
   - Paperclip's heartbeat workflow (checkout, read issue/comments, work, interactions, blocked/done PATCH, comments);
   - when the wake carries runtime MCP access, a short note telling PicoClaw to use its Paperclip MCP proxy tools (`connections_search`, `connection_request`, `list_assigned_tools`, `call_assigned_tool`);
   - the Paperclip wake context JSON, excluding `paperclipRuntimeTools`, `paperclipRuntimeMcpServers`, `paperclipRuntimeMcp`, and `paperclipManagedMcp` runtime credentials that PicoClaw must not see.
5. If the wake includes `paperclipRuntimeTools` and/or `paperclipRuntimeMcpServers` (from the external adapter's `ctx.runtimeMcp.getServers()`), the bridge rewrites loopback Paperclip URLs (same port as `PAPERCLIP_API_URL`) to the reachable Paperclip API origin and registers the run in memory for the duration of this wake. `POST /mcp/paperclip` resolves PicoClaw's proxy tool calls to the most recently registered active run (or an explicit `run_id` argument on the assigned-tool tools), forwards them upstream with the run's bearer tokens, and strips the registration when the wake finishes or is cancelled. If multiple wakes are active concurrently, the most recent run without an explicit `run_id` is used.
6. It submits the prompt to PicoClaw over A2A `SendMessage` with `returnImmediately: true` and `messageId = runId` (idempotent across Paperclip retries), then follows task updates via `SubscribeToTask` SSE until the task reaches a terminal state. If Paperclip cancels/times out the request, the bridge cancels the PicoClaw task with `CancelTask`.
7. For Agent Chat turns (`context.conversationMode === true`) the bridge renders a compact prompt with the new user message(s) and asks PicoClaw to answer directly without touching the Paperclip API; after PicoClaw replies, the bridge posts that text to `POST /api/issues/{issueId}/comments` using the agent API key and `X-Paperclip-Run-Id` so Paperclip settles the conversation with the real reply.
8. The final PicoClaw artifact text is returned as the HTTP adapter response. (Paperclip's `http` adapter ignores the response body and only records its own `HTTP POST <url>` summary, which is why Agent Chat replies must be posted as comments as described above.)

## PicoClaw-side requirements

The example config in `examples/picoclaw/config.json` contains the relevant settings:

- `channel_list.a2a`: enabled with `host: "0.0.0.0"`, a bearer token in `.security.yml`, and a `task_timeout_seconds` large enough for your tasks. PicoClaw refuses a non-loopback A2A host without tokens.
- `tools.exec.allow_remote: true`: required because A2A is treated as a remote channel.
- `tools.exec.command_rules` with an allow rule for `curl`: PicoClaw's AST risk classifier rates `curl -d ...` / `-X POST` as `high` risk while the default threshold is `medium`. Allow `^curl\b.*` (as in the example) or narrow the regex to your Paperclip API URL. Without it, PicoClaw's `exec` rejects the `curl` commands that call the Paperclip API with `Command blocked by risk classifier`.
- `context_window`: the prompt includes the Paperclip wake context (often 10-30 KB). Use a model context window large enough (for example 131072) to avoid needless compaction.
- `tools.mcp.enabled: true` plus the `paperclip` server entry pointing at `POST http://bridge:8080/mcp/paperclip` (full Docker stack) or `http://<mac-ip>:8080/mcp/paperclip` (remote bridge), with `type: "http"` and `headers.Authorization: "Bearer <BRIDGE_MCP_TOKEN>"`. This gives PicoClaw the four stable proxy tools; see [Controlling a remote PicoClaw](#controlling-a-remote-picoclaw-for-example-on-a-raspberry-pi).
- Model credentials: replace the placeholder `model_list` entry with your provider/model/API key.

PicoClaw's A2A channel keeps a conversation per `contextId`. With `BRIDGE_SESSION_STRATEGY=issue`, a Paperclip issue keeps the same PicoClaw session across heartbeats, comment wakes, and disposition-repair wakes.

## Security notes

- Set `BRIDGE_AUTH_TOKEN`; otherwise anyone who can reach the bridge can trigger PicoClaw prompts.
- The Paperclip agent API key is included in the prompt handed to PicoClaw so the agent can authenticate against the Paperclip API. That means it can appear in PicoClaw session history/logs; use a dedicated agent key with minimal scope and rotate it if needed. The bridge itself does not log prompts or keys.
- Paperclip's `http` adapter only records the final HTTP status/text summary for the run; the PicoClaw reply is returned in the bridge response, not streamed into the Paperclip run transcript. PicoClaw's own logs/events and Paperclip activity/comments remain the detailed audit trail.
- The bridge strips `paperclipRuntimeTools`, `paperclipRuntimeMcpServers`, `paperclipRuntimeMcp`, and `paperclipManagedMcp` from the context JSON shown in the prompt, keeps the run-scoped MCP tokens only in process memory for the duration of the wake, and never logs them. The MCP proxy only talks to Paperclip-provided MCP URLs (with loopback rewrite to `PAPERCLIP_API_URL`) and to PicoClaw clients that present `BRIDGE_MCP_TOKEN`.
- Setting `BRIDGE_BIND_ADDR=0.0.0.0` publishes the bridge on the LAN so a remote PicoClaw can reach `/mcp/paperclip`; both `/wake` and `/mcp/paperclip` are then protected only by their bearer tokens, so use strong, distinct `BRIDGE_AUTH_TOKEN` and `BRIDGE_MCP_TOKEN` values and keep the host firewalled appropriately.
- Keep the bridge and PicoClaw on a private Docker network when they run in the same compose stack; the compose stack does not publish PicoClaw's A2A port. For remote PicoClaw, ensure only the bridge MCP/wake ports needed are reachable from the Pi (and Paperclip's port as needed for `curl` callbacks).

## Development

```sh
go test ./...          # unit tests (stdlib only)
go test -race ./...
go vet ./...
make build             # bin/paperclip-picoclaw-bridge
```

### End-to-end test with Docker

`./e2e/run.sh` (or `make e2e`) starts real Paperclip and PicoClaw containers plus the bridge and a mock OpenAI-compatible LLM:

1. Builds the bridge, mock LLM, and PicoClaw (from `../picoclaw` by default; set `PICOCLAW_CONTEXT` to override; a git checkout is snapshotted to a clean temporary build context to avoid sending gigabytes of local build caches).
2. Starts Paperclip (authenticated/private mode) and bootstraps an admin user + company + `http` agent through the real API.
3. Waits for Paperclip's lifecycle verification (`HEAD /wake`) to mark the agent ready.
4. Creates an assigned issue, which triggers a Paperclip heartbeat.
5. The mock LLM makes PicoClaw call its `exec` tool with `curl` to `PATCH /api/issues/{id}` `{"status":"done","comment":"E2E: completed by PicoClaw via paperclip-picoclaw-bridge"}`, then replies with a final assistant message.
6. Asserts the issue is `done`, the completion comment exists, the mock LLM saw the prompt and the tool result, and the Paperclip heartbeat run succeeded.

Useful variables: `PAPERCLIP_PORT` (default `13100`), `BRIDGE_PORT` (default `18080`), `MOCK_LLM_PORT` (default `18081`), `E2E_KEEP=1` to keep the stack after a run, `PAPERCLIP_IMAGE` to override the Paperclip image. The test tears down its own compose project and volumes.

### Manual API check

```sh
curl -s http://localhost:8080/healthz
curl -s http://localhost:8080/readyz
curl -s -X POST http://localhost:8080/wake \
  -H "Authorization: Bearer $BRIDGE_AUTH_TOKEN" \
  -H "X-Paperclip-Api-Key: $AGENT_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"agentId":"agent-1","runId":"run-1","context":{"issueId":"issue-1","wakeReason":"on_demand"}}'
```

## Troubleshooting

- **Agent stuck in `verifying` / "Execution configuration check failed"**: Paperclip's HTTP adapter probe is blocked or failing. Ensure the bridge is reachable from the Paperclip container, `PAPERCLIP_HTTP_ADAPTER_PRIVATE_ENDPOINT_ALLOWLIST` contains the exact bridge origin (`http://172.31.0.11:8080` in the default compose, `http://172.30.0.11:8080` in the remote compose), and the bridge answers `HEAD /wake` with `200` (check `curl -I http://<bridge-ip>:8080/wake` from the Paperclip container). Paperclip's lifecycle retry endpoint is `POST /api/agents/{id}/lifecycle/retry`.
- **Runs fail with "HTTP adapter endpoint did not respond in time" after 30s**: Paperclip's HTTP adapter applies a fixed 30-second response-header timeout to hostname-based URLs. Use the bridge's IP-literal URL (as in the compose files) or keep the HTTP adapter call short; see the remote compose comment.
- **`Command blocked by risk classifier`** in PicoClaw logs: PicoClaw's `exec` risk classifier is rejecting `curl`. Add the `command_rules` allow entry shown in `examples/picoclaw/config.json` (narrow it to your Paperclip API if desired) or raise `risk_threshold` for trusted environments.
- **Runtime MCP tool calls fail with `http://localhost:3100/... connection refused`**: the bridge rewrites loopback Paperclip runtime URLs only when their port matches `PAPERCLIP_API_URL` and that URL is not itself loopback. Make sure `PAPERCLIP_API_URL` on the bridge is an origin reachable from the bridge container (for example `http://192.168.1.50:3100` in `docker-compose.remote.yml`) and rebuild/redeploy the bridge after updating it.
- **PicoClaw does not show `mcp_paperclip_*` tools**: check the Pi gateway log for `"server":"paperclip"` / `toolCount: 4` and verify the configured URL/token from the Pi (`curl -X POST http://<bridge-ip>:8080/mcp/paperclip -H "Authorization: Bearer <BRIDGE_MCP_TOKEN>" -H "Content-Type: application/json" -H "Accept: application/json, text/event-stream" -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'`). Restart the PicoClaw gateway/launcher after editing `config.json`; the MCP server is connected at startup, not hot-reloaded per wake.
- **`list_assigned_tools` returns no tools**: the active wake must include `paperclipRuntimeMcpServers` (only the external `picoclaw_gateway` adapter forwards `ctx.runtimeMcp.getServers()`; Paperclip's built-in `http` adapter only sends `paperclipRuntimeTools`). Also verify the agent has an assigned tool profile/connection in Paperclip. While no run is active, every proxy tool returns a "No active Paperclip run" tool error by design.
- **`409 context_busy` from the bridge**: a PicoClaw task is still running for the same `contextId` (usually the same issue). Paperclip normally serializes runs per agent; wait for the current run to end or cancel it.
- **`504 timeout`**: raise Paperclip `adapterConfig.timeoutMs`, `BRIDGE_MAX_WAIT`, and PicoClaw A2A `task_timeout_seconds` together.
- **`401 unauthorized` from the bridge**: the Paperclip adapter `Authorization` header must be `Bearer <BRIDGE_AUTH_TOKEN>`.
- **Issue stays `in_progress` after the run**: PicoClaw must actually call the Paperclip API. Check its logs/transcript for failed `curl` or tool errors. If a run ends without a recorded disposition, Paperclip schedules a bounded disposition-repair wake on the same issue.
