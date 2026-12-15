// Paperclip external adapter for paperclip-picoclaw-bridge.
//
// The built-in `http` adapter has a ~30s/300s response-header ceiling from
// Paperclip's SSRF-guarded fetch path, which is too short for real PicoClaw
// tasks. This adapter is loaded in-process by Paperclip and talks to the same
// Go bridge over node:http/https, waiting as long as configured.

import http from "node:http";
import https from "node:https";

export const type = "picoclaw_gateway";
export const label = "PicoClaw Gateway";
export const models = [];
export const agentConfigurationDoc = `# picoclaw_gateway agent configuration

Adapter: picoclaw_gateway

Runs heartbeats against paperclip-picoclaw-bridge and, through it, a PicoClaw
A2A channel. Unlike the built-in http adapter it waits for long-running PicoClaw
tasks without Paperclip's response-header timeout.

Core fields:
- url (string, required): bridge wake URL, for example http://172.30.0.11:8080/wake
- headers (object, optional): request headers, e.g. Authorization and X-Paperclip-Api-Key
- timeoutSec (number, optional): wait budget in seconds (0 = no adapter timeout)
- method (string, optional): HTTP method, default POST
- payloadTemplate (object, optional): extra JSON fields merged into the wake body

The adapter also forwards Paperclip's run-scoped runtime MCP descriptors:
paperclipRuntimeTools (runtimeTools) and paperclipRuntimeMcpServers
(ctx.runtimeMcp.getServers(), for example assigned app MCP tools such as
Supabase). The bridge exposes them to PicoClaw through its stable /mcp/paperclip
endpoint while the run is active.
`;

function asString(value, fallback = "") {
  return typeof value === "string" && value.trim().length > 0 ? value.trim() : fallback;
}

function asNumber(value, fallback = 0) {
  if (typeof value === "number" && Number.isFinite(value)) return value;
  if (typeof value === "string" && value.trim() !== "") {
    const parsed = Number(value);
    if (Number.isFinite(parsed)) return parsed;
  }
  return fallback;
}

function plainObject(value) {
  return value && typeof value === "object" && !Array.isArray(value) ? value : {};
}

function collectRuntimeMcpServers(ctx) {
  const access = ctx?.runtimeMcp;
  if (!access || typeof access.getServers !== "function") return [];
  let servers;
  try {
    servers = access.getServers();
  } catch {
    return [];
  }
  if (!Array.isArray(servers)) return [];
  const out = [];
  for (const server of servers) {
    if (!server || typeof server !== "object") continue;
    const name = asString(server.name);
    const url = asString(server.url);
    const token = asString(server.token);
    if (!name || !url || !token) continue;
    const connectionId = asString(server.connectionId);
    out.push({ name, url, token, ...(connectionId ? { connectionId } : {}) });
  }
  return out;
}

function requestJson(url, options = {}) {
  const { method = "POST", headers = {}, body = null, timeoutMs = 0, signal = null } = options;
  return new Promise((resolve, reject) => {
    let parsed;
    try {
      parsed = new URL(url);
    } catch (err) {
      reject(new Error(`Invalid url: ${url}`));
      return;
    }
    if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
      reject(new Error(`Unsupported protocol: ${parsed.protocol}`));
      return;
    }
    if (signal?.aborted) {
      const err = new Error("Request aborted");
      err.code = "ABORT_ERR";
      reject(err);
      return;
    }

    const payload = body == null ? null : Buffer.from(body, "utf8");
    const reqHeaders = { ...headers };
    if (payload) {
      reqHeaders["content-type"] = reqHeaders["content-type"] ?? "application/json";
      reqHeaders["content-length"] = String(payload.length);
    }

    const transport = parsed.protocol === "https:" ? https : http;
    let settled = false;
    let timer = null;

    const finish = (fn, value) => {
      if (settled) return;
      settled = true;
      if (timer) clearTimeout(timer);
      signal?.removeEventListener?.("abort", onAbort);
      fn(value);
    };
    const req = transport.request(
      parsed,
      { method, headers: reqHeaders },
      (res) => {
        const chunks = [];
        let total = 0;
        res.on("data", (chunk) => {
          total += chunk.length;
          if (total <= 8 * 1024 * 1024) chunks.push(chunk);
        });
        res.on("end", () => {
          finish(resolve, {
            statusCode: res.statusCode ?? 0,
            headers: res.headers,
            body: Buffer.concat(chunks).toString("utf8"),
          });
        });
        res.on("error", (err) => finish(reject, err));
      },
    );
    const onAbort = () => {
      const err = new Error("Request aborted");
      err.code = "ABORT_ERR";
      req.destroy(err);
    };
    signal?.addEventListener?.("abort", onAbort, { once: true });
    if (timeoutMs > 0) {
      timer = setTimeout(() => {
        const err = new Error(`Timed out after ${timeoutMs}ms`);
        err.code = "ETIMEDOUT";
        req.destroy(err);
      }, timeoutMs);
      timer.unref?.();
    }
    req.on("error", (err) => finish(reject, err));
    if (payload) req.write(payload);
    req.end();
  });
}

function summarizeFailure(statusCode, body) {
  let detail = "";
  try {
    const parsed = JSON.parse(body);
    detail = asString(parsed?.error) || asString(parsed?.code);
  } catch {
    detail = String(body ?? "").trim();
  }
  if (detail.length > 300) detail = `${detail.slice(0, 300)}...`;
  return `Bridge responded HTTP ${statusCode}${detail ? `: ${detail}` : ""}`;
}

async function testEnvironment(ctx) {
  const config = plainObject(ctx?.config);
  const url = asString(config.url);
  const checks = [];
  if (!url) {
    return {
      adapterType: ctx?.adapterType ?? type,
      status: "fail",
      checks: [{ code: "picoclaw_gateway_url_missing", level: "error", message: "Bridge URL is required." }],
      testedAt: new Date().toISOString(),
    };
  }
  let parsed;
  try {
    parsed = new URL(url);
  } catch {
    return {
      adapterType: ctx?.adapterType ?? type,
      status: "fail",
      checks: [{ code: "picoclaw_gateway_url_invalid", level: "error", message: `Invalid URL: ${url}` }],
      testedAt: new Date().toISOString(),
    };
  }
  if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
    return {
      adapterType: ctx?.adapterType ?? type,
      status: "fail",
      checks: [{ code: "picoclaw_gateway_url_protocol", level: "error", message: `Unsupported protocol: ${parsed.protocol}` }],
      testedAt: new Date().toISOString(),
    };
  }
  const headers = {};
  for (const [key, value] of Object.entries(plainObject(config.headers))) {
    if (typeof value === "string") headers[key] = value;
  }
  try {
    const res = await requestJson(url, { method: "HEAD", headers, timeoutMs: 5000 });
    if (res.statusCode >= 200 && res.statusCode < 300 || res.statusCode === 405 || res.statusCode === 501) {
      checks.push({ code: "picoclaw_gateway_probe_ok", level: "info", message: "Bridge endpoint responded to a HEAD probe." });
      return { adapterType: ctx?.adapterType ?? type, status: "pass", checks, testedAt: new Date().toISOString() };
    }
    checks.push({
      code: "picoclaw_gateway_probe_status",
      level: "error",
      message: `Bridge endpoint returned HTTP ${res.statusCode}.`,
    });
  } catch (err) {
    checks.push({
      code: "picoclaw_gateway_probe_failed",
      level: "error",
      message: `Bridge endpoint probe failed: ${err instanceof Error ? err.message : String(err)}`,
    });
  }
  return { adapterType: ctx?.adapterType ?? type, status: "fail", checks, testedAt: new Date().toISOString() };
}

async function execute(ctx) {
  const config = plainObject(ctx.config);
  const url = asString(config.url);
  if (!url) {
    return {
      exitCode: 1,
      signal: null,
      timedOut: false,
      errorMessage: "picoclaw_gateway adapter missing url",
      errorCode: "picoclaw_gateway_url_missing",
    };
  }
  const method = asString(config.method, "POST").toUpperCase();
  const timeoutSec = Math.max(0, asNumber(config.timeoutSec, 900));
  const timeoutMs = timeoutSec > 0 ? timeoutSec * 1000 : 0;

  const headers = {};
  for (const [key, value] of Object.entries(plainObject(config.headers))) {
    if (typeof value === "string") headers[key] = value;
  }
  delete headers["x-paperclip-run-id"];

  const payloadTemplate = plainObject(config.payloadTemplate);
  const runtimeMcpServers = collectRuntimeMcpServers(ctx);
  const body = JSON.stringify({
    ...payloadTemplate,
    agentId: ctx.agent.id,
    runId: ctx.runId,
    context: ctx.context,
    connectionInstructions: ctx.context?.connectionInstructions ?? null,
    ...(ctx.runtimeTools ? { paperclipRuntimeTools: ctx.runtimeTools } : {}),
    ...(runtimeMcpServers.length > 0 ? { paperclipRuntimeMcpServers: runtimeMcpServers } : {}),
  });

  await ctx.onLog?.("stdout", `[picoclaw-gateway] POST ${url} runId=${ctx.runId}\n`);

  const started = Date.now();
  try {
    ctx.onDispatch?.();
    const res = await requestJson(url, {
      method,
      headers: {
        accept: "application/json",
        ...headers,
        "content-type": "application/json",
        "x-paperclip-run-id": ctx.runId,
      },
      body,
      timeoutMs,
      signal: ctx.signal ?? null,
    });
    if (res.statusCode < 200 || res.statusCode >= 300) {
      return {
        exitCode: 1,
        signal: null,
        timedOut: false,
        errorMessage: summarizeFailure(res.statusCode, res.body),
        errorCode: "picoclaw_gateway_http_error",
        resultJson: { statusCode: res.statusCode },
      };
    }
    let parsed = null;
    try {
      parsed = JSON.parse(res.body);
    } catch {
      parsed = null;
    }
    const output = asString(parsed?.output);
    const state = asString(parsed?.state, "TASK_STATE_COMPLETED");
    if (output) {
      await ctx.onLog?.("stdout", `[picoclaw-gateway] reply (${Date.now() - started}ms): ${output.slice(0, 2000)}\n`);
    }
    return {
      exitCode: 0,
      signal: null,
      timedOut: false,
      summary: output || `PicoClaw ${state}`,
      resultJson: parsed ?? { raw: res.body.slice(0, 2000) },
    };
  } catch (err) {
    const message = err instanceof Error ? err.message : String(err);
    const code = err && typeof err === "object" ? err.code : undefined;
    if (code === "ETIMEDOUT") {
      return {
        exitCode: null,
        signal: null,
        timedOut: true,
        errorMessage: `PicoClaw bridge timed out after ${timeoutSec}s`,
        errorCode: "picoclaw_gateway_timeout",
      };
    }
    if (code === "ABORT_ERR" || ctx.signal?.aborted) {
      return {
        exitCode: null,
        signal: "SIGTERM",
        timedOut: false,
        errorMessage: "PicoClaw run cancelled",
        errorCode: "picoclaw_gateway_cancelled",
      };
    }
    return {
      exitCode: 1,
      signal: null,
      timedOut: false,
      errorMessage: `PicoClaw bridge request failed: ${message}`,
      errorCode: "picoclaw_gateway_request_failed",
    };
  }
}

export function createServerAdapter() {
  return {
    type,
    label,
    execute,
    testEnvironment,
    models,
    supportsLocalAgentJwt: false,
    supportsInstructionsBundle: false,
    runtimeToolDelivery: "invocation_context",
    agentConfigurationDoc,
  };
}
