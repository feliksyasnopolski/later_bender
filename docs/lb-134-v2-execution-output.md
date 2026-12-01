# LB-134: retained execution output on v2 WSS

This checkpoint restores live and terminal stdout/stderr delivery for the Linux v2 pilot. Execution output uses bounded frames on the existing authenticated agent socket; canonical File ingress and promotion over HTTPS remain LB-111. There is no separate output endpoint, MCP schema change, or new storage service.

## Delivery and recovery

- The agent captures the first **1 MiB per stream**, matching v1's retained cap. It records truncation and capture failure independently of the exit status. Pipe drain has a deadline after the leader exits, so an inherited descriptor cannot keep the execution open indefinitely. Ordinary nonzero exits with cleanly drained pipes can have complete output.
- Rails advertises `output_chunks: true` in v2 `ready`. The agent can send live prefixes after Rails has accepted the `started` report. The output worker syncs live bytes before sending them. Final capture syncs the files and stores their SHA-256 digests in the local journal alongside the terminal report; the report itself keeps its prior shape and identity.
- `output_chunk` carries at most **8 KiB decoded**, with execution/placement/start identity, generation, stream, and byte offset. The JSON/base64 frame stays below the existing 16 KiB WSS ceiling. Rails checks the session and assigned journal, locks the execution, and commits only a contiguous suffix to the existing `stdout_data` or `stderr_data`. It accepts a matching overlap, refuses a conflicting overlap, and does not fill gaps or allow the retained prefix to shrink.
- A post-commit `output_ack` identifies the chunk by execution, stream, offset, and length. It returns the durable prefix length. After a socket or process restart, the first matching chunk lets the agent recover this offset without sending the already committed suffix again. There is at most one outstanding output message per socket, separate from report and admission ACKs. Disk reads and ACK waits run outside the control loop.
- The agent sends `output_end` after Rails has acknowledged the terminal report. For `complete`, Rails requires the terminal manifest's retained length, a successful capture, and a matching full-stream digest. Verified receipts are durable and idempotent. A missing, incomplete, or conflicting spool can settle as `unavailable`; previously received bytes remain readable. The agent retires a stream in its journal only after Rails confirms settlement. No output frame adds or replays an execution transcript event.

**Tradeoff:** bounded chunk appends rewrite the existing PostgreSQL `bytea` prefix. This keeps storage and reads simple at the current 1 MiB cap; it is not intended for unbounded logs. A local disk stall can delay the output worker and its cleanup, but does not block the authenticated socket's control loop while that connection is live. A crash before a finalized capture can leave an unavailable stream with a previously committed prefix. Journals that predate checksums can replay an intact finalized spool using its recorded size and a digest calculated during transfer; this cannot detect corruption predating the upgrade.

## Public compatibility

The existing execution preview and output reads work by execution ref and by workspace plus execution ref for an owner explicitly addressing a **spawn-confirmed** pilot execution. Pilot workspaces remain hidden from discovery. Pilot submission, input, cancellation, and other mutations are not exposed through these reads. A spawn-confirmed unknown process outcome maps to the existing `lost` public state.

The public byte cursor and 16 KiB page size are unchanged. A reader at the committed end of a pending stream receives a resumable cursor even if the process has exited. When verified retained output is consumed, the cursor is `null` and `stream_complete` (or preview `inline_complete`) is true. When an unavailable prefix is exhausted, the cursor is `null` and completion is false. Completion describes the **retained** bytes; the internal v2 manifest records truncation separately. `format=auto` preserves the existing UTF-8/base64 distinction.

The migration only adds stream receipts. Upgrade Rails first; a newer agent does not send output frames to a server that omits `output_chunks`. Older v2 agents can keep reporting normally and transfer their intact output after upgrade. Existing v1 agents and hosted execution paths keep their prior contracts. No production migration, deployment, or installed-agent restart was performed.

## Local acceptance

The [output fault test](../agent/rails_v2_output_integration_test.go) uses a race-instrumented Go agent, two Puma instances, and disposable PostgreSQL. It verifies live binary preview/cursors, a committed chunk with a dropped ACK, terminal observation while output is pending, agent restart, the durable resume offset, exact capped stdout, UTF-8 stderr from a nonzero exit, truncation, and no terminal report retransmission during an output-only recovery. It uses the public Workspace execution routes, including both ref forms.

```sh
cd agent
go test -race -tags rails_integration -run '^TestRails(V2.*|WSSRecovery)$' -v -count=1 .
```

All five tagged scenarios passed. The output scenario reconstructed exactly 1,048,576 bytes of stdout and UTF-8 stderr after 131 bounded output frames. Go race tests and Linux/Windows builds passed. The full Rails suite passed 190 examples using a scratch database, private Redis socket, and `bsdtar`; targeted RuboCop and OpenAPI drift passed. All 67 MCP tests and the MCP build passed.
