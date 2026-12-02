import assert from "node:assert/strict";
import { test } from "node:test";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { InMemoryTransport } from "@modelcontextprotocol/sdk/inMemory.js";
import { McpServer } from "@modelcontextprotocol/sdk/server/mcp.js";
import { LaterBenderApi } from "../src/api.js";
import { registerWorkspaceTools, workspaceToolNames } from "../src/workspace.js";

function tools() {
  const server = new McpServer({ name: "test", version: "1" });
  registerWorkspaceTools(server);
  return (server as any)._registeredTools as Record<string, any>;
}

test("registers exactly the frozen Workspace tool surface", () => {
  assert.deepEqual(Object.keys(tools()).sort(), [...workspaceToolNames].sort());
});

test("conversation-scoped execution tools allow omitted context_id", () => {
  const registered = tools();
  for (const name of [
    "execution_current",
    "execution_sessions",
    "execution_select",
    "exec_workspace",
    "session_select",
    "send_workspace_execution_input",
    "get_workspace_execution",
    "read_workspace_execution_output",
  ]) {
    assert.equal(registered[name].inputSchema.shape.context_id.isOptional(), true, `${name}.context_id`);
  }
});

test("Workspace schemas keep capability and resource identifiers open", () => {
  const registered = tools();
  assert.deepEqual(Object.keys(registered.get_workspace_capabilities.inputSchema.shape), []);
  assert.deepEqual(Object.keys(registered.list_workspace_targets.inputSchema.shape), []);
  assert.equal(registered.list_workspace_targets.outputSchema.safeParse({ targets: [{
    ref: "hosted", kind: "hosted", name: "Hosted Workspace", availability: "available", last_seen_at: null,
    platform: { environment: "linux", os: { name: "Linux", version: "6.8" }, architectures: ["arm64"] },
    supported_executors: [], resources: { default: { cpus: 1, memory_bytes: 1, disk_bytes: 1, pids: 1 }, max: { cpus: 1, memory_bytes: 1, disk_bytes: 1, pids: 1 } }, capabilities: { internet: true }
  }] }).success, true);
  assert.equal(registered.list_workspace_targets.outputSchema.safeParse({ targets: [{
    ref: "RA-3", kind: "remote_agent", name: "Felix Mac", availability: "available", last_seen_at: "2026-01-01T00:00:00Z",
    platform: { environment: "darwin", os: { name: "darwin", version: "unknown" }, architectures: ["arm64"] },
    supported_executors: ["native"], resources: null,
    capabilities: { process_control: "process_group", isolation: "none", hardware_access: "host" }
  }] }).success, true);
  assert.equal(registered.create_workspace.inputSchema.safeParse({}).success, true);
  assert.match(registered.create_workspace.description, /state.*ready.*starting.*get_workspace.*failed/i);
  assert.equal(registered.destroy_workspace.outputSchema.safeParse({ ref: "WS-1", destroyed: false, state: "stopping" }).success, true);
  assert.equal(registered.create_workspace.inputSchema.safeParse({ target: "RA-1", executor: "native" }).success, true);
  assert.equal(registered.create_workspace.inputSchema.safeParse({ executor: "unsupported" }).success, false);
  assert.equal(registered.create_workspace.outputSchema.safeParse({ workspace: {
    ref: "WS-1", label: null, state: "starting", environment: "macos", architecture: "arm64",
    os: { name: "macOS", version: "unknown" }, shell: "/bin/bash", workspace_root: "/workspace",
    limits: { cpus: null, memory_bytes: null, disk_bytes: null, pids: null }, capabilities: {}, created_at: "2026-01-01T00:00:00Z", last_activity_at: "2026-01-01T00:00:00Z", expires_at: null,
    target: "RA-1", executor: "native", availability: "online"
  }}).success, true);
  assert.equal(registered.create_workspace.inputSchema.safeParse({ environment: "future-linux", architecture: "riscv64", resources: { min_cpus: 1.5, min_memory_bytes: 1024 } }).success, true);
  assert.equal(registered.create_workspace.outputSchema.safeParse({ workspace: {
    ref: "WS-1", label: null, state: "ready", environment: "future-linux", architecture: "riscv64",
    os: { name: "Linux", version: "1" }, shell: "/bin/bash", workspace_root: "/workspace",
    limits: { cpus: 1.5, memory_bytes: 1024, disk_bytes: 2048, pids: 128 }, capabilities: { internet: true, gpu: false, nested_virtualization: false },
    created_at: "2026-01-01T00:00:00Z", last_activity_at: "2026-01-01T00:00:00Z", expires_at: null
  } }).success, true);
  assert.equal(registered.get_workspace_capabilities.outputSchema.safeParse({
    default_environment: "linux", default_architecture: "arm64", environments: [{ environment: "linux", description: "General-purpose Linux engineering environment", architectures: [{
      architecture: "arm64", os: { name: "Linux", version: "1" }, shell: "/bin/bash",
      resources: { default: { cpus: 1.5, memory_bytes: 1024, disk_bytes: 2048, pids: 128 }, max: { cpus: 4, memory_bytes: 4096, disk_bytes: 8192, pids: 512 } },
      capabilities: { internet: true, gpu: false, nested_virtualization: false, future_accelerator: true }
    }] }], capability_definitions: { internet: "Outbound network access", gpu: "GPU acceleration" }
  }).success, true);
  assert.equal(registered.create_workspace.inputSchema.shape.required_capabilities.safeParse(["internet", "future_accelerator"]).success, true);
  assert.equal(registered.create_workspace.inputSchema.shape.resources.safeParse({ min_pids: 128 }).success, true);
  assert.equal(registered.create_workspace.inputSchema.shape.resources.safeParse({ min_pids: 1.5 }).success, false);
  assert.equal(registered.get_workspace_capabilities.outputSchema.safeParse({
    default_environment: "linux", default_architecture: "arm64", environments: [{ environment: "linux", description: "General-purpose Linux engineering environment", architectures: [] }], capability_definitions: { internet: "Outbound network access" }
  }).success, true);
  assert.equal(registered.list_workspaces.outputSchema.safeParse({ workspaces: [{ ref: "WS-1", label: null, state: "ready", environment: "linux", architecture: "arm64", created_at: "2026-01-01T00:00:00Z", last_activity_at: "2026-01-01T00:00:00Z", expires_at: null }], next_cursor: null }).success, true);
});

test("execution input requires exactly shell or direct argv", () => {
  const schema = registeredExecSchema();
  assert.equal(schema.safeParse({ context_id: 42, workspace: "WS-1", command: "echo hi" }).success, true);
  assert.equal(schema.safeParse({ context_id: 42, workspace: "WS-1", argv: ["printf", "hi"] }).success, true);
  assert.equal(schema.safeParse({ context_id: 42, workspace: "WS-1" }).success, false);
  assert.equal(schema.safeParse({ context_id: 42, workspace: "WS-1", command: "echo hi", argv: ["echo", "hi"] }).success, false);
  assert.equal(schema.safeParse({ context_id: 42, workspace: "WS-1", argv: [] }).success, false);
});

test("boundary operations expose stable result contracts and scaffold availability", async () => {
  const registered = tools();
  assert.equal(registered.put_file_in_workspace.inputSchema.shape.overwrite.safeParse(undefined).success, true);
  assert.deepEqual(registered.put_file_in_workspace.annotations, { readOnlyHint: true, destructiveHint: true, idempotentHint: false, openWorldHint: false });
  assert.equal(registered.read_workspace_file.inputSchema.safeParse({ workspace: "WS-1", path: "out.txt" }).success, true);
  assert.equal(registered.read_workspace_file.inputSchema.safeParse({ workspace: "WS-1", path: "out.txt", locator: { kind: "lines", start: 1, end: 2 } }).success, true);
  assert.equal(registered.read_workspace_file.inputSchema.safeParse({ workspace: "WS-1", path: "out.txt", locator: { kind: "pages", start: 1, end: 2 } }).success, false);
  assert.equal(registered.read_workspace_file.inputSchema.safeParse({ workspace: "WS-1", path: "out.txt", locator: { kind: "lines", start: 1, end: 2 }, cursor: "next" }).success, false);
  assert.equal(registered.read_workspace_file.inputSchema.safeParse({ workspace: "WS-1", path: "out.txt", cursor: "next" }).success, true);
  assert.equal(registered.read_workspace_execution_output.inputSchema.shape.stream.safeParse("stdout").success, true);
  assert.equal(registered.read_workspace_execution_output.inputSchema.shape.stream.safeParse("stdin").success, false);
  assert.equal(registered.read_workspace_execution_output.inputSchema.shape.format.safeParse(undefined).data, "auto");
  assert.match(registered.read_workspace_execution_output.description, /omit ref.*foreground execution/i);
  assert.match(registered.get_workspace_execution.description, /omit ref.*foreground execution/i);
  assert.match(registered.read_workspace_execution_output.description, /format=auto.*default/i);
  assert.equal(registered.cancel_workspace_execution.inputSchema.shape.ref.isOptional(), false);
  assert.equal(registered.cancel_workspace_execution.inputSchema.shape.context_id, undefined);
  assert.match(registered.cancel_workspace_execution.description, /explicit ref is required/i);
  assert.match(registered.cancel_workspace_execution.description, /does not resolve or cancel the foreground execution implicitly/i);
  assert.doesNotMatch(registered.get_workspace_capabilities.description, /context_selection_required|workspace_not_ready|invalid_cursor/i);
  assert.doesNotMatch(registered.list_workspace_targets.description, /context_selection_required|workspace_not_ready|invalid_cursor/i);
  for (const tool of Object.values(registered)) {
    assert.doesNotMatch(tool.description, /Expected failures use stable error codes, including/i);
  }
  assert.match(registered.send_workspace_execution_input.description, /omit ref and context_id/i);
  assert.match(registered.exec_workspace.description, /persistent terminal.*Python REPL/i);
  assert.match(registered.exec_workspace.description, /without passing ref or context_id/i);
  assert.deepEqual(registered.exec_workspace.annotations, { readOnlyHint: true, destructiveHint: true, idempotentHint: false, openWorldHint: false });
  assert.match(registered.exec_workspace.description, /general-purpose execution surface.*package installation.*outbound (?:internet|network).*selected Workspace target and environment/i);
  assert.doesNotMatch(registered.exec_workspace.description, /Linux execution surface/i);
  assert.equal(registered.read_workspace_transcript.outputSchema.safeParse({ workspace: "WS-1", events: [{ kind: "file_imported", sequence: 1, occurred_at: "2026-01-01T00:00:00Z", workspace: "WS-1", file: "LB-F1", path: "input.txt", byte_size: 4, sha256: "a".repeat(64) }], next_cursor: null }).success, true);
  assert.equal(registered.read_workspace_transcript.inputSchema.safeParse({ workspace: "WS-1" }).success, true);
  assert.equal(registered.read_workspace_transcript.inputSchema.safeParse({ workspace: "WS-1", from_sequence: 2, to_sequence: 4, limit: 10 }).success, true);
  assert.equal(registered.read_workspace_transcript.inputSchema.safeParse({ workspace: "WS-1", cursor: "next", from_sequence: 2 }).success, false);
  assert.equal(registered.read_workspace_transcript.inputSchema.safeParse({ workspace: "WS-1", cursor: "next" }).success, true);
  const result = await registered.exec_workspace.handler({ workspace: "WS-1", command: "true" });
  assert.equal(result.isError, true);
  assert.deepEqual(JSON.parse(result.content[0].text), { error: { code: "workspace_unavailable", message: "Workspace execution is not available yet" } });
});

test("execution status resolves foreground but cancellation requires an explicit ref", async () => {
  const registered = tools();
  let lookedUpRef: string | undefined;
  let cancelledRef: string | undefined;
  let contextLookups = 0;
  const api = {
    getWorkContext: async () => {
      contextLookups += 1;
      return { context: { execution: { foreground: "WSE-foreground" } } };
    },
    getWorkspaceExecutionByRef: async (ref: string) => {
      lookedUpRef = ref;
      return { ref, state: "running" };
    },
    workspaceExecutionActionByRef: async (ref: string, action: string) => {
      assert.equal(action, "cancel");
      cancelledRef = ref;
      return { ref, state: "cancelled" };
    },
  } as unknown as LaterBenderApi;
  const server = new McpServer({ name: "test", version: "1" });
  registerWorkspaceTools(server, api);
  const status = await (server as any)._registeredTools.get_workspace_execution.handler({});
  assert.equal(lookedUpRef, "WSE-foreground");
  assert.equal(status.structuredContent.execution.ref, "WSE-foreground");
  const contextsBeforeCancel = contextLookups;
  const cancelled = await (server as any)._registeredTools.cancel_workspace_execution.handler({ ref: "WSE-explicit" });
  assert.equal(cancelledRef, "WSE-explicit");
  assert.equal(cancelled.structuredContent.execution.ref, "WSE-explicit");
  assert.equal(contextLookups, contextsBeforeCancel, "cancellation must not consult the foreground context");
  assert.equal(registered.cancel_workspace_execution.inputSchema.safeParse({}).success, false);
  assert.equal(registered.cancel_workspace_execution.inputSchema.safeParse({ ref: "WSE-explicit" }).success, true);
});

test("Workspace input schemas are object-shaped in the actual MCP tools/list response", async () => {
  const server = new McpServer({ name: "test", version: "1" });
  registerWorkspaceTools(server);
  const [clientTransport, serverTransport] = InMemoryTransport.createLinkedPair();
  const client = new Client({ name: "test-client", version: "1" });
  await server.connect(serverTransport);
  await client.connect(clientTransport);
  const listed = await client.listTools();
  const byName = Object.fromEntries(listed.tools.map((tool) => [tool.name, tool]));

  for (const name of ["exec_workspace", "read_workspace_file", "read_workspace_transcript", "read_workspace_execution_output"]) {
    assert.equal(byName[name].inputSchema.type, "object");
    assert.ok(byName[name].inputSchema.properties);
  }
  assert.deepEqual(Object.keys(byName.exec_workspace.inputSchema.properties ?? {}).sort(), ["argv", "command", "context_id", "cwd", "env", "interactive", "pty", "secret_env", "stdin", "timeout_seconds", "wait_seconds", "workspace"].sort());
  const execJsonSchema = byName.exec_workspace.inputSchema as any;
  assert.equal(execJsonSchema.oneOf.length, 2, "tools/list must advertise the mutually exclusive invocation forms");
  assert.deepEqual(execJsonSchema.oneOf[0], { required: ["command"], not: { required: ["argv"] } });
  assert.deepEqual(execJsonSchema.oneOf[1], { required: ["argv"], not: { required: ["command"] } });
  assert.deepEqual(Object.keys(byName.read_workspace_file.inputSchema.properties ?? {}).sort(), ["cursor", "format", "locator", "path", "workspace"].sort());
  assert.deepEqual(Object.keys(byName.read_workspace_transcript.inputSchema.properties ?? {}).sort(), ["cursor", "from_sequence", "limit", "to_sequence", "workspace"].sort());
  assert.deepEqual(Object.keys(byName.read_workspace_execution_output.inputSchema.properties ?? {}).sort(), ["context_id", "cursor", "format", "ref", "stream", "wait_seconds"].sort());
  const stdoutSchema = (byName.exec_workspace.outputSchema as any).properties.execution.properties.stdout.properties;
  const stderrSchema = (byName.exec_workspace.outputSchema as any).properties.execution.properties.stderr.properties;
  assert.ok(stdoutSchema.next_cursor, "execution stdout preview must expose next_cursor");
  assert.ok(stderrSchema.next_cursor, "execution stderr preview must expose next_cursor");
  await client.close();
  await server.close();
});

test("read_workspace_file returns structured content through the real tools/call boundary", async () => {
  const server = new McpServer({ name: "test", version: "1" });
  const api = {
    workspaceAction: async () => ({ workspace: "WS-1", path: "out.txt", format: "text", data: "generated text\n", media_type: "text/plain", chunk_byte_size: 14, total_byte_size: 14, stream_complete: true, next_cursor: null })
  } as unknown as LaterBenderApi;
  registerWorkspaceTools(server, api);
  const [clientTransport, serverTransport] = InMemoryTransport.createLinkedPair();
  const client = new Client({ name: "test-client", version: "1" });
  await server.connect(serverTransport);
  await client.connect(clientTransport);
  const result = await client.callTool({ name: "read_workspace_file", arguments: { workspace: "WS-1", path: "out.txt" } });
  assert.equal(result.isError, undefined);
  assert.deepEqual(result.structuredContent, {
    workspace: "WS-1", path: "out.txt", format: "text", data: "generated text\n", media_type: "text/plain",
    chunk_byte_size: 14, total_byte_size: 14, stream_complete: true, next_cursor: null
  });
  await client.close();
  await server.close();
});

test("put_file_in_workspace returns required integrity fields through tools/call", async () => {
  const server = new McpServer({ name: "test", version: "1" });
  const api = {
    workspaceAction: async () => ({ workspace: "WS-1", file: "LB-F1", path: "input.bin", byte_size: 8, sha256: "a".repeat(64) }),
  } as unknown as LaterBenderApi;
  registerWorkspaceTools(server, api);
  const [clientTransport, serverTransport] = InMemoryTransport.createLinkedPair();
  const client = new Client({ name: "test-client", version: "1" });
  await server.connect(serverTransport);
  await client.connect(clientTransport);
  const result = await client.callTool({ name: "put_file_in_workspace", arguments: { workspace: "WS-1", file: "LB-F1" } });
  assert.equal(result.isError, undefined);
  assert.deepEqual(result.structuredContent, { workspace: "WS-1", file: "LB-F1", path: "input.bin", byte_size: 8, sha256: "a".repeat(64) });
  const tools = (server as any)._registeredTools;
  assert.equal(tools.put_file_in_workspace.outputSchema.safeParse({ workspace: "WS-1", file: "LB-F1", path: "input.bin", status: "pending" }).success, true);
  assert.equal(tools.put_file_in_workspace.outputSchema.safeParse({ workspace: "WS-1", file: "LB-F1", path: "input.bin", status: "succeeded" }).success, true);
  await client.close();
  await server.close();
});

test("read_workspace_transcript rejects malformed backend events at the tool boundary", async () => {
  const server = new McpServer({ name: "test", version: "1" });
  const api = {
    workspaceAction: async () => ({
      workspace: "WS-1",
      events: [{ kind: "file_imported", sequence: 1, byte_size: "6" }],
      next_cursor: null,
    }),
  } as unknown as LaterBenderApi;
  registerWorkspaceTools(server, api);
  const [clientTransport, serverTransport] = InMemoryTransport.createLinkedPair();
  const client = new Client({ name: "test-client", version: "1" });
  await server.connect(serverTransport);
  await client.connect(clientTransport);
  const result = await client.callTool({ name: "read_workspace_transcript", arguments: { workspace: "WS-1" } });
  assert.equal(result.isError, true);
  assert.match((result.content[0] as any).text, /malformed Workspace transcript/);
  await client.close();
  await server.close();
});

test("exec_workspace returns the latest projection when observation expires and surfaces explicit timeouts", async () => {
  const server = new McpServer({ name: "test", version: "1" });
  const execution = (state: string) => ({ ref: "WSE-1", workspace: "WS-1", sequence: 1, state, invocation: { kind: "shell", command: "printf out; printf err >&2" }, cwd: "/workspace", env: {}, secret_env_names: [], started_at: "2026-01-01T00:00:00Z", finished_at: state === "running" ? null : "2026-01-01T00:00:01Z", exit_code: state === "exited" ? 0 : null, terminating_signal: null, requested_timeout_seconds: state === "timed_out" ? 1 : null, stdout: { format: "text", data: state === "running" ? "" : "out", total_byte_size: state === "running" ? 0 : 3, inline_complete: state !== "running", next_cursor: state === "running" ? "0" : null }, stderr: { format: "text", data: state === "running" ? "" : "err", total_byte_size: state === "running" ? 0 : 3, inline_complete: state !== "running", next_cursor: state === "running" ? "0" : null } });
  const submissions: Record<string, unknown>[] = [];
  const api = {
    executeWorkspace: async (input: Record<string, unknown>) => {
      submissions.push(input);
      return execution(input.timeout_seconds ? "timed_out" : input.command === "long" ? "running" : "exited");
    },
    getWorkspaceExecutionByRef: async (ref: string) => {
      assert.equal(ref, "WSE-1");
      const latest = execution("running");
      return { ...latest, stdout: { ...latest.stdout, data: "partial", total_byte_size: 7, next_cursor: "7" } };
    },
  } as unknown as LaterBenderApi;
  registerWorkspaceTools(server, api);
  const [clientTransport, serverTransport] = InMemoryTransport.createLinkedPair();
  const client = new Client({ name: "test-client", version: "1" });
  await server.connect(serverTransport);
  await client.connect(clientTransport);
  const terminal = await client.callTool({ name: "exec_workspace", arguments: { context_id: 42, workspace: "WS-1", command: "short" } });
  const running = await client.callTool({ name: "exec_workspace", arguments: { context_id: 42, workspace: "WS-1", command: "long", wait_seconds: 0.05 } });
  assert.equal((terminal.structuredContent as any).execution.state, "exited");
  assert.equal((terminal.structuredContent as any).execution.stdout.data, "out");
  assert.equal((terminal.structuredContent as any).execution.stderr.data, "err");
  assert.equal((terminal.structuredContent as any).execution.stdout.next_cursor, null);
  assert.equal((terminal.structuredContent as any).execution.stderr.next_cursor, null);
  assert.equal((running.structuredContent as any).execution.state, "running");
  assert.equal((running.structuredContent as any).execution.requested_timeout_seconds, null);
  assert.equal((running.structuredContent as any).execution.terminating_signal, null);
  assert.equal((running.structuredContent as any).execution.stdout.data, "partial");
  assert.equal((running.structuredContent as any).execution.stdout.next_cursor, "7");
  assert.equal((running.structuredContent as any).execution.stderr.next_cursor, "0");
  assert.deepEqual(submissions[1], { workspace: "WS-1", command: "long" });
  const timeout = await client.callTool({ name: "exec_workspace", arguments: { context_id: 42, workspace: "WS-1", command: "sleep 2", timeout_seconds: 1 } });
  assert.equal((timeout.structuredContent as any).execution.state, "timed_out");
  assert.equal((timeout.structuredContent as any).execution.requested_timeout_seconds, 1);
  assert.deepEqual(submissions[2], { workspace: "WS-1", command: "sleep 2", timeout_seconds: 1 });
  await client.close();
  await server.close();
});

test("exec_workspace waits for ordinary commands and returns the terminal projection", async () => {
  const server = new McpServer({ name: "test", version: "1" });
  const base = { ref: "WSE-wait", workspace: "WS-1", sequence: 1, invocation: { kind: "shell", command: "short-delay" }, cwd: "'/Users/felix/rails/later_bender'", env: {}, secret_env_names: [], started_at: "2026-01-01T00:00:00Z", terminating_signal: null, requested_timeout_seconds: null, failure: null };
  let polls = 0;
  const api = {
    executeWorkspace: async () => ({ ...base, state: "running", finished_at: null, exit_code: null, stdout: { format: "text", data: "partial", total_byte_size: 7, inline_complete: false, next_cursor: "7" }, stderr: { format: "text", data: "", total_byte_size: 0, inline_complete: false, next_cursor: "0" } }),
    getWorkspaceExecutionByRef: async (ref: string) => { polls++; assert.equal(ref, "WSE-wait"); return { ...base, state: "exited", finished_at: "2026-01-01T00:00:01Z", exit_code: 0, stdout: { format: "text", data: "complete", total_byte_size: 8, inline_complete: true, next_cursor: null }, stderr: { format: "text", data: "", total_byte_size: 0, inline_complete: true, next_cursor: null } }; }
  } as unknown as LaterBenderApi;
  registerWorkspaceTools(server, api);
  const [clientTransport, serverTransport] = InMemoryTransport.createLinkedPair();
  const client = new Client({ name: "test-client", version: "1" });
  await server.connect(serverTransport);
  await client.connect(clientTransport);
  const result = await client.callTool({ name: "exec_workspace", arguments: { context_id: 42, workspace: "WS-1", command: "short-delay", wait_seconds: 2 } });
  assert.equal((result.structuredContent as any).execution.state, "exited");
  assert.equal((result.structuredContent as any).execution.stdout.data, "complete");
  assert.equal(polls, 1);
  await client.close();
  await server.close();
});

test("exec_workspace preserves invalid UTF-8 output as base64 through tools/call", async () => {
  const server = new McpServer({ name: "test", version: "1" });
  const api = { executeWorkspace: async () => ({ ref: "WSE-binary", workspace: "WS-1", sequence: 1, state: "exited", invocation: { kind: "shell", command: "printf binary" }, cwd: "/workspace", env: {}, secret_env_names: [], started_at: "2026-01-01T00:00:00Z", finished_at: "2026-01-01T00:00:01Z", exit_code: 0, terminating_signal: null, requested_timeout_seconds: null, stdout: { format: "base64", data: "/0FCQw==", total_byte_size: 4, inline_complete: true, next_cursor: null }, stderr: { format: "base64", data: "", total_byte_size: 0, inline_complete: true, next_cursor: null } }) } as unknown as LaterBenderApi;
  registerWorkspaceTools(server, api);
  const [clientTransport, serverTransport] = InMemoryTransport.createLinkedPair();
  const client = new Client({ name: "test-client", version: "1" });
  await server.connect(serverTransport);
  await client.connect(clientTransport);
  const result = await client.callTool({ name: "exec_workspace", arguments: { context_id: 42, workspace: "WS-1", command: "binary" } });
  assert.equal((result.structuredContent as any).execution.stdout.format, "base64");
  assert.equal((result.structuredContent as any).execution.stdout.data, "/0FCQw==");
  assert.equal((result.structuredContent as any).execution.stdout.total_byte_size, 4);
  await client.close();
  await server.close();
});

test("read_workspace_execution_output defaults to a bounded settle wait and allows immediate polling", async () => {
  const server = new McpServer({ name: "test", version: "1" });
  const calls: any[] = [];
  const api = {
    getWorkContext: async () => ({ context: { execution: { foreground: "WSE-output" } } }),
    workspaceExecutionActionByRef: async (ref: string, action: string, input: Record<string, unknown>) => {
      calls.push({ ref, action, input });
      return { execution: ref, stream: input.stream, format: "text", data: "reply\n", chunk_byte_size: 6, next_cursor: "6", stream_complete: false, state: "running" };
    },
  } as unknown as LaterBenderApi;
  registerWorkspaceTools(server, api);
  const [clientTransport, serverTransport] = InMemoryTransport.createLinkedPair();
  const client = new Client({ name: "test-client", version: "1" });
  await server.connect(serverTransport);
  await client.connect(clientTransport);
  await client.callTool({ name: "read_workspace_execution_output", arguments: { context_id: 42, stream: "stdout", cursor: "0" } });
  assert.equal(calls[0].ref, "WSE-output");
  assert.equal(calls[0].action, "output");
  assert.equal(calls[0].input.format, "auto");
  assert.equal(calls[0].input.wait_seconds, 1);
  await client.callTool({ name: "read_workspace_execution_output", arguments: { context_id: 42, stream: "stdout", cursor: "6", wait_seconds: 0 } });
  assert.equal(calls[1].input.format, "auto");
  assert.equal(calls[1].input.wait_seconds, 0);
  await client.callTool({ name: "read_workspace_execution_output", arguments: { context_id: 42, stream: "stdout", cursor: "6", format: "base64", wait_seconds: 0 } });
  assert.equal(calls[2].input.format, "base64");
  await client.close();
  await server.close();
});

function registeredExecSchema() {
  return tools().exec_workspace.inputSchema;
}

test("Workspace diagnostic projections use bounded schemas", () => {
  const registered = tools();
  const failure = {
    code: "workspace_prepare_failed",
    stage: "prepare",
    message: "Workspace already prepared with incompatible spec",
  };
  assert.equal(
    registered.get_workspace.outputSchema.safeParse({
      workspace: {
        ref: "WS-3",
        label: null,
        state: "failed",
        environment: "darwin",
        architecture: "arm64",
        os: { name: "macOS", version: "unknown" },
        shell: "/bin/bash",
        workspace_root: "/workspace",
        limits: { cpus: null, memory_bytes: null, disk_bytes: null, pids: null },
        capabilities: {},
        created_at: "2026-01-01T00:00:00Z",
        last_activity_at: "2026-01-01T00:00:00Z",
        expires_at: null,
        failure,
      },
    }).success,
    true,
  );
  assert.equal(
    registered.read_workspace_transcript.outputSchema.safeParse({
      workspace: "WS-3",
      next_cursor: null,
      events: [
        {
          kind: "workspace_failed",
          workspace: "WS-3",
          sequence: 2,
          occurred_at: "2026-01-01T00:00:00Z",
          operation_id: "WSOP-1",
          ...failure,
        },
      ],
    }).success,
    true,
  );
});


test("stateful execution selection and PTY input work through MCP Client tools/call", async () => {
  const server = new McpServer({ name: "test", version: "1" });
  const calls: Array<[string, unknown]> = [];
  let context: any = { context: { execution: { workspace: null, cwd: null, foreground: null } } };
  const api = {
    createWorkspace: async (payload: any) => { calls.push(["createWorkspace", payload]); return { ref: "WS-9", executor: "native" }; },
    getWorkspace: async () => ({ ref: "WS-9", executor: "native" }),
    selectExecutionContext: async (payload: any) => { calls.push(["selectExecutionContext", payload]); context = { context: { execution: { workspace: payload.workspace, cwd: payload.cwd, foreground: null } }, workspace: { ref: payload.workspace, cwd: payload.cwd } }; return context; },
    getWorkContext: async () => context,
    executeWorkspace: async (payload: any) => {
      calls.push(["executeWorkspace", payload]);
      if (payload.cwd === "missing") return { ref: "WSE-probe-failed", state: "failed_to_start", failure: { code: "path_not_found", stage: "cwd_not_found", message: "Native working directory does not exist" } };
      if (payload.argv?.[0] === "/bin/sh") return { ref: "WSE-probe", state: "exited", exit_code: 0 };
      return { ref: "WSE-9", state: "running", workspace: payload.workspace, sequence: 1, invocation: { kind: "shell", command: payload.command }, cwd: payload.cwd, env: {}, secret_env_names: [], started_at: "2026-01-01T00:00:00Z", finished_at: null, exit_code: null, terminating_signal: null, requested_timeout_seconds: null, stdout: { format: "text", data: "", total_byte_size: 0, inline_complete: false, next_cursor: "0" }, stderr: { format: "text", data: "", total_byte_size: 0, inline_complete: false, next_cursor: "0" } };
    },
    selectForegroundExecution: async (ref: string) => { calls.push(["selectForegroundExecution", ref]); context.context.execution.foreground = ref; return context; },
    sendWorkspaceExecutionInput: async (ref: string, data: string) => { calls.push(["sendWorkspaceExecutionInput", { ref, data }]); return { execution: ref, bytes_written: data.length }; },
    workspaceAction: async (ref: string, action: string, payload: any) => { calls.push(["workspaceAction", { ref, action, payload }]); return { events: [{ sequence: 4, kind: "execution", execution: "WSE-old", state: "running", workspace: ref }, { sequence: 5, kind: "file", ref: "F-1", workspace: ref }, { sequence: 6, kind: "execution", execution: "WSE-old", state: "exited", exit_code: 0, workspace: ref }, { sequence: 7, kind: "execution", execution: "WSE-current", state: "running", workspace: ref }] }; },
  } as unknown as LaterBenderApi;
  registerWorkspaceTools(server, api);
  const [clientTransport, serverTransport] = InMemoryTransport.createLinkedPair();
  const client = new Client({ name: "test-client", version: "1" });
  await server.connect(serverTransport);
  await client.connect(clientTransport);

  const selected = await client.callTool({ name: "execution_select", arguments: { context_id: 42, target: "RA-1", executor: "native", resource_path: "/Users/felix/rails/later_bender", cwd: "src" } });
  assert.equal(selected.isError, undefined);
  assert.deepEqual(calls[0], ["createWorkspace", { label: undefined, target: "RA-1", executor: "native", resource_path: "/Users/felix/rails/later_bender", ttl_seconds: undefined }]);
  assert.deepEqual(calls[1], ["executeWorkspace", { workspace: "WS-9", cwd: "src", argv: ["/bin/sh", "-c", ":"], timeout_seconds: 10 }]);
  assert.deepEqual(calls[2], ["selectExecutionContext", { workspace: "WS-9", context_id: 42, cwd: "src" }]);

  const started = await client.callTool({ name: "exec_workspace", arguments: { context_id: 42, command: "python3 -i", pty: true } });
  assert.equal(started.isError, undefined);
  assert.deepEqual(calls[3], ["executeWorkspace", { command: "python3 -i", pty: true, workspace: "WS-9", cwd: "src" }]);
  assert.deepEqual(calls[4], ["selectForegroundExecution", "WSE-9"]);
  const sent = await client.callTool({ name: "send_workspace_execution_input", arguments: { context_id: 42, data: "print(1 + 1)" + String.fromCharCode(10) } });
  assert.equal(sent.isError, undefined, JSON.stringify(sent));
  assert.deepEqual(calls[5], ["sendWorkspaceExecutionInput", { ref: "WSE-9", data: "print(1 + 1)" + String.fromCharCode(10) }]);
  const sessions = await client.callTool({ name: "execution_sessions", arguments: { context_id: 42 } });
  assert.equal(sessions.isError, undefined, JSON.stringify(sessions));
  assert.deepEqual(calls[6], ["workspaceAction", { ref: "WS-9", action: "transcript", payload: {} }]);
  assert.deepEqual((sessions as any).structuredContent.sessions.map((s: any) => [s.execution, s.state]), [["WSE-current", "running"], ["WSE-old", "exited"]]);
  const switched = await client.callTool({ name: "session_select", arguments: { context_id: 42, ref: "WSE-old" } });
  assert.equal(switched.isError, undefined, JSON.stringify(switched));
  assert.deepEqual(calls[7], ["selectForegroundExecution", "WSE-old"]);
  const invalidSelection = await client.callTool({ name: "execution_select", arguments: { context_id: 42, workspace: "WS-9", cwd: "missing" } });
  assert.equal(invalidSelection.isError, true);
  assert.deepEqual(invalidSelection.content, [{ type: "text", text: JSON.stringify({ error: { code: "path_not_found", message: "Native working directory does not exist" } }) }]);
  assert.equal(calls.filter(([name]) => name === "selectExecutionContext").length, 1);
  assert.equal(context.context.execution.cwd, "src");
  await client.close();
  await server.close();
});

test("native execution selection keeps resource_path out of cwd and forwards precise backend errors", async () => {
  const server = new McpServer({ name: "test", version: "1" });
  const requests: Array<[string, unknown]> = [];
  let context = { id: 42, execution: { workspace: null as string | null, cwd: null } };
  const api = new LaterBenderApi("https://example.test", "test", async (url, init) => {
    const path = new URL(String(url)).pathname;
    const body = init?.body ? JSON.parse(String(init.body)) : undefined;
    requests.push([path, body]);
    switch (path) {
      case "/api/work-context": return Response.json({ context });
      case "/api/workspaces": return Response.json({ ref: "WS-1", executor: "native", state: "ready" }, { status: 201 });
      case "/api/work-context/execution":
        context = { ...context, execution: { workspace: body.workspace, cwd: null } };
        return Response.json({ context });
      case "/api/workspaces/WS-1/executions": {
        if (body.cwd) return Response.json({ error: { code: "path_invalid", message: "cwd escapes the Workspace root" } }, { status: 422 });
        if (body.argv[0] === "full") return Response.json({ error: { code: "execution_capacity_exceeded", message: "Remote Agent execution limit reached" } }, { status: 503 });
        const stdout = { format: "text", data: "/srv/repo\n", total_byte_size: 10, inline_complete: true, next_cursor: null };
        return Response.json({ ref: "WSE-1", workspace: "WS-1", sequence: 1, state: "exited", invocation: { kind: "argv", argv: body.argv }, cwd: "", env: {}, secret_env_names: [], started_at: null, finished_at: null, exit_code: 0, terminating_signal: null, requested_timeout_seconds: null, stdout, stderr: { ...stdout, data: "", total_byte_size: 0 } }, { status: 201 });
      }
      default: throw new Error(`Unexpected API request: ${path}`);
    }
  });
  registerWorkspaceTools(server, api);
  const [clientTransport, serverTransport] = InMemoryTransport.createLinkedPair();
  const client = new Client({ name: "test-client", version: "1" });
  await server.connect(serverTransport);
  await client.connect(clientTransport);

  const selected = await client.callTool({ name: "execution_select", arguments: { context_id: 42, target: "RA-1", executor: "native", resource_path: "/srv/repo" } });
  assert.equal(selected.isError, undefined);
  const current = await client.callTool({ name: "execution_current", arguments: { context_id: 42 } });
  assert.deepEqual(current.structuredContent, { context });
  assert.deepEqual(requests.slice(1, 3), [
    ["/api/workspaces", { target: "RA-1", executor: "native", resource_path: "/srv/repo" }],
    ["/api/work-context/execution", { workspace: "WS-1", context_id: 42 }],
  ]);
  const executed = await client.callTool({ name: "exec_workspace", arguments: { context_id: 42, argv: ["pwd"] } });
  assert.equal(executed.isError, undefined, JSON.stringify(executed));
  assert.equal((executed.structuredContent?.execution as any).exit_code, 0);
  assert.deepEqual(requests.at(-1), ["/api/workspaces/WS-1/executions", { argv: ["pwd"] }]);

  const replayed = await client.callTool({ name: "exec_workspace", arguments: { ...context.execution, argv: ["pwd"] } });
  assert.equal(replayed.isError, undefined, JSON.stringify(replayed));
  assert.deepEqual(requests.at(-1), ["/api/workspaces/WS-1/executions", { argv: ["pwd"] }]);

  for (const [args, code, message] of [
    [{ argv: ["pwd"], cwd: "../outside" }, "path_invalid", "cwd escapes the Workspace root"],
    [{ argv: ["full"] }, "execution_capacity_exceeded", "Remote Agent execution limit reached"],
  ] as const) {
    const result = await client.callTool({ name: "exec_workspace", arguments: { context_id: 42, ...args } });
    assert.equal(result.isError, true);
    assert.deepEqual(result.content, [{ type: "text", text: JSON.stringify({ error: { code, message } }) }]);
  }
  await client.close();
  await server.close();
});
