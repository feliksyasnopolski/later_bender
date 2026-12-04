# Later Bender Workspace runner

This is the privileged host-side service for LB-80. It is intentionally not a
Rails or Kubernetes workload. Rails calls it over a narrow authenticated HTTP
API; only this process invokes Docker and owns `/var/lib/later-bender/workspaces`.

Run locally:

```sh
WORKSPACE_RUNNER_TOKEN=... python3 runner/server.py
```

The production Workspace image is built from `workspace.Dockerfile` as an
ordinary Ubuntu 24.04 ARM64 developer workstation. It contains the broad
shell/repository, network, archive, build/debug, Python/Ruby/Node, database
client, data/text, and document/media tool baseline used by normal engineering
work. The image build runs `workspace-image-smoke.sh`, which checks command
availability and basic representative invocations, including the `fd` alias
for Ubuntu's `fdfind` package.

Build and exercise it locally with:

```sh
docker build --platform linux/arm64 -f runner/workspace.Dockerfile -t later-bender-workspace:local runner
docker run --rm --platform linux/arm64 later-bender-workspace:local bash -lc 'git --version && curl -fsSI https://example.com'
```

Required production settings are `WORKSPACE_STORAGE`, `WORKSPACE_IMAGE`,
`WORKSPACE_RUNNER_TOKEN`, `WORKSPACE_RUNNER_HOST`, and
`WORKSPACE_RUNNER_PORT`. The service persists its metadata in SQLite and its
stdout/stderr byte streams in runner-owned files, so a process restart does not
turn a still-running Docker execution into a false terminal state.

The runner creates a dedicated IPv4 bridge and installs host-side `DOCKER-USER`
and bridge-input rules. Workspaces can reach public IPv4 destinations, while
host, Docker, Kubernetes, database, Elasticsearch, link-local, reserved,
private, and other-Workspace destinations are denied. IPv6 is disabled inside
the container, so it cannot bypass the IPv4 policy. The policy is installed by
`network-policy.sh` before the service starts.

Workspaces receive a bounded TTL (one day by default, at most seven days).
The runner reaper removes expired containers and metadata, and the Rails
`workspaces:reap` task removes expired canonical Workspace records. Disk is
currently a soft limit; a hard quota is intentionally not added until it can
be done without disproportionate machinery.

## Code Mode (LB-138)

Build the derivative image from a built Workspace image. On a local amd64
Docker host a Node 22+ Debian image also works for the runner acceptance tests:

```sh
docker build -f runner/code-mode.Dockerfile \
  --build-arg WORKSPACE_BASE_IMAGE=later-bender-workspace:local \
  -t later-bender-code-mode:local runner
npm --prefix runner/code_mode ci
npm --prefix runner/code_mode test
LB_CODE_MODE_TEST_IMAGE=later-bender-code-mode:local python3 -m unittest discover -s runner
```

For local acceptance, set `WORKSPACE_CODE_MODE_IMAGE` on the runner and the
same private `LB_CODE_MODE_BRIDGE_KEY` on MCP, Rails and the runner. Set
`LB_CODE_MODE_MCP_URL` on the runner to the host-reachable MCP base URL (without
`/mcp`) for SDK callbacks. Keep the bridge endpoints private and use TLS if a
connection leaves the trusted transport. The runner also needs its existing
`WORKSPACE_RUNNER_TOKEN` authentication. Neither key nor the submitting user's
bearer is passed to the container; the bearer stays in runner memory for the
cell and is verified on each SDK call. Configure comma-separated approved
OAuth client IDs in `LB_CODE_MODE_ANTHROPIC_CLIENT_IDS` and/or
`LB_CODE_MODE_OPENAI_CLIENT_IDS` on MCP to enable each host's session metadata.
Applications outside those lists, including legacy API tokens, use explicit
`session:"new"` and reuse the returned session. Session refs are user-scoped,
not credentials. All ordinary Workspace tools remain usable for the managed
Workspace without implicitly selecting it. Non-interactive Workspace shell
cancellation remains unavailable there because the legacy fallback signals
the whole container.

```js
// js_run({session:"new", code: `
const projectPage = await lb.list_projects({limit: 5});
lb.progress("Read projects");
projectPage
// `})
```

`js_wait` defaults to the latest cell in its session. Use its `id` for a stable
reference. New submissions include `prev` when there is a predecessor; on
`js_wait`, request `diagnostics:true` and follow `prev` to inspect earlier
retained cells. Diagnostics includes the latest loss, source preview, committed
phase timestamps, latest worker message time when available, and recent SDK
journal entries. Feed `next_since` back as
`since` to page committed output. The cursor counts Unicode code points in the
concatenated section bodies: logs
in append order, followed by any rendered value. `value (text)` is raw text;
`value (help)` is raw usage and TypeScript. `value (JSON)` holds structured data;
concatenate its segments before parsing. Empty strings have
`outcome.value.presentation:"text"` with no value body. JS strings with lone
surrogates use JSON escaping so the text transport preserves them. Previously
retained cells keep their original JSON rendering and offsets. `more`
means more output is already available. A running cell can append output after
`more:false`. The text-only response starts with a JSON header. The top-level
`status` is authoritative; common responses omit a duplicate `outcome.status`.
`max_chars`
bounds section bodies (default 4,000, max 16,384), plus a bounded header and
section count. Output above the per-cell spill cap is explicitly discarded.

All LB tools and helpers use the `lb` prefix. `lb.help()` lists operations,
helpers, and injected globals: `lb`, `LbError`, `console` (`log`, `error`,
`warn`), `require`, `Buffer`, `URL`, `URLSearchParams`, `AbortController`,
`AbortSignal`, `setTimeout`/`clearTimeout`, `setInterval`/`clearInterval`,
`setImmediate`/`clearImmediate`, and `queueMicrotask`. Standard JavaScript
built-ins are also available. `await lb.help("sh")`
documents the shell helper. `await lb.help("get_task")` returns the tool
description and TypeScript declarations from MCP's input and output schemas.
Both return JavaScript objects with `description` and `types`; returning that
object directly from a cell renders the documentation as text. Operations with
no output schema have `unknown` output, and open
portions of existing schemas stay open. Methods use the same argument objects,
business rules and responses as granular tools, with the MCP envelope removed.
Use `for await (const page of lb.paginate(lb.list_tasks, { project }))` to
consume cursor-based pages, or
`for await (const task of lb.paginate.items(lb.list_tasks, { project }, "tasks"))`
to consume the array items. `lb.sh(command, {capture:true})` streams stdout and
stderr as usual and also returns UTF-8 prefixes (up to 16 KiB per stream) in
`stdout` and `stderr`, with per-stream truncation flags. `LbError` has `code`,
`message` and `retryable`;
retryable is a hint, never a replay instruction. Await SDK calls in the cell
that initiated them. A pending call handle rejects if that cell settles, and
the underlying operation may still have an effect. SDK arguments/replies are
capped at 96 KiB / 2 MiB. For larger embedded Files prefer bounded reads or an
authorized resource link. Hosted file operations refuse symlinks in paths
resolved by the host. Hosted environment credentials containing newlines must
use file bindings; public execution environment values are passed to Docker
without changing the host CLI environment.

### Semantics and recovery

- Cells are strict JavaScript with native lexical declarations. They publish
  live bindings to later cells via accessors; a declaration after an `await`
  is in the temporal dead zone until it executes. Assignments from later cells
  update mutable bindings; redeclarations and collisions with runtime globals
  are rejected. Blocks and loop `let` declarations stay local. The final
  expression is the result (including promise settlement); statements without
  a final expression return `undefined`. Use `require` or dynamic `import`.
  A failing cell can leave declarations uninitialized. After checking for prior
  effects, submit corrected code with `recover_bindings:true` and redeclare
  only the uninitialized names you want to recover. For example, after
  `const sh1 = await sh("true")` fails, submit `const sh1 = await lb.sh("true")`
  with that option. It only permits replacement of names from settled failed
  cells that still throw on read. Later global lookups see the replacement;
  escaped closures that captured the original lexical declaration keep it and
  will still hit the TDZ. Active reservations and initialized names are never
  replaced. A compile error publishes no bindings. Recovery does not undo
  effects or automatically rerun source.
  Cell starts are ordered; async continuations can interleave. The native Node
  REPL probe exposed a post-`await` `let` as `undefined` while suspended. Hoisting
  into a shared object also loses that distinction. Acorn finds declarations
  and the last expression; V8 still evaluates the declarations in their own
  lexical scope.
- The supervisor and SQLite ledger run on the runner host. `accepted` and source
  commit before `dispatched`; `dispatched` commits before send. The worker must
  request a start grant; the host commits `started` before granting it. Revocation
  wins if it commits first. Cells are never automatically replayed. After
  fencing a failed runtime, unresolved accepted cells are
  `lost, ran:false`; unresolved dispatched or started cells are
  `lost, ran:"unknown"`. `started` means permission was committed, so a crash
  immediately after that commit is still ambiguous.
- `wait_s` on `js_run` and `js_wait` only observes for 0–45 seconds (default 1s).
  `timeout_s` sets a separate cooperative cell deadline after start. Provisioning,
  locking and transport overhead are outside the observation window. Client and
  ingress timeouts are separate; use short waits and poll `js_wait` if a client
  cuts off a long observation. Check the ledger after losing a response before
  retrying a submission. The two-second queued indicator
  is a start-ack threshold. The worker emits a heartbeat when its event loop
  can run. Deadlines and cancel requests signal the cell cooperatively.
  `cancelling` and `abandoned` are nonterminal; a cell that later settles reports
  its actual result. The
  `deadline_exceeded` flag is based on the supervisor's deadline and recorded
  timing; a synchronous cell can still finish with `ok` after its deadline.
  Heartbeats and start acknowledgments do not measure event-loop blocked time.
  `lb.signal`, `lb.sh`, `lb.fetch`, `lb.progress` and the SDK use per-cell
  async context. Cancellation signals the tracked shell child without killing
  the interpreter. Raw Node effects, grandchildren, and detached callbacks
  may outlive the cell; no claim is made that cancellation undoes effects.
  The host also gates SDK dispatch against the durable cell. It journals
  operation name and an argument digest before dispatch, and result identifiers
  or a reported error before delivering the result. Unresolved calls are shown
  when present; use `js_wait({diagnostics:true})` to see recent resolved calls
  as well. An in-flight operation can commit even if the cell is cancelled or
  the callback is lost. No call is
  automatically retried; with a lost `session:"new"` response, even its generated
  session ref may be unknown to a client without authenticated host identity.
- Use `js_effects({session, id?})` to recover unknown or in-flight `lb.sh` and
  `lb.fetch` effects in the current session generation, including earlier
  interpreter epochs. Use `workspace_scope:true` to find evidence from
  reclaimed generations, or `session` and `generation` for an exact origin.
  Pass `all:true` for other evidence and reuse the query with
  `before:next_before` for the next page (six entries per page). An expired
  cursor returns `cursor_expired`, coverage and restart arguments. Retained
  legacy effect-ID anchors are accepted; a missing legacy ID cannot be
  authenticated as an expired cursor.
- Even an empty effects response includes scope and coverage. `tracked_since`
  is the first cell admitted under this retention protocol. Older retained
  journal records can still appear. `retained_from` is the earliest remaining
  ordinary cell in scope; it does not rule out holes or older detached effects.
  The pruning count measures ordinary cells, not effects. Upgraded scopes
  conservatively report possible pruning and an unknown count for earlier
  history. Each effect reports origin and source/log availability;
  `epoch_live` describes the worker currently known to the supervisor, not
  whether child or external activity stopped. Correlation is marked propagated
  only for a matching outgoing transport header.
- If you verified an unknown outcome externally, submit
  `reconciliation:{effect, result, note_id}` with an owned evidence Note.
  `inconclusive` keeps the effect unresolved. Use
  `reconciliation:{effect, result:"dismissed", acknowledge_unknown:true}`
  only for an explicit owner decision to dismiss an unknown. The attributed
  disposition is separate from the runner's transport evidence and dismissal
  makes no claim about the outcome. A final disposition is idempotent and
  removes the effect from the default view; use `all:true` to see the retained
  evidence. This tool neither starts a container nor retries work.
- For an instrumented call, the runner commits intent and then commits
  dispatch authorization before releasing the worker to call Bash or native
  fetch. No committed authorization means the call could not dispatch.
  Authorization alone leaves the outcome unknown: the worker might never
  have seen the grant, or might already have made the call. A shell spawn or
  an HTTP transport send-attempt event is recorded as **attempted**, not proof
  of delivery. The worker waits for the runner to commit an observation before
  returning its result or error to JavaScript. Proven local failures and
  attributable DNS failures before send are `not_dispatched`; timeouts, resets
  and aborts after dispatch can be `unknown`. A response records HTTP headers
  and status evidence, not successful body consumption. HTTP responses and
  shell exits do not prove the intended remote effect. A fetch can follow
  redirects under normal Fetch rules; its journal counts observed attempts and
  records the last observed HTTP status, not a separate effect ID per hop.
  Custom dispatchers may provide less transport evidence. The journal never
  automatically replays ambiguous work.
- The shell command invocation was journaled; effects performed by the command
  were not. Bash sees the cell ID as `LB_EXEC_ID` and the separate effect ID as
  `LB_EFFECT_ID`. These cross into the child process, not into external services
  unless the command deliberately propagates them. Shell output keeps its usual
  capture and cell log limits; the retained log records can be tied to the
  shell effect. Raw Node calls and transitive command effects are outside the
  journal. This protocol guards the built-ins in ordinary use; Code Mode is
  not a security boundary against cell code that tampers with its own process.
- No HTTP header is added by default. For a supporting target, use
  `lb.fetch(url, {...init, redirect:"error", lbEffect:{correlation:"request-id"}})`
  to send the effect ID as `X-Request-ID`. Use `correlation:"idempotency-key"`
  only when the target documents `Idempotency-Key` behavior. The caller must
  opt in, prevent automatic redirects for the tagged request (`"error"` or
  `"manual"`), and leave the chosen header unset. The journal distinguishes a
  configured strategy from a matching header observed at the transport send
  boundary. Neither proves the service honors the header. Each invocation gets
  a fresh effect ID; calling the helper again with automatic correlation is
  not an idempotent retry of the previous invocation. Optionally set
  `lbEffect.responseIdHeader` to `"x-resource-id"` or `"x-request-id"` to
  retain a nonsecret numeric or UUID response identifier from that header.
- The effect ledger records redacted Bash argv, coarse cwd, and keyed command,
  directory and selected environment fingerprints. For fetch, it records the
  HTTP method class, redacted URL scheme, and a keyed request-shape fingerprint
  (endpoint without userinfo/query/fragment, method class, body presence).
  These fingerprints help compare intent; they cannot prove identical payloads
  or reconstruct a command or URL. Raw headers, bodies, arbitrary shell text,
  URL hosts/paths and exception text are excluded from the effect ledger. The
  existing cell source, result and logs retain their usual behavior. Compact
  unresolved evidence survives cell, log and session reclamation. Legitimate
  observations received after cell eviction are marked `late_after_eviction`.
  Detached evidence that settles can be pruned on the next cell admission.
  Keep evidence you need long term in canonical state. Workspace destruction
  removes the journal; an intact runner disk is required for rehydration.
- The 129th admitted effect request in a cell receives
  `effect_capacity_exceeded` (`scope:"cell"`, `dispatched:false`). New effects
  are also refused with `effect_quota_exceeded` at 256 protected records per
  generation or 1,024 per Workspace. The runner persists `effects_refused`
  in the retained cell header even if JavaScript catches the error. Refusals
  occur before dispatch and create no effect row. Reads and dispositions do
  not require new slots. Existing evidence is migrated in place and may exceed
  the logical quota; no such evidence is evicted to admit new work. The quotas
  are logical record counts, not host-wide disk reservations. A failed ledger
  write fences the worker; a failure after grant leaves the outcome unknown.
  Upgrade the runner and Code Mode image together for effect protocol 2. Allow
  disk space for SQLite's migration transaction and keep the migrated ledger
  on a runner that understands detached evidence; older runners prune it.
- Completed values and the last-known binding manifest commit in the same
  SQLite transaction. Plain JSON data and an explicit `undefined` marker are
  supported. Cycles, BigInt, Map/Set, Buffer, class instances, accessors and
  oversized results report `value.persisted:false` without changing `ok`.
  The manifest estimates only primitive sizes; it never restores the heap.
- SQLite uses `synchronous=FULL`. Log spill files are fsynced before their
  durable byte cursor commits; uncommitted tails are inaccessible. Both live
  under host `WORKSPACE_STORAGE` outside the Docker mounts. The cell history
  and committed output are available through `js_wait`; there is no `/lb/exec`
  mount or filesystem index of sessions. User files in
  `/workspace/shared` and session working directories in `/workspace/work`
  use the existing host bind mount. They survive container replacement on
  the same storage. File flush behavior is up to the writing program; loss of
  the runner disk or filesystem is outside this guarantee. No heap snapshot
  or exactly-once external side effects are offered.
- The Workspace has no idle timeout. The profile caps it at 1.5 CPUs, 1 GiB
  and 128 PIDs, or the runner's ordinary limit if lower. It admits eight live
  interpreters with up to four started and 16 unresolved cells each, plus
  dormant session history (32 total session identities). Interpreter reset
  releases a live slot; oldest dormant identities can be reclaimed under
  pressure. At admission old finished cells are pruned (64 per Workspace and
  up to 16 prior finished cells in the submitted session); the latest retained
  cell per session is preserved. Unresolved cells are never evicted to free
  capacity. Each source is capped at 64 KiB, raw logs at 1 MiB and serialized
  values at 256 KiB. Journal entries share the cell retention window. User
  files are outside ledger retention, within the runner's existing soft disk
  limit. A container reset/replacement affects every conversation and ordinary
  shell execution there and can discard the writable layer. A supervisor
  restart fences its old container on first use. `supervisor_restarted` records
  this fence by a new supervisor; it does not identify a redeploy, crash, or
  other restart cause. A previously fenced epoch with no admitted cell has no
  new interpreter loss to report. Reset's `affected` lists newly closed epochs;
  its top-level `loss` can still describe the requested session's earlier loss.
  A loss reports the ended epoch and any recorded
  bindings (up to 32). An absent binding list in the compact notice or an empty
  list in diagnostics means no checkpointed bindings were recorded;
  it does not prove the heap was empty or that no work ran.
  After receiving a notice, echo `loss.marker` as `seen_loss` in subsequent
  `js_run` or `js_wait` calls for that session to hide that specific notice.
  The marker only affects the response to that request. Omitting it, passing an
  older marker, or asking for `js_wait({diagnostics:true})` shows the latest
  loss again, including when inspecting an older cell. Losing a response or
  acknowledging the notice in one client cannot hide it from another client.
  Conversations have separate processes, but share the same user's OS and
  filesystem authority. This is not a security boundary between conversations.

The effect grant protocol requires a matching runner and Code Mode image.
The new runner refuses to start cells on workers that do not advertise the
protocol. Existing retained cells remain readable and have no retroactive
effect entries.
