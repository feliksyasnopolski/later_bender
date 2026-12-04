import assert from "node:assert/strict";
import { once } from "node:events";
import { test } from "node:test";
import { ApiError, LaterBenderApi } from "../src/api.js";
import { createApp } from "../src/server.js";

const bridgeKey = "test-internal-key";

test("Code Mode resolves only approved host metadata and keeps the granular MCP and SDK on the authenticated API", async () => {
  const config = {
    LB_CODE_MODE_BRIDGE_KEY: bridgeKey,
    LB_CODE_MODE_ANTHROPIC_CLIENT_IDS: "anthropic-client",
    LB_CODE_MODE_OPENAI_CLIENT_IDS: "openai-client",
  };
  const previous = Object.fromEntries(Object.keys(config).map(key => [key, process.env[key]]));
  Object.assign(process.env, config);
  const observed: Array<Record<string, unknown>> = [];
  const app = createApp((token, conversation) => {
    const api = new LaterBenderApi("https://unused.test", token);
    api.codeMode = async (payload, key) => {
      assert.equal(key, bridgeKey);
      observed.push(payload);
      if (payload.action === "cancel") throw new ApiError("code_mode_unavailable", 503, "Runner unavailable");
      return { session: payload.session, status: "ok", sections: [{ kind: "value (text)", text: "🍊\n42" }] };
    };
    api.readScratchpad = async () => ({ scratchpad: conversation ?? "unbound" });
    api.getTask = async ref => {
      assert.equal(ref, "LB-7");
      if (token !== "owner") throw new ApiError("not_found", 404, "Resource not found");
      return {
        ref, number: 7, title: "Owned", status: "ready", priority: "normal", position: 0,
        tags: [], related_note_ids: [], context: null, intended_direction: null, related_notes: [],
        related_files: [], citations: [], created_at: "now", updated_at: "now",
        project: { slug: "lb", shorthand: "LB", name: "LB" },
      };
    };
    return api;
  }, async token => ({
    token, clientId: ({ owner: "anthropic-client", openai: "openai-client", custom: "api-token:7" } as Record<string, string>)[token] ?? "other-client",
    scopes: ["mcp"], expiresAt: Math.floor(Date.now() / 1000) + 60,
  })).listen(0);
  await once(app, "listening");
  try {
    const address = app.address();
    assert.ok(address && typeof address !== "string");
    const base = `http://127.0.0.1:${address.port}`;
    async function mcp(token: string, method: string, params: object) {
      const response = await fetch(`${base}/mcp`, {
        method: "POST",
        headers: { authorization: `Bearer ${token}`, "content-type": "application/json", accept: "application/json, text/event-stream" },
        body: JSON.stringify({ jsonrpc: "2.0", id: 1, method, params }),
      });
      assert.equal(response.status, 200);
      return (await response.json()).result;
    }
    const anthropic = { "com.anthropic/session": "same", "openai/session": "wrong-host" };
    const call = (token: string, name: string, args: object, meta?: object) => mcp(token, "tools/call", { name, arguments: args, _meta: meta });
    const header = (result: any) => JSON.parse(result.content[0].text);
    const tools = (await mcp("owner", "tools/list", {})).tools;
    assert.deepEqual(tools.filter((tool: any) => tool.name.startsWith("js_")).map((tool: any) => tool.name).sort(), ["js_reset", "js_run", "js_wait"]);
    for (const token of ["custom", "other"]) {
      assert.equal(header(await call(token, "js_run", { code: "1" }, anthropic)).error.code, "no_session_identity");
    }
    const first = await call("owner", "js_run", { code: "42", wait_s: 0, recover_bindings: true }, anthropic);
    const implicit = header(first).session;
    assert.equal(first.structuredContent, undefined);
    assert.equal(first.content[1].text, "value (text)\n🍊\n42");
    assert.equal(observed[0].conversation, "same");
    assert.equal(observed[0].wait_seconds, 0);
    assert.equal(observed[0].recover_bindings, true);
    assert.equal(header(await call("owner", "js_wait", { diagnostics: true }, anthropic)).session, implicit);
    assert.equal(observed[1].diagnostics, true);
    assert.notEqual(header(await call("openai", "js_run", { code: "42" }, { "openai/session": "same" })).session, implicit);
    const explicit = header(await call("custom", "js_run", { session: "new", code: "42" })).session;
    assert.notEqual(explicit, implicit);
    assert.equal(header(await call("custom", "js_wait", { session: explicit, cancel: true })).error.code, "code_mode_unavailable");
    const count = observed.length;
    for (const args of [{ code: "x", user_id: 3 }, { code: "x", wait_s: 6 }, { code: "🥨".repeat(17000) }]) {
      assert.equal((await call("owner", "js_run", args, anthropic)).isError, true);
    }
    assert.equal(observed.length, count);

    async function sdk(token: string, name: string, args: object, key = bridgeKey) {
      const response = await fetch(`${base}/internal/code-mode/sdk`, {
        method: "POST",
        headers: { authorization: `Bearer ${token}`, "x-code-mode-key": key, "content-type": "application/json" },
        body: JSON.stringify({ name, args, conversation: "original-conversation" }),
      });
      return response.ok ? response.json() : { status: response.status };
    }
    assert.deepEqual(await sdk("owner", "get_task", { ref: "LB-7" }, "wrong"), { status: 404 });
    assert.equal((await sdk("other", "get_task", { ref: "LB-7" })).error.code, "not_found");
    assert.equal((await sdk("owner", "get_task", { ref: "LB-7" })).value.task.title, "Owned");
    assert.equal((await sdk("owner", "get_task", {})).error.code, "validation_failed");
    assert.equal((await sdk("owner", "js_run", { code: "2" })).error.code, "unknown_tool");
    assert.equal((await sdk("owner", "scratchpad_read", {})).value.scratchpad, "original-conversation");
    const types = (await sdk("owner", "$help", { name: "get_task" })).value.types;
    assert.match(types, /ref: string/);
    assert.match(types, /task: \{/);
    assert.match((await sdk("owner", "$help", { name: "library_load" })).value.types, /Result = unknown/);
    assert.equal((await call("owner", "get_task", { ref: "LB-7" })).structuredContent.task.title, "Owned");
  } finally {
    for (const [key, value] of Object.entries(previous)) {
      if (value === undefined) delete process.env[key];
      else process.env[key] = value;
    }
    app.close();
  }
});
