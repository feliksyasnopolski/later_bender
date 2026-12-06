# Later Bender product guide

Later Bender is a durable working-state service shared by a human browser UI
and model clients. Rails/PostgreSQL owns durable product state. The browser,
JSON API, and MCP adapter are clients of that same state; none is a separate
memory store. This guide describes current implementation. Deployment details
belong in [`../OPERATIONS.md`](../OPERATIONS.md).

## The product objects

All durable records are scoped to a User; authorization failures do not reveal
whether another user's resource exists. A Project is a user-owned scope for
Tasks and canonical Files. Tasks belong to Projects, not directly to Users.
Notes belong to a User and may be global (`project: null`) or scoped to one of
that User's Projects. Credentials, Workspaces, Remote Agents, work contexts,
model workflows, and model libraries are also user-scoped.

| Object | Current meaning and relationships |
| --- | --- |
| Project | Lightweight scope with stable slug and shorthand. Tasks and Files belong to it; Notes may optionally belong to it. |
| Task | Actionable work in a Project. Status is `backlog`, `ready`, `doing`, `done`, or `dropped`; priority is `low`, `normal`, or `high`. It can relate to Notes and Files and cite exact File evidence. |
| Note | Mutable, non-actionable semantic context, global or project-scoped. It can relate to Tasks and Files and cite exact File evidence. |
| File | Canonical immutable bytes in a Project, with mutable metadata/relationships and derived readable representations. A File can relate to Tasks and Notes. |
| Citation | Exact pointer from a Task or Note into a File representation, using line or page coordinates. A generic relationship only says that a File is relevant; it is not evidence for a particular claim. |
| Credential | Encrypted secret plus safe metadata and binding configuration. Its value is never returned by ordinary API/MCP projections. |
| Workspace | Transient execution environment with durable identity/lifecycle, executions, events, and transcript records. Its filesystem is not canonical File storage. |
| Remote Agent | User-owned enrollment identity and execution target. Rails remains authority for Workspace and execution identity/lifecycle. |
| Work context | Temporary working state for a model actor, optionally attached to a Task and selected Workspace execution. Its scratchpad is not a durable Note. |
| Model workflow / library | User-owned saved workflow instructions or JavaScript library source, with revisions/history. These are configuration for clients, not canonical project evidence. |

Stable public identities include project slugs, Task refs such as `LB-12`,
File refs such as `LB-F4`, Credential refs (`CRED-2`), Workspace refs
(`WS-3`), Execution refs, and Remote Agent refs (`RA-1`). Note and work-context
tools currently use numeric IDs. Do not treat internal Rails IDs as a general
client contract. Browse operations are paginated; MCP cursor values are opaque
and must be passed back unchanged.

### Files and evidence

File bytes and their integrity identity are immutable. Filename, tags, and
relationships can be maintained separately. Readable representations are
derived; use `get_file` to discover them and bounded `read_file` requests to
read lines or PDF pages. Search snippets help locate evidence but are not
canonical state. Archives remain one File until explicit extraction creates a
standalone File; listing and reading entries do not implicitly ingest every
member. File creation accepts an attached artifact or a public HTTP(S) URL
fetched by the backend with network-safety controls.

Example citation shape, as used in task/note mutation inputs:

```json
{
  "file": "LB-F4",
  "representation": "markdown",
  "locator": { "kind": "lines", "start": 12, "end": 20 }
}
```

Supported citation locator kinds are `lines` and `pages`, each with positive
`start` and `end`. Task/Note to File relationships and citations are separate
associations.

## Client surfaces and model workflow

The Rails JSON API is the browser-facing authenticated `/api` contract. Its
routes and generated OpenAPI artifact are in [`../backend/config/routes.rb`](../backend/config/routes.rb),
[`../backend/API.md`](../backend/API.md), and
[`../backend/openapi/v1.yaml`](../backend/openapi/v1.yaml). The TypeScript MCP
adapter in `mcp/src/` exposes strict Zod-validated model tools and forwards
operations to Rails; it is not a second database. MCP schemas and descriptions
in [`../mcp/src/tools.ts`](../mcp/src/tools.ts) and
[`../mcp/src/workspace.ts`](../mcp/src/workspace.ts) are the executable tool
contract. Authentication is bearer-token based (local API tokens or accessible
OAuth tokens); ownership is always enforced server-side.

Typical recall and evidence sequence:

```text
search_memory({query, scope:"all", limit:8})
  -> get_task({ref}) / get_note({id}) / get_file({ref})
  -> read_file({ref, representation, locator:{kind:"lines",start,end}})
  -> explicit update_task or update_note with relationships/citations
```

Search spans Tasks, Notes, and Files and returns compact typed results. Fetch
the canonical object before acting on a snippet. Task and File relationships
are replaced by supplied arrays (`[]` clears); omitted arrays preserve state.
Note body maintenance also supports targeted atomic `edit_note` operations.

### Work contexts, workflows, libraries, and Code Mode

MCP advertises native workflows through `capabilities`; saved model workflows
can be read, revised with `expected_revision`, and deleted. A model library is
JavaScript source with revisions and syntax validation. `library_load({name:"lb"})`
loads the standard convenience SDK. Its source is maintained at
[`../mcp/libraries/lb.js`](../mcp/libraries/lb.js) and its byte-identical Rails
packaged copy is `backend/config/standard_library/lb.js`.

Work contexts are actor-scoped temporary organization: inspect the current
context, start/select one, attach an existing Task, use its scratchpad and
execution selection, then finish it. They do not replace Tasks or Notes.
Persistent interactive sessions require a selected context; ordinary
one-off Workspace execution does not necessarily require one.

Code Mode (`js_run`, `js_wait`, `js_effects`, `js_reset`) evaluates JavaScript
in a persistent interpreter with the authenticated `lb` SDK. A session can
retain bindings between cells, but this is runtime state, not durable memory;
save important results in canonical objects or Files. `js_run` starts a cell
and supports separate observation (`wait_s`) and cooperative deadline
(`timeout_s`). Calls are not replayed. Cancellation is cooperative and
abandoned code can continue running; interpreter/container loss can discard
bindings. Use `js_wait` for cell output and diagnostics, and honor loss details
before proceeding.

`js_effects` inspects the durable effect journal for built-in `lb.fetch` and
`lb.sh` calls. It records dispatch evidence, not proof that the intended
external effect occurred. The journal allows 128 effects per cell; further
attempts are refused before dispatch. Raw network requests and subprocesses
that bypass those helpers are not tracked. Unknown or in-flight outcomes should
be reconciled from independent evidence, not retried blindly. Reconciliation
can cite an owned evidence Note; it does not replay the effect. `js_reset` can
discard an interpreter heap or restart the user's Code Mode container; a
container reset affects all that user's sessions and shell executions, while
the ledger and mounted workspace files survive on the same host.

## Execution and trust boundaries

The model-facing Workspace tools discover capabilities and eligible targets,
create/inspect Workspaces, execute commands, observe output, send input,
cancel, transfer files where supported, promote artifacts/transcripts, and
destroy Workspaces. Execution supports command strings or argv, cwd/env/stdin,
bounded fast paths, and long-running sessions with incremental output. A
selected work context can bind a Workspace/execution for resumable work.

The provider-neutral Workspace contract can place work on a hosted container
or a user's Remote Agent. Hosted containers have operational isolation and
network controls, but are not hardened sandboxes. Native Remote Agent commands
run with the OS authority of the Agent process and are not sandboxes. Treat
target choice and command execution as model-facing capabilities; the human UI
administers Remote Agent enrollment/identity/status but does not place
Workspaces.

Hosted Workspaces support explicit canonical File ingress and artifact or
transcript promotion. Remote native Workspaces currently share lifecycle and
execution operations, but do not implement canonical File ingress/promotion or
Credential delivery. Credential bindings are snapshotted for a Workspace's
lifetime; a process given a secret can use or reveal it. Secret handling
prevents ordinary projection/transcript leakage, not disclosure by a workload
intentionally granted access.

The Remote Agent is a Go runtime with a retained Ed25519 identity, one-use
enrollment, authenticated outbound WSS, and reconciliation against Rails state
after reconnect. WSS transports operations but is not canonical truth. See the
[runtime protocol guide](remote-agent-runtime.md) for verified protocol detail.

## Browser UI and current limits

The authenticated Vue/Vite frontend has routes for Tasks, Search, Notes, Files,
Workspaces, Credentials, and Remote Agents (`frontend/src/router.js`). Browser
reads and mutations use the JSON API; SSE carries invalidation hints so the UI
can refetch canonical state. The interface provides durable-state management
and Remote Agent administration, not human Workspace placement.

The product does not currently provide organization/RBAC sharing, a hardened
universal sandbox, complete remote File/Credential transfer, or a scheduler/
failover platform. Search indexes and live invalidation are derived/disposable;
canonical PostgreSQL state and File bytes are authoritative. Web browsing,
YouTube ingestion, and templated orientation are not shipped product features.
Do not present them as current capabilities.

## Source map

- Rails domain, ownership, and routes: `backend/app/models/`, `backend/app/controllers/`, `backend/config/routes.rb`, `backend/db/schema.rb`.
- JSON API contract: `backend/API.md`, `backend/openapi/v1.yaml`, `backend/spec/integration/`.
- MCP tools and Code Mode: `mcp/src/tools.ts`, `mcp/src/workspace.ts`, `mcp/src/code-mode.ts`, `mcp/libraries/lb.js`.
- Code Mode runtime and effect journal: `runner/code_mode_runtime.py`, `runner/code_mode_effects.py`, `runner/code_mode/`.
- Browser navigation: `frontend/src/router.js`, `frontend/src/views/`.
- Native Remote Agent: `agent/`, `docs/remote-agent-runtime.md`.
- Hosted Workspace runner: `runner/`; operational boundaries and deployment: `OPERATIONS.md`.
