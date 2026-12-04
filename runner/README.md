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

## Code Mode prototype (LB-137)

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

Set `WORKSPACE_CODE_MODE_IMAGE` on a **local** runner to enable the prototype.
From a local Rails console, `WorkspaceCodeMode.new(user: user)` accepts `call`
with internal actions such as `call("submit", { session: "alpha", source:
"let x = await Promise.resolve(6); x * 7", wait_seconds: 1 })`. Use `observe`
with the session and cell `id` (omit the ID for latest), `cancel` for a
cooperative request, and `log` with a byte `offset` for base64 chunks of the
stored JSONL stream. `reset-interpreter` takes a session; `reset-container`
affects all its sessions. The service uses the selected user, not an owner from
the cell payload. The resulting Workspace can be inspected and used through
ordinary Workspace operations without changing the selected development
Workspace. Ordinary non-interactive shell cancellation is unavailable on the
managed Workspace because the legacy fallback signals the whole container.

### Semantics and recovery

- Cells are strict JavaScript with native lexical declarations. They publish
  live bindings to later cells via accessors; a declaration after an `await`
  is in the temporal dead zone until it executes. Assignments from later cells
  update mutable bindings; redeclarations and collisions with runtime globals
  are rejected. Blocks and loop `let` declarations stay local. The final
  expression is the result (including promise settlement); statements without
  a final expression return `undefined`. Use `require` or dynamic `import`.
  A failing cell can leave some of its declarations uninitialized until reset.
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
- Waiting only observes. The two-second queued indicator is a start-ack
  threshold, not an execution deadline or a heartbeat. Deadlines and cancel
  requests signal the cell cooperatively. `cancelling` and `abandoned` are
  nonterminal; a cell that later settles reports its actual result. The
  prototype `lb.signal`, `lb.sh`, `lb.fetch`, and `lb.progress` use per-cell
  async context. Cancellation signals the tracked shell child without killing
  the interpreter. Raw Node effects, grandchildren, and detached callbacks
  may outlive the cell; no claim is made that cancellation undoes effects.
- Completed values and the last-known binding manifest commit in the same
  SQLite transaction. Plain JSON data and an explicit `undefined` marker are
  supported. Cycles, BigInt, Map/Set, Buffer, class instances, accessors and
  oversized results report `value.persisted:false` without changing `ok`.
  The manifest estimates only primitive sizes; it never restores the heap.
- SQLite uses `synchronous=FULL`. Log spill files are fsynced before their
  durable byte cursor commits; uncommitted tails are inaccessible. Both live
  under host `WORKSPACE_STORAGE` outside the Docker mounts. User files in
  `/workspace/shared` and session working directories in `/workspace/work`
  use the existing host bind mount. They survive container replacement on
  the same storage. File flush behavior is up to the writing program; loss of
  the runner disk or filesystem is outside this guarantee. No heap snapshot
  or exactly-once external side effects are offered.
- The Workspace has no idle timeout. The profile caps it at 1.5 CPUs, 1 GiB
  and 128 PIDs, or the runner's ordinary limit if lower. It admits eight
  conversations, each with up to 16 started cells and 64 unresolved cells.
  A container reset/replacement affects
  every conversation there; a supervisor restart fences its old container on
  first use. Both report the last known binding manifest and increment epochs.
  Conversations have separate processes, but share the same user's OS and
  filesystem authority. This is not a security boundary between conversations.

LB-138 owns trusted session resolution, public MCP tools, the authenticated LB
SDK and mutation journaling, retention and session management, and final
response/observation limits. Output and return values have per-cell caps;
total ledger retention and host disk quota remain prototype limitations.
