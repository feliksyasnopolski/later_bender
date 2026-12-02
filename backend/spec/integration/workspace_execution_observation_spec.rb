require "rails_helper"

RSpec.describe "Workspace execution observation", type: :request do
  before do
    @user = User.create!(username: "workspace-observer", password: "password123")
    _token, @raw_token = ApiToken.issue!(user: @user, name: "workspace test")
    @runner_workspace = {
      "ref" => "WSR-test", "runner_handle" => "WSR-test", "state" => "ready", "environment" => "linux",
      "architecture" => "arm64", "os" => { "name" => "Linux", "version" => "test" }, "shell" => "/bin/bash",
      "workspace_root" => "/workspace", "limits" => { "cpus" => 2, "memory_bytes" => 1024, "disk_bytes" => 2048, "pids" => 32 },
      "capabilities" => { "internet" => true }, "created_at" => "2026-01-01T00:00:00Z", "last_activity_at" => "2026-01-01T00:00:00Z", "expires_at" => "2026-01-02T00:00:00Z"
    }
  end

  def stub_runner(terminal_state: "exited", output_by_stream: nil)
    allow_any_instance_of(WorkspaceRunnerClient).to receive(:request) do |_, method, path, payload = nil|
      case [ method, path ]
      when [ :post, "/workspaces" ] then @runner_workspace
      when [ :post, "/workspaces/WSR-test/executions" ] then execution_result(state: "running")
      when [ :get, "/executions/WSE-test" ] then execution_result(state: terminal_state)
      when [ :post, "/executions/WSE-test/output" ]
        output_by_stream ? output_by_stream.fetch(payload.fetch("stream")).call(payload) : { "format" => "text", "data" => "out", "chunk_byte_size" => 3, "total_byte_size" => 3, "next_cursor" => nil, "stream_complete" => true }
      when [ :post, "/executions/WSE-test/input" ] then { "execution" => "WSE-test", "bytes_written" => 2 }
      else raise "unexpected runner request #{method} #{path}"
      end
    end
  end


  def cursor_output(bytes, payload)
    offset = payload["cursor"].present? ? Integer(payload.fetch("cursor")) : 0
    chunk = bytes.byteslice(offset, 16 * 1024) || "".b
    requested_format = payload["format"] || "auto"
    format = requested_format == "auto" ? (chunk.dup.force_encoding(Encoding::UTF_8).valid_encoding? ? "text" : "base64") : requested_format
    complete = offset + chunk.bytesize >= bytes.bytesize
    data = format == "base64" ? Base64.strict_encode64(chunk) : chunk.force_encoding(Encoding::UTF_8).to_s
    { "format" => format, "data" => data, "chunk_byte_size" => chunk.bytesize, "total_byte_size" => bytes.bytesize, "next_cursor" => complete ? nil : (offset + chunk.bytesize).to_s, "stream_complete" => complete }
  end

  def execution_result(state:)
    { "ref" => "WSE-test", "workspace" => "WSR-test", "sequence" => 1, "state" => state,
      "invocation" => { "kind" => "shell", "command" => "test" }, "cwd" => "/workspace", "env" => {}, "secret_env_names" => [],
      "started_at" => "2026-01-01T00:00:00Z", "finished_at" => state == "running" ? nil : "2026-01-01T00:00:01Z",
      "exit_code" => state == "exited" ? 0 : nil, "terminating_signal" => nil, "requested_timeout_seconds" => state == "timed_out" ? 1 : nil,
      "stdout_handle" => "stdout", "stderr_handle" => "stderr" }
  end

  it "returns a short terminal command with inline streams" do
    stub_runner
    post "/api/workspaces", params: {}.to_json, headers: json_headers(@raw_token)
    post "/api/workspaces/#{Workspace.last.ref}/executions", params: { command: "test" }.to_json, headers: json_headers(@raw_token)
    assert_response :created
    assert_equal "exited", json_body.fetch("state")
    assert_equal "out", json_body.dig("stdout", "data")
    assert_equal Workspace.last.ref, json_body.fetch("workspace")
    assert_match(/\AWS-\d+\z/, Workspace.last.ref)
  end


  it "continues initial text and binary execution previews from their returned cursors without duplication" do
    stdout_bytes = ("stdout-chunk\n" * 2_000).b
    stderr_bytes = ("\x00\xff\x10".b * 6_000)
    output_by_stream = {
      "stdout" => ->(payload) { cursor_output(stdout_bytes, payload) },
      "stderr" => ->(payload) { cursor_output(stderr_bytes, payload) }
    }
    stub_runner(output_by_stream:)

    post "/api/workspaces", params: {}.to_json, headers: json_headers(@raw_token)
    workspace_ref = json_body.fetch("ref")
    post "/api/workspaces/#{workspace_ref}/executions", params: { command: "emit-large-output" }.to_json, headers: json_headers(@raw_token)
    assert_response :created
    preview = json_body

    expect(preview.dig("stdout", "format")).to eq("text")
    expect(preview.dig("stdout", "data").bytesize).to eq(16 * 1024)
    expect(preview.dig("stdout", "inline_complete")).to be(false)
    expect(preview.dig("stdout", "next_cursor")).to eq((16 * 1024).to_s)
    expect(preview.dig("stderr", "format")).to eq("base64")
    expect(preview.dig("stderr", "next_cursor")).to eq((16 * 1024).to_s)

    { "stdout" => stdout_bytes, "stderr" => stderr_bytes }.each do |stream, original|
      first = preview.fetch(stream)
      collected = first.fetch("format") == "base64" ? Base64.strict_decode64(first.fetch("data")) : first.fetch("data").b
      cursor = first.fetch("next_cursor")
      while cursor
        post "/api/workspace-executions/WSE-test/output", params: { stream:, format: "auto", cursor: }.to_json, headers: json_headers(@raw_token)
        assert_response :success
        chunk = json_body
        collected << (chunk.fetch("format") == "base64" ? Base64.strict_decode64(chunk.fetch("data")) : chunk.fetch("data").b)
        cursor = chunk.fetch("next_cursor")
      end
      expect(collected).to eq(original), "#{stream} preview and continuation must reconstruct the exact byte stream"
    end
  end

  it "bounds native execution output chunks and advances byte cursors" do
    controller = Api::WorkspacesController.new
    bytes = "x" * (32 * 1024 + 17)
    execution = WorkspaceExecution.new(stdout_data: bytes, state: "exited", ref: "WSE-native-output", v2_output_receipts: { "stdout" => { "status" => "complete" } })

    first = controller.send(:remote_output, execution, { "stream" => "stdout", "format" => "text" })
    expect(first.fetch("data").bytesize).to eq(16 * 1024)
    expect(first.fetch("chunk_byte_size")).to eq(16 * 1024)
    expect(first.fetch("next_cursor")).to eq((16 * 1024).to_s)
    expect(first.fetch("stream_complete")).to be(false)

    second = controller.send(:remote_output, execution, { "stream" => "stdout", "format" => "text", "cursor" => first.fetch("next_cursor") })
    expect(second.fetch("data").bytesize).to eq(16 * 1024)
    expect(second.fetch("next_cursor")).to eq((32 * 1024).to_s)
    expect(second.fetch("stream_complete")).to be(false)

    third = controller.send(:remote_output, execution, { "stream" => "stdout", "format" => "text", "cursor" => second.fetch("next_cursor") })
    expect(third.fetch("data")).to eq("x" * 17)
    expect(third.fetch("next_cursor")).to be_nil
    expect(third.fetch("stream_complete")).to be(true)
  end

  it "auto-detects text and binary output when format is omitted" do
    controller = Api::WorkspacesController.new
    text_execution = WorkspaceExecution.new(stdout_data: "hello from REPL\n", state: "exited", ref: "WSE-auto-text")
    text_result = controller.send(:remote_output, text_execution, { "stream" => "stdout" })
    expect(text_result.fetch("format")).to eq("text")
    expect(text_result.fetch("data")).to eq("hello from REPL\n")

    binary = "\xFF\x00\x10".b
    binary_execution = WorkspaceExecution.new(stdout_data: binary, state: "exited", ref: "WSE-auto-binary")
    binary_result = controller.send(:remote_output, binary_execution, { "stream" => "stdout" })
    expect(binary_result.fetch("format")).to eq("base64")
    expect(binary_result.fetch("data")).to eq(Base64.strict_encode64(binary))
  end

  it "waits for a short native output burst to settle before reading" do
    controller = Api::WorkspacesController.new
    execution = WorkspaceExecution.new(stdout_data: "", state: "running", ref: "WSE-native-settle")
    allow(execution).to receive(:reload).and_return(execution)
    writer = Thread.new do
      sleep 0.05
      execution.stdout_data = "echo\n"
      sleep 0.05
      execution.stdout_data = "echo\nresult\n"
    end

    result = controller.send(:remote_output, execution, { "stream" => "stdout", "format" => "text", "cursor" => "0", "wait_seconds" => 1 })
    writer.join
    expect(result.fetch("data")).to eq("echo\nresult\n")
    expect(result.fetch("next_cursor")).to eq("12")
    expect(result.fetch("stream_complete")).to be(false)
  end

  it "keeps unavailable Remote Agent output distinct from a complete stream" do
    agent = @user.remote_agents.create!(name: "Native output", platform: "linux", architecture: "amd64", supported_executors: [ "native" ],
      public_key: Base64.strict_encode64(Ed25519::SigningKey.generate.verify_key.to_bytes))
    placement = create_remote_placement(agent, state: "ready", journal_id: SecureRandom.uuid)
    execution = RemoteAgentRuntime.submit!(placement, argv: [ "/bin/true" ])
    path = "/api/workspace-executions/#{execution.ref}"
    get path, headers: json_headers(@raw_token)
    expect(json_body).to include("state" => "queued", "started_at" => nil)

    execution.update!(state: "unknown", started_at: Time.current, stdout_data: "partial")
    post "#{path}/output", params: { stream: "stdout" }.to_json, headers: json_headers(@raw_token)
    expect(response).to have_http_status(:ok)
    expect(json_body).to include("state" => "lost", "data" => "partial", "next_cursor" => nil, "stream_complete" => false)
    get path, headers: json_headers(@raw_token)
    expect(json_body).to include("state" => "lost", "stdout" => include("inline_complete" => false, "next_cursor" => nil))

    other = User.create!(username: "unrelated-observer", password: "password123")
    _token, other_token = ApiToken.issue!(user: other, name: "other test")
    post "#{path}/output", params: { stream: "stdout" }.to_json, headers: json_headers(other_token)
    expect(response).to have_http_status(:not_found)
    post "#{path}/cancel", params: {}.to_json, headers: json_headers(@raw_token)
    expect(json_body).to include("state" => "lost")
  end

  it "allocates compact public refs per user while keeping runner handles internal" do
    stub_runner
    post "/api/workspaces", params: {}.to_json, headers: json_headers(@raw_token)
    first = json_body.fetch("ref")
    post "/api/workspaces", params: {}.to_json, headers: json_headers(@raw_token)
    second = json_body.fetch("ref")
    assert_equal "WS-1", first
    assert_equal "WS-2", second
    assert_not_includes [ first, second ], "WSR-test"

    other = User.create!(username: "workspace-observer-other", password: "password123")
    _other_token, raw_other_token = ApiToken.issue!(user: other, name: "workspace test")
    post "/api/workspaces", params: {}.to_json, headers: json_headers(raw_other_token)
    assert_equal "WS-1", json_body.fetch("ref")
  end

  it "returns timeout directly when it occurs inside the observation window" do
    stub_runner(terminal_state: "timed_out")
    post "/api/workspaces", params: {}.to_json, headers: json_headers(@raw_token)
    post "/api/workspaces/#{Workspace.last.ref}/executions", params: { command: "test" }.to_json, headers: json_headers(@raw_token)
    assert_equal "timed_out", json_body.fetch("state")
  end

  it "returns running after the bounded window for a live execution" do
    stub_runner(terminal_state: "running")
    stub_const("Api::WorkspacesController::EXECUTION_OBSERVATION_WINDOW_SECONDS", 0.01)
    post "/api/workspaces", params: {}.to_json, headers: json_headers(@raw_token)
    post "/api/workspaces/#{Workspace.last.ref}/executions", params: { command: "test" }.to_json, headers: json_headers(@raw_token)
    assert_equal "running", json_body.fetch("state")
  end

  context "with a running hosted execution" do
    before do
      stub_runner(terminal_state: "running")
      stub_const("Api::WorkspacesController::EXECUTION_OBSERVATION_WINDOW_SECONDS", 0)
      post "/api/workspaces", params: {}.to_json, headers: json_headers(@raw_token)
      @workspace_ref = json_body.fetch("ref")
      post "/api/workspaces/#{@workspace_ref}/executions", params: { command: "test" }.to_json, headers: json_headers(@raw_token)
      expect(response).to have_http_status(:created)
      expect(json_body).to include("ref" => "WSE-test", "state" => "running")
      allow_any_instance_of(WorkspaceRunnerClient).to receive(:request).with(:get, "/executions/WSE-test").and_return(execution_result(state: "exited"))
    end

    it "refreshes status from the runner on the workspace-scoped route" do
      get "/api/workspaces/#{@workspace_ref}/executions/WSE-test", headers: json_headers(@raw_token)
      expect(response).to have_http_status(:ok)
      expect(json_body).to include("state" => "exited", "exit_code" => 0)
    end

    it "refreshes status from the runner on the execution-ref route" do
      get "/api/workspace-executions/WSE-test", headers: json_headers(@raw_token)
      expect(response).to have_http_status(:ok)
      expect(json_body).to include("state" => "exited", "exit_code" => 0)
    end

    it "refreshes status from the runner before reading the transcript" do
      post "/api/workspaces/#{@workspace_ref}/transcript", params: {}.to_json, headers: json_headers(@raw_token)
      expect(response).to have_http_status(:ok)
      expect(json_body.fetch("events")).to include(include("execution" => "WSE-test", "state" => "exited", "exit_code" => 0))
      expect(WorkspaceExecution.find_by!(ref: "WSE-test").state).to eq("exited")
    end
  end

  it "persists execution selection and foreground session in the current work context" do
    stub_runner(terminal_state: "running")
    post "/api/workspaces", params: {}.to_json, headers: json_headers(@raw_token)
    workspace = Workspace.last
    post "/api/work-context", params: {}.to_json, headers: json_headers(@raw_token)
    context_id = json_body.dig("context", "id")
    post "/api/work-context/execution", params: { context_id:, workspace: workspace.ref }.to_json, headers: json_headers(@raw_token)
    expect(json_body.dig("context", "execution", "cwd")).to eq("/workspace")
    post "/api/work-context/execution", params: { context_id: context_id, workspace: workspace.ref, cwd: "/etc" }.to_json, headers: json_headers(@raw_token)
    assert_response :success
    assert_equal workspace.ref, json_body.dig("context", "execution", "workspace")
    assert_equal "/etc", json_body.dig("context", "execution", "cwd")

    post "/api/workspaces/#{workspace.ref}/executions", params: { command: "cat", interactive: true }.to_json, headers: json_headers(@raw_token)
    execution_ref = json_body.fetch("ref")
    post "/api/work-context/execution/foreground", params: { context_id: context_id, execution: execution_ref }.to_json, headers: json_headers(@raw_token)
    assert_response :success
    assert_equal execution_ref, json_body.dig("context", "execution", "foreground")
  end

  context "with a ready native Workspace" do
    let(:agent) do
      @user.remote_agents.create!(name: "Native cwd", platform: "linux", architecture: "amd64", supported_executors: [ "native" ],
        public_key: Base64.strict_encode64(Ed25519::SigningKey.generate.verify_key.to_bytes))
    end
    let(:journal) { SecureRandom.uuid }
    let(:placement) { create_remote_placement(agent, state: "ready", journal_id: journal) }
    let(:execution_path) { "/api/workspaces/#{placement.workspace.ref}/executions" }

    before do
      @session, = RemoteAgentSession.issue!(remote_agent: agent)
      RemoteAgentRuntime.attach!(@session, journal_id: journal)
      stub_const("Api::WorkspacesController::REMOTE_EXECUTION_OBSERVATION_WINDOW_SECONDS", 0)
    end

    it "persists the native default without substituting the host binding or /workspace" do
      placement.update!(spec: placement.spec.merge("resource_path" => "/home/execution-user"))
      post "/api/work-context", params: {}.to_json, headers: json_headers(@raw_token)
      context_id = json_body.dig("context", "id")
      post "/api/work-context/execution", params: { context_id:, workspace: placement.workspace.ref }.to_json, headers: json_headers(@raw_token)
      expect(response).to have_http_status(:ok)
      expect(json_body.fetch("workspace")).to include("cwd" => nil)
      get "/api/work-context", params: { context_id: }, headers: json_headers(@raw_token)
      workspace, cwd = json_body.dig("context", "execution").values_at("workspace", "cwd")
      expect(workspace).to eq(placement.workspace.ref)
      expect(cwd).to be_nil

      post execution_path, params: { argv: [ "/bin/pwd" ], cwd: }.to_json, headers: json_headers(@raw_token)
      expect(response).to have_http_status(:created)
      spec = JSON.parse(RemoteAgentRuntime.commands(@session).sole.fetch("spec_json"))
      expect(spec).not_to have_key("cwd")
      expect(placement.reload.spec.fetch("resource_path")).to eq("/home/execution-user")

      post "/api/work-context/execution", params: { context_id:, workspace:, cwd: "src" }.to_json, headers: json_headers(@raw_token)
      expect(json_body.dig("context", "execution", "cwd")).to eq("src")
      post "/api/work-context/execution", params: { context_id:, workspace: }.to_json, headers: json_headers(@raw_token)
      expect(json_body.dig("context", "execution", "cwd")).to eq("src")
    end

    it "distinguishes invalid cwd and invocation from actual execution capacity" do
      RemoteAgentRuntime::MAX_ACTIVE.times { RemoteAgentRuntime.submit!(placement, argv: [ "/bin/true" ]) }

      post execution_path, params: { argv: [ "pwd" ], cwd: "/workspace/../unavailable" }.to_json, headers: json_headers(@raw_token)
      expect(response).to have_http_status(:unprocessable_content)
      expect(json_body.fetch("error")).to eq("code" => "path_invalid", "message" => "cwd must stay within the Workspace root when using a Workspace-relative path")

      post execution_path, params: { command: false }.to_json, headers: json_headers(@raw_token)
      expect(response).to have_http_status(:unprocessable_content)
      expect(json_body.fetch("error")).to eq("code" => "invalid_invocation", "message" => "command must be a UTF-8 string without NUL bytes")

      post execution_path, params: { argv: [ "pwd" ] }.to_json, headers: json_headers(@raw_token)
      expect(response).to have_http_status(:service_unavailable)
      expect(json_body.fetch("error")).to eq("code" => "execution_capacity_exceeded", "message" => "Remote Agent has reached its limit of #{RemoteAgentRuntime::MAX_ACTIVE} queued or running executions")
    end

    it "exposes an agent-reported missing cwd as a terminal path failure" do
      post execution_path, params: { argv: [ "pwd" ], cwd: "missing" }.to_json, headers: json_headers(@raw_token)
      expect(response).to have_http_status(:created)
      command = RemoteAgentRuntime.commands(@session).sole
      identity = command.slice("generation", "execution_id", "command_id", "placement_id", "spec_hash")
      RemoteAgentRuntime.accept_claim(@session, identity.merge("type" => "command_receipt", "receipt_id" => SecureRandom.uuid))
      RemoteAgentRuntime.ingest(@session, identity.except("command_id").merge("type" => "report", "event" => "failed_to_start",
        "start_command_id" => command.fetch("command_id"), "report_id" => SecureRandom.uuid, "revision" => 1, "reason" => "cwd_not_found"))

      get "/api/workspace-executions/#{command.fetch('execution_id')}", headers: json_headers(@raw_token)
      expect(json_body).to include("state" => "failed_to_start", "failure" => {
        "code" => "path_not_found", "stage" => "cwd_not_found", "message" => "Native working directory does not exist"
      })
    end
  end

  it "routes input to a persistent hosted execution by its public ref" do
    stub_runner(terminal_state: "running")
    post "/api/workspaces", params: {}.to_json, headers: json_headers(@raw_token)
    workspace = Workspace.last
    post "/api/workspaces/#{workspace.ref}/executions", params: { command: "cat", interactive: true }.to_json, headers: json_headers(@raw_token)
    assert_response :created
    post "/api/workspaces/#{workspace.ref}/executions/WSE-test/input", params: { data: "hi" }.to_json, headers: json_headers(@raw_token)
    assert_response :success
    assert_equal 2, json_body.fetch("bytes_written")
    post "/api/workspace-executions/WSE-test/input", params: { data: "hi" }.to_json, headers: json_headers(@raw_token)
    assert_response :success
    assert_equal 2, json_body.fetch("bytes_written")
  end
end
