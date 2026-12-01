require "rails_helper"
require "timeout"

RSpec.describe RemoteAgentReleaseTarget do
  let(:manifest_url) { "https://github.com/example/agent/releases/download/v1.2.3/manifest.json" }
  let(:user) { User.create!(username: "release-fence", password: "password123") }
  let(:agent) do
    user.remote_agents.create!(name: "Native", platform: "linux", architecture: "amd64", supported_executors: [ "native" ],
      public_key: "fixture-public-key")
  end

  let(:journal) { SecureRandom.uuid }

  def new_session
    session, = RemoteAgentSession.issue!(remote_agent: agent)
    RemoteAgentRuntime.attach!(session, journal_id: journal)
    session
  end

  it "retains a single selection and validates the versioned URL" do
    [ "http://example.test/v1.2.3/manifest.json", "https://name:secret@example.test/v1.2.3/manifest.json",
      "https://example.test/v1.2.3/manifest.json?token=secret", "https://example.test/latest/manifest.json" ].each do |url|
      expect { described_class.publish!(url) }.to raise_error(ActiveRecord::RecordInvalid)
    end
    target = described_class.publish!(manifest_url)
    expect(described_class.publish!(manifest_url).directive_id).to eq(target.directive_id)
    expect { described_class.publish!(manifest_url.sub("1.2.3", "1.2.4")) }.to raise_error(ArgumentError)
    expect(RemoteAgentRuntime.update_target(new_session, "v1.2.3")).to be_nil
    expect(agent.reload.update_fence).to be_nil
  end

  it "fences workspace operations across sessions but accepts outstanding results and replays the target" do
    session = new_session
    issued = create_remote_placement(agent)
    issued_frame = RemoteAgentWorkspaceOperations.offer(session, skip: [])
    pending = create_remote_placement(agent)
    data = issued.workspace.remote_workspace_operations.create!(operation_id: "WSOP-#{SecureRandom.hex(16)}",
      kind: "read_file", spec: { "path" => "notes" }, spec_hash: "fixture")

    target = described_class.publish!(manifest_url)
    frame = RemoteAgentRuntime.update_target(session, "v1.2.2")
    expect(frame).to include("directive_id" => target.directive_id, "manifest_url" => manifest_url)
    expect(agent.reload.update_fence).to eq(target.directive_id)
    expect(RemoteAgentWorkspaceOperations.offer(session, skip: [])).to be_nil
    expect(pending.reload.state).to eq("pending")
    expect(data.reload.state).to eq("pending")
    result = issued_frame.slice("generation", "workspace", "placement_id", "operation_id", "spec_hash").merge("type" => "workspace_operation_result", "kind" => "prepare_workspace", "status" => "prepared")
    RemoteAgentWorkspaceOperations.result(session, result)
    expect(issued.reload.state).to eq("ready")

    replacement = new_session
    expect(RemoteAgentWorkspaceOperations.offer(replacement, skip: [])).to be_nil
    expect(RemoteAgentRuntime.update_target(replacement, "v1.2.2")).to eq(frame.merge("generation" => replacement.generation))
    status = { "type" => "update_status", "directive_id" => target.directive_id, "generation" => replacement.generation,
      "stage" => "staged", "work" => "idle" }
    expect { RemoteAgentRuntime.record_update_status!(session, status) }.to raise_error(RemoteAgentRuntime::Unauthorized)
    expect { RemoteAgentRuntime.record_update_status!(replacement, status.merge("log" => "secret")) }.to raise_error(RemoteAgentRuntime::Invalid)
    RemoteAgentRuntime.record_update_status!(replacement, status)
    expect(agent.reload.update_observation).to include(status.slice("generation", "stage", "work"))
    expect(agent.update_fence).to eq(target.directive_id)
    installed = new_session
    expect { RemoteAgentRuntime.update_target(replacement, "v1.2.3") }.to raise_error(RemoteAgentRuntime::Unauthorized)
    expect(RemoteAgentRuntime.update_target(installed, "v1.2.3")).to be_nil
    RemoteAgentRuntime.record_update_status!(installed, status.merge("generation" => installed.generation))
    expect(agent.reload).to have_attributes(update_fence: nil, update_observation: include(
      "stage" => "installed", "version" => "v1.2.3", "directive_id" => target.directive_id, "generation" => installed.generation))
    expect(RemoteAgentWorkspaceOperations.offer(installed, skip: [])).to include("operation_id" => pending.operation_id)
    expect(RemoteAgentWorkspaceOperations.offer(installed, skip: [ pending.operation_id ])).to include("operation_id" => data.operation_id)
  end

  it "defers execution claims without recording grants and blocks further offers" do
    placement = create_remote_placement(agent, state: "ready", journal_id: journal)
    execution = RemoteAgentRuntime.submit!(placement, argv: [ "true" ])
    session = new_session
    command = RemoteAgentRuntime.commands(session).sole
    claim = command.slice("generation", "execution_id", "command_id", "placement_id", "spec_hash")
      .merge("type" => "command_receipt", "receipt_id" => SecureRandom.uuid)
    peer = RemoteAgentRuntime.submit!(placement, argv: [ "true" ])
    described_class.publish!(manifest_url)
    expect(RemoteAgentRuntime.update_target(session, "v1.2.2")).to include("manifest_url" => manifest_url)
    expect(RemoteAgentRuntime.commands(session)).to be_empty
    expect(RemoteAgentRuntime.accept_claim(session, claim)).to include("disposition" => "deferred")
    expect(execution.reload.v2_claim_receipt_id).to be_nil
    expect(peer.reload.v2_offered_at).to be_nil
    described_class.withdraw!
    expect(RemoteAgentRuntime.accept_claim(session, claim)).to include("disposition" => "authorized")
  end

  context "with independent PostgreSQL connections" do
    self.use_transactional_tests = false

    after do
      described_class.withdraw!
      user.workspaces.destroy_all
      user.destroy!
    end

    it "makes a competing workspace offer wait for fence commit and then see the fence" do
      placement = create_remote_placement(agent)
      session = new_session
      described_class.publish!(manifest_url)
      result = race_against_fence(-> { RemoteAgentRuntime.update_target(session, "v1.2.2") }) do
        RemoteAgentWorkspaceOperations.offer(session, skip: [])
      end
      expect(result).to be_nil
      expect(placement.reload.state).to eq("pending")
    end

    it "serializes a execution claim against the same fence as execution offers" do
      placement = create_remote_placement(agent, state: "ready", journal_id: journal)
      execution = RemoteAgentRuntime.submit!(placement, argv: [ "true" ])
      session = new_session
      command = RemoteAgentRuntime.commands(session).sole
      claim = command.slice("generation", "execution_id", "command_id", "placement_id", "spec_hash")
        .merge("type" => "command_receipt", "receipt_id" => SecureRandom.uuid)
      described_class.publish!(manifest_url)
      result = race_against_fence(-> { RemoteAgentRuntime.update_target(session, "v1.2.2") }) do
        RemoteAgentRuntime.accept_claim(session, claim)
      end
      expect(result).to include("disposition" => "deferred")
      expect(execution.reload.v2_claim_receipt_id).to be_nil
    end

    def race_against_fence(fence, &dispatch)
      backend_pid = Queue.new
      contender = nil
      described_class.transaction do
        fence.call
        contender = Thread.new do
          RemoteAgent.connection_pool.with_connection do |connection|
            backend_pid << connection.select_value("SELECT pg_backend_pid()")
            dispatch.call
          end
        end
        Timeout.timeout(5) do
          pid = Integer(backend_pid.pop)
          until RemoteAgent.connection.select_value("SELECT pg_backend_pid() = ANY(pg_blocking_pids(#{pid}))")
            sleep 0.01
          end
        end
      end
      contender.value
    ensure
      contender&.join(5)
    end
  end
end
