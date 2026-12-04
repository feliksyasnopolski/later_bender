import express, { type RequestHandler } from "express";
import { randomUUID } from "node:crypto";
import { McpServer } from "@modelcontextprotocol/sdk/server/mcp.js";
import { StreamableHTTPServerTransport } from "@modelcontextprotocol/sdk/server/streamableHttp.js";
import {
  getOAuthProtectedResourceMetadataUrl,
  mcpAuthMetadataRouter,
} from "@modelcontextprotocol/sdk/server/auth/router.js";
import { requireBearerAuth } from "@modelcontextprotocol/sdk/server/auth/middleware/bearerAuth.js";
import { InvalidTokenError } from "@modelcontextprotocol/sdk/server/auth/errors.js";
import type { AuthInfo } from "@modelcontextprotocol/sdk/server/auth/types.js";
import { LaterBenderApi } from "./api.js";
import { registerTools } from "./tools.js";
import {
  bridgeAuthorized,
  implicitSession,
  registerCodeModeTools,
  sdkRequest,
} from "./code-mode.js";
import { z } from "zod";

const sdkInput = z.strictObject({
  name: z.string().max(80),
  args: z.record(z.string(), z.unknown()),
  conversation: z.string().max(1024).optional(),
});

const resourceUrl = new URL(
  process.env.MCP_RESOURCE_URL ||
    "https://laterbender-mcp.felixworks.v6.rocks/mcp",
);
const issuerUrl = new URL(
  process.env.LATER_BENDER_OAUTH_ISSUER ||
    "https://laterbender-api.felixworks.v6.rocks",
);
const issuerOrigin = issuerUrl.origin;
const apiBaseUrl = process.env.LATER_BENDER_API_BASE_URL;

async function verifyAccessToken(token: string): Promise<AuthInfo> {
  if (!apiBaseUrl)
    throw new InvalidTokenError("Token verification is not configured");
  const response = await fetch(
    `${apiBaseUrl.replace(/\/$/, "")}/api/oauth/token_info`,
    {
      headers: { Accept: "application/json", Authorization: `Bearer ${token}` },
    },
  );
  if (!response.ok) throw new InvalidTokenError("Invalid or expired token");
  const info = (await response.json()) as {
    active: boolean;
    user_id: number;
    client_id: string;
    scope: string;
    exp: number;
  };
  if (!info.active || !info.user_id || !info.exp)
    throw new InvalidTokenError("Invalid or expired token");
  return {
    token,
    clientId: info.client_id,
    scopes: info.scope.split(" ").filter(Boolean),
    expiresAt: info.exp,
    extra: { userId: info.user_id },
  };
}

export function createApp(
  apiFactory: (
    token: string,
    conversationId?: string,
    requestId?: string,
  ) => LaterBenderApi = (token, conversationId, requestId) =>
    new LaterBenderApi(
      apiBaseUrl,
      token,
      fetch,
      undefined,
      conversationId,
      requestId,
    ),
  tokenVerifier: (token: string) => Promise<AuthInfo> = verifyAccessToken,
) {
  const app = express();
  app.use((request, response, next) => {
    const requestId = randomUUID();
    const started = process.hrtime.bigint();
    let logged = false;
    const logRequest = (outcome: "complete" | "premature_close") => {
      if (logged) return;
      logged = true;
      const durationMs = Number(process.hrtime.bigint() - started) / 1e6;
      console.log(
        JSON.stringify({
          event: "http_request",
          request_id: requestId,
          method: request.method,
          route: request.path,
          status: response.statusCode,
          outcome,
          duration_ms: Math.round(durationMs * 100) / 100,
        }),
      );
    };
    response.setHeader("X-Request-Id", requestId);
    response.on("finish", () => logRequest("complete"));
    response.on("close", () => logRequest("premature_close"));
    response.locals.requestId = requestId;
    next();
  });
  app.use(express.json());
  const metadata = {
    issuer: issuerOrigin,
    authorization_endpoint: new URL("/oauth/authorize", issuerOrigin).href,
    token_endpoint: new URL("/oauth/token", issuerOrigin).href,
    registration_endpoint: new URL("/oauth/register", issuerOrigin).href,
    response_types_supported: ["code"],
    grant_types_supported: ["authorization_code", "refresh_token"],
    code_challenge_methods_supported: ["S256"],
    token_endpoint_auth_methods_supported: ["none"],
    scopes_supported: ["mcp"],
  };
  app.use(
    mcpAuthMetadataRouter({
      oauthMetadata: metadata,
      resourceServerUrl: resourceUrl,
      scopesSupported: ["mcp"],
      resourceName: "Later, Bender",
    }),
  );
  const auth = requireBearerAuth({
    verifier: { verifyAccessToken: tokenVerifier },
    resourceMetadataUrl: getOAuthProtectedResourceMetadataUrl(resourceUrl),
  }) as RequestHandler;
  app.post(
    "/internal/code-mode/sdk",
    (request, response, next) => {
      if (!bridgeAuthorized(request.header("X-Code-Mode-Key"))) {
        response.sendStatus(404);
        return;
      }
      next();
    },
    auth,
    async (request, response) => {
      const parsed = sdkInput.safeParse(request.body);
      if (!parsed.success) {
        response.status(422).json({
          error: {
            code: "validation_failed",
            message: "Invalid SDK request",
            retryable: false,
          },
        });
        return;
      }
      const { conversation, name, args } = parsed.data;
      try {
        const api = apiFactory(
          request.auth!.token,
          conversation,
          response.locals.requestId,
        );
        response.json(await sdkRequest(api, name, args));
      } catch {
        response.status(503).json({
          error: {
            code: "backend_unavailable",
            message: "LB operation outcome could not be confirmed",
            retryable: false,
          },
        });
      }
    },
  );
  app.all("/mcp", auth, async (request, response) => {
    const server = new McpServer(
      { name: "later-bender", version: "0.1.0" },
      {
        instructions:
          "Later Bender stores explicit durable user state. Tasks are actionable work. Notes are durable non-actionable context such as ideas, decisions, findings, hypotheses, possible directions, constraints, observations, and discussion results. Projectless Notes are user-level durable memory; Project Notes belong to one project. Use search_memory for recall when the location is unknown or may be either a Task or Note. Use list_tasks/list_notes to browse a known scope with structured filters. Search and list results are summaries; use get_task/get_note for complete content. When a Task synthesizes existing Notes, attach materially relevant Notes with related_note_ids. Work contexts are selected per host conversation using supported host-provided session metadata, scoped to the authenticated actor. work_context_start binds the new context to this conversation; work_context_select explicitly resumes and transfers the binding to this conversation. Calls with host conversation identity can omit context_id on context-sensitive tools, which resolve the conversation's selected context. Passing context_id explicitly is an intentional override; explicit IDs remain required for clients without conversation metadata. The conversation identifier is not authorization. If no selected context exists for this conversation, start one or select one; never guess from contexts owned by other conversations.",
      },
    );
    const meta = request.body?.params?._meta;
    const sessions = [
      meta?.["openai/session"],
      meta?.["com.anthropic/session"],
    ];
    const conversationId = sessions.find(
      (session): session is string =>
        typeof session === "string" && session.length > 0,
    );
    const api = apiFactory(
      request.auth!.token,
      conversationId,
      response.locals.requestId,
    );
    registerTools(server, api);
    registerCodeModeTools(
      server,
      api,
      implicitSession(request.auth!.clientId, meta),
    );
    const transport = new StreamableHTTPServerTransport({
      sessionIdGenerator: undefined,
      enableJsonResponse: true,
    });
    response.on("close", () => transport.close());
    try {
      await server.connect(transport);
      await transport.handleRequest(request, response, request.body);
    } catch (error) {
      console.error(
        JSON.stringify({
          event: "mcp_error",
          request_id: response.locals.requestId,
          error_type: error instanceof Error ? error.name : "unknown",
          headers_sent: response.headersSent,
        }),
      );
      if (!response.headersSent)
        response.status(500).json({
          error: "MCP server error",
          message: error instanceof Error ? error.message : String(error),
        });
    }
  });
  app.get("/health", (_request, response) => response.json({ ok: true }));
  return app;
}

if (process.env.NODE_ENV !== "test")
  createApp().listen(Number(process.env.PORT || 3000), "0.0.0.0", () =>
    console.log("Later, Bender MCP listening"),
  );
