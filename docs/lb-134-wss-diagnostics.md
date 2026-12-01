# LB-134 Stage 2: v1 WSS diagnosis and recovery test

Stage 2 adds diagnostics and a disposable Go Agent ↔ Puma/Rails ↔ PostgreSQL test. The diagnostic upgrade headers are additive: `X-Remote-Agent-Connection-Id` joins the two logs for a socket, and `X-Remote-Agent-Generation` identifies the authenticated session for that socket. An older Rails server may omit them; the agent still connects. Dispatch, ingest, ACK identity, heartbeat policy, timeouts, and bulk transfer are v1.

## Reading the diagnostics

Search for `remote_agent_wss`, then join by `connection_id`. For a result that survives reconnect, follow its execution ref and v1 operation ID across connection IDs. Rails logs JSON after the `remote_agent_wss` prefix; the agent logs structured fields under `transport=remote_agent_wss`. Timings use local monotonic clocks. Compare durations directly; use wall-clock timestamps across machines only with known clock skew.

| Signal | How to interpret it |
| --- | --- |
| `connection_opened` / `connection_closed` | Compare close reason and code with the same connection at the peer. `liveness_age_ms` is the age used by the existing v1 deadline check; a pong can update it even without a nonce match. Rails separately records age since the last matched pong and since a heartbeat committed. The agent records matched-pong age, RTT, read and operation queue depths, and tracked unacknowledged sends. Unknown ages/RTT are `null` on Rails or `-1` on the agent. |
| Rails `operation_offered` → agent `operation_received` | `sent` means the local socket write completed; it does not prove delivery. The agent's dispatcher acceptance can include a duplicate and does not prove a spawn. Rails includes the batch size; the agent includes current queue depth. |
| Agent `result_sent` → Rails `result_received` → `result_ingested` → `ack_sent` → agent `ack_received` | Agent result age starts when the v1 worker cached the result, not at OS exit. Rails ingest duration includes the database path; the status is the reported status, and a duplicate can be accepted without another transition. A successful ACK write does not prove delivery. Agent ACK timing is for the last tracked send with that v1 operation ID; it cannot tell which observation an ACK refers to when the start ID is reused for polling. |
| `slow_frame_send`, Rails `slow_socket_write`, `slow_dispatch_query` | The 250 ms threshold is for logging, not a deadline. Rails frame-send duration includes serialization and mutex wait, while raw socket-write duration starts just before IO. Agent duration covers synchronous `WriteJSON`. Slow-write events appear if the call returns; an indefinitely blocked call may have only the opt-in `result_sending` record before it. |

Set `REMOTE_AGENT_WSS_TRACE=1` on an isolated invocation to include routine running reports, polling, `result_sending`, ping/pong timings, and heartbeat send/commit. Default logs cover connections, execution starts and terminal result traffic, failures, and slow paths. These diagnostics record IDs, allowlisted status, byte counts, timings, and error types; they omit frame bodies, invocation and output bytes, tokens, and exception messages. The connection ID and session generation are diagnostic context, not report identity.

## Reproduce locally

The opt-in [Go integration test](../agent/rails_wss_integration_test.go#L28) requires Go, the backend's locked Ruby bundle, and `initdb`, `postgres`, and `pg_isready` on `PATH`. Run as a non-root user on Linux or macOS with a short `TMPDIR` if needed for Unix socket paths:

```sh
cd agent
go test -race -tags rails_integration -run '^TestRailsWSSRecovery$' -v -count=1 .
```

The test starts its own Unix-socket-only database cluster, loads the Rails test schema, starts Puma on another Unix socket, enrolls a newly built Agent CLI, and runs an execution in a temporary state directory. Its loopback proxy terminates WebSocket connections for deterministic frame drops. All fixtures and processes are disposable; registry credentials, a hosted runner, and an existing Agent installation are unnecessary. The race flag covers the Go test/proxy; the subprocess Agent build is ordinary. The default Go unit suite retains its own race run.

1. The agent starts one command and Rails ACKs a `running` result. The test releases the child, then the proxy drops its terminal reports, pongs and heartbeats on the first connection. It permits the agent's own pings and Rails' replies. Rails still reports `running` without output after the terminal snapshot has left the agent.
2. The real Rails liveness deadline expires and closes the socket without a WebSocket close frame. Both the proxy's upstream Gorilla client and the agent see synthesized code `1006`. The test matches Rails `heartbeat_deadline` and agent `1006` by connection ID and generation, and confirms that the agent had received a matched pong even though Rails saw no liveness response.
3. The second connection delivers the cached terminal result. The proxy drops the ACK after Rails ingests, and breaks the socket. On the third connection the result is replayed and the ACK reaches the agent. The API returns `exited` with exit code 0 and exact stdout/stderr. One spawn marker and one terminal transcript event prove that this schedule neither restarted the command nor duplicated the terminal event. The test checks the correlated diagnostics and that they contain no fixture token or output.

**What this proves:** the existing Rails deadline path is sufficient to produce the abnormal EOF seen by an agent. `1006` is a local indication that no close frame arrived; it is not a reason sent across the socket. The recovery exercised here is the v1 in-memory completion cache from a still-running Agent process.

**What remains unknown:** the test deliberately withholds liveness frames. It does not show why RA-11's liveness traffic stopped, or whether the initiator there was a socket write, server ingest, the intermediary, or another cause. It uses plain WebSockets over loopback and has no TLS/Traefik or slow-socket injection. It does not close the existing old-ACK/new-poll race or test Agent process death. Those remain acceptance cases for the [v2 plan](lb-134-native-execution-protocol.md#acceptance-before-rollout).

## Checkpoint validation and follow-up

- Agent: `go test -race -count=1 ./...`, `go build -o /tmp/opencode/lb-134-stage2-agent ./...`, and `go test -race -tags rails_integration -run '^TestRailsWSSRecovery$' -v -count=2 .` passed with Go 1.25.14 on Linux. Both isolated scenarios correlated generation 1 and recovered the terminal result and lost ACK.
- Rails: `bundle exec rspec spec/integration/remote_agent_contract_spec.rb spec/integration/workspace_execution_observation_spec.rb` passed (30 examples, zero failures), and `bin/rubocop lib/remote_agent_websocket.rb` reported no offenses. Ran with Ruby 4.0.1 and the local Stage 1 scratch test database; the end-to-end harness used its own newly initialized database each run.
- Supervisor direction for the next protocol stage: use the short server-authorized spawn-admission lease with explicit ambiguous outcome, durable report identities and revisions independent of session generation, and drain/canary v2 opt-in while retaining v1. Keep process outcome separate from verified output delivery and align HTTPS transfer scopes with LB-111. Use this harness to extend fault coverage for slow writes/stalled ingest, delayed old ACKs, Agent restart, and HTTPS range recovery when those contracts are implemented.
