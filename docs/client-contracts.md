# Client contract entry points

This is a map to executable contracts, not a second API specification. For
product semantics and representative workflows, see the
[product guide](product-guide.md). Deployment remains documented only in
[`../OPERATIONS.md`](../OPERATIONS.md).

## Browser / JSON API

- Routes: [`../backend/config/routes.rb`](../backend/config/routes.rb).
- Contract rules and generated spec workflow:
  [`../backend/API.md`](../backend/API.md).
- Versioned OpenAPI document: [`../backend/openapi/v1.yaml`](../backend/openapi/v1.yaml).
- Request/contract examples: `backend/spec/integration/`.

The authenticated Rails API is canonical. It scopes resources to the current
user and deliberately avoids disclosing whether a foreign resource exists.
Bearer auth accepts local API tokens and accessible OAuth access tokens.
OpenAPI describes request/response shapes; request specs and controllers remain
authoritative for ownership, cursor binding, transactional relationship
replacement, File safety, and conflict behavior.

## MCP

The TypeScript adapter is in `mcp/src/`. `server.ts` configures the
Streamable HTTP MCP server; `api.ts` is its Rails client; `tools.ts`,
`workspace.ts`, and `code-mode.ts` register tools and strict schemas. Tests in
`mcp/test/` cover adapter, auth, libraries, Code Mode, and Workspace behavior.
MCP tool names and Zod input/output schemas—not Rails internals—are the model
contract. Use the advertised tool surface for current schema.

Useful native workflow names include `memory.search`, `tasks.manage`,
`notes.manage`, `files.manage`, `work-contexts`, `execution`,
`execution.sessions`, `workspace.lifecycle`, and `workspace.artifacts`.
`capabilities({detail:"workflow"})` returns usage sequences;
`capabilities({detail:"schema"})` returns current input schemas. Saved
workflows are user-owned and revisioned.

## Code Mode and JavaScript library

The Code Mode tool definitions and lifecycle contract are in
`mcp/src/code-mode.ts`; runner behavior is in `runner/code_mode_runtime.py` and
`runner/code_mode_effects.py`. Its durable journal covers built-in `lb.fetch`
and `lb.sh` calls only, not arbitrary network/subprocess activity. It is an
effect-dispatch record, not external outcome verification. See the Code Mode
section of the [product guide](product-guide.md) for limitations.

The standard `lb` JavaScript library source is `mcp/libraries/lb.js`; the
packaged Rails copy lives at `backend/config/standard_library/lb.js`. The MCP
library test checks they remain identical. `library_load` returns saved source
and revisions; `library_save` accepts `expected_revision` to prevent stale
updates.

## Workspace and Remote Agent

Workspace MCP schemas and workflows live in `mcp/src/workspace.ts`; canonical
state and HTTP endpoints are in the Rails routes/controllers and Workspace
models. The hosted runner is implemented in `runner/`. The native Go Agent and
protocol details are in `agent/` and [`remote-agent-runtime.md`](remote-agent-runtime.md).
The model-facing contract is provider-neutral, but actual capabilities differ
by target: native remote currently lacks canonical File ingress/promotion and
Credential delivery. Neither hosted containers nor native agents should be
described as hardened sandboxes.

## Authentication and secrets

The frontend authenticates through the API and stores only client auth state;
backend authorization scopes every durable resource to its owner. MCP uses
authorized bearer credentials when calling Rails. Credential list/get
projections expose metadata, never secret values. Bindings deliver secrets to
selected execution environments; this does not protect a secret from a process
that was intentionally given it.
