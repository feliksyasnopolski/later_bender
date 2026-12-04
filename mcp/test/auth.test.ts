import assert from "node:assert/strict";
import type { AuthInfo } from "@modelcontextprotocol/sdk/server/auth/types.js";
import { test } from "node:test";
import { LaterBenderApi } from "../src/api.js";
import { createApp } from "../src/server.js";

async function withApp(
  run: (baseUrl: string) => Promise<void>,
  tokenVerifier?: (token: string) => Promise<AuthInfo>,
  apiFactory: (token: string, conversationId?: string) => LaterBenderApi = (token) => new LaterBenderApi("https://example.test", token),
) {
  const server = createApp(apiFactory, tokenVerifier).listen(0);
  await new Promise<void>((resolve) => server.once("listening", resolve));
  const address = server.address();
  assert.ok(address && typeof address !== "string");
  try { await run(`http://127.0.0.1:${address.port}`); } finally { server.close(); }
}

test("MCP requires bearer auth and advertises protected-resource metadata", async () => {
  await withApp(async (baseUrl) => {
    const response = await fetch(`${baseUrl}/mcp`, { method: "POST", headers: { "content-type": "application/json" }, body: "{}" });
    assert.equal(response.status, 401);
    assert.match(response.headers.get("www-authenticate") || "", /resource_metadata=/);
    const metadata = await fetch(`${baseUrl}/.well-known/oauth-protected-resource/mcp`);
    assert.equal(metadata.status, 200);
    const body = await metadata.json();
    assert.deepEqual(body.authorization_servers, ["https://laterbender-api.felixworks.v6.rocks"]);
    assert.deepEqual(body.scopes_supported, ["mcp"]);
  });
});

test("MCP initialize does not inject generic server instructions into every client tool exchange", async () => {
  const token = "test-token";
  const verifier = async (received: string): Promise<AuthInfo> => {
    assert.equal(received, token);
    return { token, clientId: "test-client", scopes: ["mcp"], expiresAt: 2_000_000_000 };
  };
  await withApp(async (baseUrl) => {
    const response = await fetch(`${baseUrl}/mcp`, {
      method: "POST",
      headers: { authorization: `Bearer ${token}`, "content-type": "application/json", accept: "application/json, text/event-stream", "mcp-protocol-version": "2025-06-18" },
      body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "initialize", params: {
        protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "test-client", version: "1" },
      } }),
    });
    assert.equal(response.status, 200);
    const result = (await response.json()).result;
    assert.equal(result.serverInfo.name, "later-bender");
    assert.equal(result.instructions, undefined);
  }, verifier);
});

test("MCP recognizes OpenAI and Claude per-conversation metadata", async () => {
  const token = "test-token";
  const authInfo: AuthInfo = { token, clientId: "test-client", scopes: ["mcp"], expiresAt: 2_000_000_000 };
  const seen: Array<string | undefined> = [];
  const verifier = async (received: string): Promise<AuthInfo> => { assert.equal(received, token); return authInfo; };
  const apiFactory = (receivedToken: string, conversationId?: string) => {
    assert.equal(receivedToken, token);
    seen.push(conversationId);
    return new LaterBenderApi("https://example.test", receivedToken);
  };
  await withApp(async (baseUrl) => {
    const metas = [
      { "openai/session": "v1/openai-A" },
      { "com.anthropic/session": "v1/claude-A" },
      { "com.anthropic/session": "v1/claude-B" },
      { "com.anthropic/session": "v1/claude-A" },
      { "openai/session": "v1/openai-A", "com.anthropic/session": "v1/claude-A" },
      { "openai/session": "", "com.anthropic/session": "v1/claude-A" },
      undefined,
    ];
    for (const [index, meta] of metas.entries()) {
      const response = await fetch(`${baseUrl}/mcp`, {
        method: "POST",
        headers: { authorization: `Bearer ${token}`, "content-type": "application/json", accept: "application/json, text/event-stream", "mcp-protocol-version": "2025-06-18" },
        body: JSON.stringify({ jsonrpc: "2.0", id: index + 1, method: "tools/list", params: meta ? { _meta: meta } : {} }),
      });
      assert.equal(response.status, 200);
      const json = await response.json();
      assert.ok(!JSON.stringify(json).includes("__TEMP_mcp_request_diagnostic"));
    }
  }, verifier, apiFactory);
  assert.deepEqual(seen, ["v1/openai-A", "v1/claude-A", "v1/claude-B", "v1/claude-A", "v1/openai-A", "v1/claude-A", undefined]);
});
