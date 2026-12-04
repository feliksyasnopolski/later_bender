import { createHash, randomBytes, timingSafeEqual } from "node:crypto";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { InMemoryTransport } from "@modelcontextprotocol/sdk/inMemory.js";
import { McpServer } from "@modelcontextprotocol/sdk/server/mcp.js";
import type { CallToolResult, Tool } from "@modelcontextprotocol/sdk/types.js";
import { compile } from "json-schema-to-typescript";
import { z } from "zod";
import { ApiError, LaterBenderApi } from "./api.js";
import { registerTools } from "./tools.js";

const sessionRef = z.string().regex(/^JS-[a-f0-9]{48}$/);
const cellRef = z.string().regex(/^CELL-[a-f0-9]{24}$/);
const effectRef = z.string().regex(/^EFF-[a-f0-9]{24}$/);
const effectCursor = z
  .string()
  .min(1)
  .max(128)
  .regex(/^[!-~]+$/);
const evidenceNoteId = z.number().int().positive().max(Number.MAX_SAFE_INTEGER);
const observationOptions = {
  wait_s: z.number().min(0).max(45).optional(),
  max_chars: z.number().int().min(1).max(16384).optional(),
  seen_loss: z
    .string()
    .regex(/^[a-f0-9]{64}$/)
    .optional()
    .describe(
      "Echo loss.marker only after receiving that loss notice for this session. Hides only that notice on this request; diagnostics always shows the latest loss.",
    ),
};
const orientation =
  "Use the lb prefix for tools and helpers (lb.sh, lb.fetch, etc.). lb.help() lists tools, helpers and runtime globals; await lb.help(name) gives usage and types. Bindings live until interpreter loss or reset; save irreplaceable state explicitly. Use js_wait for the latest retained cell. With diagnostics:true, follow prev for history and see loss details, source previews and SDK reconciliation. Pass next_since as since for more output. Use js_effects to check built-in fetch and shell invocations before retrying after loss. The built-in effect journal allows 128 effects per cell; further attempts are refused before dispatch.";

export function bridgeAuthorized(key: string | undefined) {
  const expected = process.env.LB_CODE_MODE_BRIDGE_KEY;
  return Boolean(
    expected && key && timingSafeEqual(digest(expected), digest(key)),
  );
}

function digest(value: string) {
  return createHash("sha256").update(value).digest();
}

// Host names come from operator-approved OAuth client IDs. A metadata field
// alone (including one on a legacy API bearer) does not identify a host.
export function implicitSession(clientId: string, meta: unknown) {
  if (clientId.startsWith("api-token:") || !meta || typeof meta !== "object")
    return undefined;
  const hosts = [
    ["LB_CODE_MODE_OPENAI_CLIENT_IDS", "openai/session"],
    ["LB_CODE_MODE_ANTHROPIC_CLIENT_IDS", "com.anthropic/session"],
  ];
  for (const [setting, namespace] of hosts) {
    if (!process.env[setting]?.split(/\s*,\s*/).includes(clientId)) continue;
    const identity = (meta as Record<string, unknown>)[namespace];
    if (
      typeof identity === "string" &&
      identity.length > 0 &&
      identity.length <= 1024
    ) {
      return {
        session: `JS-${digest(JSON.stringify([clientId, namespace, identity]))
          .toString("hex")
          .slice(0, 48)}`,
        conversation: identity,
      };
    }
  }
}

function toolFailure(error: unknown, session?: string) {
  const known = error instanceof ApiError;
  return {
    isError: true,
    content: [
      {
        type: "text" as const,
        text: JSON.stringify({
          session,
          error: {
            code: known ? error.code : "backend_unavailable",
            message: known ? error.message : "Code Mode request failed",
          },
        }),
      },
    ],
  };
}

export function registerCodeModeTools(
  server: McpServer,
  api: LaterBenderApi,
  identity: ReturnType<typeof implicitSession>,
) {
  async function invoke(
    action: string,
    explicit: string | undefined,
    fields: Record<string, unknown>,
  ) {
    const workspaceScope =
      action === "effects" && fields.workspace_scope === true;
    const session = workspaceScope
      ? undefined
      : explicit === "new"
        ? `JS-${randomBytes(24).toString("hex")}`
        : (explicit ?? identity?.session);
    if (!session && !workspaceScope)
      return toolFailure(
        new ApiError(
          "no_session_identity",
          422,
          'Pass an existing session, or use js_run with session:"new".',
        ),
      );
    const key = process.env.LB_CODE_MODE_BRIDGE_KEY;
    if (!key)
      return toolFailure(
        new ApiError(
          "code_mode_unavailable",
          503,
          "Code Mode is not configured",
        ),
      );
    try {
      const {
        sections = [],
        first_cell,
        ...header
      } = await api.codeMode(
        {
          ...fields,
          action,
          session,
          allow_create:
            action === "submit" &&
            (explicit === "new" || explicit === undefined),
          ...(action === "submit"
            ? {
                conversation: identity?.conversation,
                sdk_names: [...(await toolCatalog(api)).keys()],
              }
            : {}),
        },
        key,
      );
      const cursorExpired =
        action === "effects" && header.error?.code === "cursor_expired";
      return {
        ...(cursorExpired ? { isError: true } : {}),
        content: [
          { type: "text" as const, text: JSON.stringify(header) },
          ...(first_cell && action === "submit"
            ? [{ type: "text" as const, text: orientation }]
            : []),
          ...sections.map(({ kind, text }: { kind: string; text: string }) => ({
            type: "text" as const,
            text: `${kind}\n${text}`,
          })),
        ],
      };
    } catch (error) {
      return toolFailure(error, session);
    }
  }

  server.registerTool(
    "js_run",
    {
      description:
        'Run a new persistent JavaScript cell with the authenticated lb SDK. Use session:"new" without host identity. wait_s observes for up to 45s (default 1s, 0 returns a ref); timeout_s is a separate cooperative deadline after start. recover_bindings permits replacing uninitialized names from settled failed cells; check prior effects before submitting corrected code. Calls are never replayed.',
      inputSchema: z.strictObject({
        session: z.union([sessionRef, z.literal("new")]).optional(),
        code: z
          .string()
          .min(1)
          .refine((code) => Buffer.byteLength(code) <= 65536),
        label: z.string().max(160).optional(),
        timeout_s: z.number().positive().max(3600).optional(),
        recover_bindings: z.boolean().optional(),
        ...observationOptions,
      }),
    },
    ({
      session,
      code,
      label,
      timeout_s,
      wait_s,
      max_chars,
      recover_bindings,
      seen_loss,
    }) =>
      invoke("submit", session, {
        source: code,
        label,
        timeout_seconds: timeout_s,
        wait_seconds: wait_s,
        max_chars,
        recover_bindings,
        seen_loss,
      }),
  );

  server.registerTool(
    "js_wait",
    {
      description:
        "Observe a retained cell (default latest); use next_since as since for more output. diagnostics:true includes prev for history, latest loss details, source, execution timing and SDK journal. supervisor_restarted means a new runner fenced the old runtime; the cause is unknown. A missing or empty binding list does not prove the heap was empty. cancel requests cooperative cancellation; abandoned code can still run. wait_s is observation only (default 1s, max 45s).",
      inputSchema: z.strictObject({
        session: sessionRef.optional(),
        id: cellRef.optional(),
        since: z
          .number()
          .int()
          .min(0)
          .max(4 * 1024 * 1024)
          .optional(),
        cancel: z.boolean().optional(),
        diagnostics: z.boolean().optional(),
        ...observationOptions,
      }),
    },
    ({
      session,
      id,
      since,
      cancel,
      wait_s,
      max_chars,
      diagnostics,
      seen_loss,
    }) =>
      invoke(cancel ? "cancel" : "observe", session, {
        id,
        since,
        wait_seconds: wait_s,
        max_chars,
        diagnostics,
        seen_loss,
      }),
  );

  server.registerTool(
    "js_effects",
    {
      description:
        "Inspect the durable journal of lb.fetch requests and lb.sh invocations, optionally for one cell. The session defaults to its newest generation; pass generation to inspect an exact one, or use workspace_scope:true without session or generation to discover older generations. Coverage describes the retained scope; raw network and subprocess effects are not tracked. Defaults to unknown or in-flight effects; set all:true for other evidence. Page with next_before as before; cursor_expired includes coverage and restart arguments. An HTTP response or shell exit does not confirm the intended effect. Reconciliation reports use an owned evidence Note ID; inconclusive leaves the effect unresolved. Use dismissed with acknowledge_unknown:true only for an explicit owner decision to dismiss an unknown outcome. A report preserves dispatch evidence and does not retry anything.",
      inputSchema: z
        .strictObject({
          session: sessionRef.optional(),
          generation: z
            .string()
            .regex(/^[a-f0-9]{32}$/)
            .optional(),
          workspace_scope: z.literal(true).optional(),
          id: cellRef.optional(),
          all: z.boolean().optional(),
          before: effectCursor.optional(),
          reconciliation: z
            .union([
              z.strictObject({
                effect: effectRef,
                result: z.enum([
                  "confirmed_effect",
                  "confirmed_no_effect",
                  "inconclusive",
                ]),
                note_id: evidenceNoteId,
              }),
              z.strictObject({
                effect: effectRef,
                result: z.literal("dismissed"),
                acknowledge_unknown: z.literal(true),
              }),
            ])
            .optional(),
        })
        .refine(
          ({ workspace_scope, session, generation }) => {
            return (
              !workspace_scope ||
              (session === undefined && generation === undefined)
            );
          },
          {
            message:
              "workspace_scope cannot be combined with session or generation",
          },
        ),
    },
    ({
      session,
      generation,
      workspace_scope,
      id,
      all,
      before,
      reconciliation,
    }) =>
      invoke("effects", session, {
        generation,
        workspace_scope,
        id,
        all_effects: all,
        before,
        reconciliation,
      }),
  );

  server.registerTool(
    "js_reset",
    {
      description:
        "Discard an interpreter heap or restart the user's Code Mode container, affecting all its sessions and shell executions. Ledger and mounted workspace files survive on the same host; the container writable layer does not.",
      inputSchema: z.strictObject({
        session: sessionRef,
        scope: z.enum(["interpreter", "container"]),
      }),
    },
    ({ session, scope }) => invoke(`reset-${scope}`, session, {}),
  );
}

async function withGranularTools<T>(
  api: LaterBenderApi,
  run: (client: Client) => Promise<T>,
) {
  const server = new McpServer({ name: "lb-sdk", version: "1" });
  registerTools(server, api);
  const client = new Client({ name: "lb-sdk-bridge", version: "1" });
  const [caller, receiver] = InMemoryTransport.createLinkedPair();
  try {
    await server.connect(receiver);
    await client.connect(caller);
    return await run(client);
  } finally {
    await server.close();
    await client.close();
  }
}

let catalog: Promise<Map<string, Tool>> | undefined;
function toolCatalog(api: LaterBenderApi) {
  catalog ??= withGranularTools(api, async (client) => {
    const tools = new Map<string, Tool>();
    let cursor: string | undefined;
    do {
      const page = await client.listTools({ cursor });
      for (const tool of page.tools) tools.set(tool.name, tool);
      cursor = page.nextCursor;
    } while (cursor);
    return tools;
  }).catch((error) => {
    catalog = undefined;
    throw error;
  });
  return catalog;
}

const help = new Map<string, Promise<string>>();
function declaration(tool: Tool) {
  if (!help.has(tool.name)) {
    help.set(
      tool.name,
      (async () => {
        const options = {
          bannerComment: "",
          unreachableDefinitions: false,
          strictIndexSignatures: true,
          ignoreMinAndMaxItems: true,
        };
        const input = await compile(tool.inputSchema, "Args", options);
        const output = tool.outputSchema
          ? await compile(tool.outputSchema, "Result", options)
          : "type Result = unknown; // No authoritative MCP output schema.";
        return `${input}\n${output}\nexport declare function ${tool.name}(args: Args): Promise<Result>;`;
      })(),
    );
  }
  return help.get(tool.name)!;
}

function normalized(result: CallToolResult, readOnly: boolean) {
  const [first, ...rest] = result.content;
  let data: any;
  if (first?.type === "text") {
    try {
      data = JSON.parse(first.text);
    } catch {
      data = first.text;
    }
  }
  if (result.isError) {
    const error = data?.error;
    const invalidInput = /Input validation/i.test(String(data));
    const code =
      error?.code ?? (invalidInput ? "validation_failed" : "tool_failed");
    return {
      no_effects: readOnly || invalidInput,
      error: {
        code,
        message: error?.message ?? String(data ?? "LB operation failed"),
        retryable: readOnly && /unavailable|timeout/.test(code),
      },
    };
  }
  if (rest.some((part) => part.type !== "text")) {
    return {
      value: {
        metadata: data,
        resources: rest.flatMap<Record<string, unknown>>((part) => {
          if (part.type === "resource") return [part.resource];
          if (part.type === "resource_link")
            return [
              {
                uri: part.uri,
                name: part.name,
                mimeType: part.mimeType,
                size: part.size,
              },
            ];
          if (part.type === "image" || part.type === "audio")
            return [{ base64: part.data, mimeType: part.mimeType }];
          return [];
        }),
      },
    };
  }
  return { value: result.structuredContent ?? data ?? null };
}

// MCP annotations are UI hints; several state-changing Workspace tools use
// readOnlyHint. Unclassified operations are conservatively journaled.
function isRead(name: string) {
  return (
    /^(get_|list_|read_|search_)/.test(name) ||
    [
      "capabilities",
      "library_load",
      "library_list",
      "work_context_current",
      "work_context_get",
      "work_context_list",
      "scratchpad_read",
      "execution_current",
      "execution_sessions",
    ].includes(name)
  );
}

export async function sdkRequest(
  api: LaterBenderApi,
  name: string,
  args: Record<string, unknown>,
) {
  const tools = await toolCatalog(api);
  if (name === "$help") {
    const tool = tools.get(String(args.name));
    return tool
      ? {
          value: {
            description: tool.description,
            types: await declaration(tool),
          },
        }
      : {
          error: {
            code: "unknown_tool",
            message: "Unknown LB tool",
            retryable: false,
          },
        };
  }
  if (!tools.has(name))
    return {
      error: {
        code: "unknown_tool",
        message: "Unknown LB tool",
        retryable: false,
      },
    };
  return withGranularTools(api, async (client) =>
    normalized(
      (await client.callTool({ name, arguments: args })) as CallToolResult,
      isRead(name),
    ),
  );
}
