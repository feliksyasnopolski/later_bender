# Remote Agent runtime

Linux and macOS agents enroll once and authenticate with their Ed25519 key.
Each authentication allocates a Rails session generation. An agent is online
after it attaches its persistent journal to that generation over
`/api/remote-agent/stream`. The WebSocket subprotocol is
`later-bender-agent-runtime`; there is one supported frame format.

Rails and PostgreSQL are authoritative for Workspace placement and execution
state. The Workspace API allocates an execution as `queued` with no start
timestamp. Rails offers it to the placement's journal. The agent persists the
claim and can spawn only after Rails grants it within the original admission
window. The agent records spawn intent before calling the OS and never retries
an ambiguous spawn. On reconnect, the original journal replays unacknowledged
revisions. Rails accepts exact duplicates and commits receipts, projection, and
execution transcript events together. A lost outcome does not prove that the
process stopped.

The agent supervises concurrent commands, with shell or argv invocation,
timeout and cancellation, and interactive pipe or PTY input. An input operation
is sent once and only an acknowledged write reports bytes. Output is bounded
to 1 MiB per stream; WSS delivers replayable byte chunks and end receipts. The
agent retains journal evidence on disk. A native command runs with the agent OS
user's authority. Process-group supervision cannot guarantee control of every
descendant, and native execution is not a sandbox.

The same socket carries Workspace preparation, durable cleanup, File offers
and receipts, and signed update targets. Workspace Files use scoped HTTPS for
the bytes, with integrity checks for import and promotion. Credentials and
execution secret environment values use the authenticated HTTPS credential
endpoint; only binding references or environment names appear in normal state.
Explicit `resource_path` selects a host directory for execution. The agent
does not own that directory: File operations remain rooted in the managed
Workspace directory, and cleanup does not traverse the selected host path.
With no explicit `cwd`, native execution starts in the bound directory or,
if unbound, the execution user's HOME. A work context represents this default
as `cwd: null`; clients can pass `null` or omit `cwd` when they execute. Explicit relative
paths (including the `/workspace` alias) still resolve from the managed root
or the bound resource root. Other absolute paths are accepted when there is
a resource binding.

Upgrade Rails before updating agents that report the more specific `cwd_*`
startup failures. Rails continues to accept `invalid_cwd` from older agents.

Destroy stops new work and returns `202 Accepted` while Rails awaits evidence
from the owning journal. A repeated request confirms cleanup once committed.
If the journal is missing or process stop cannot be proven, cleanup stays pending.

## Local integration checks

Use Go, the bundled Rails gems, and local PostgreSQL executables (`initdb`,
`postgres`, and `pg_isready`). From `agent/`:

```sh
go test -race ./...
go test -race -tags rails_integration -run '^TestRails' -count=1 -v .
```

The integration tests launch disposable agents, Puma processes, and PostgreSQL
clusters. They exercise fault schedules for admission, report and output replay,
interactive input, cleanup, HTTPS File transfer, and signed update activation.
