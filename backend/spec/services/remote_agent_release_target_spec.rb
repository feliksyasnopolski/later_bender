require "rails_helper"
require "timeout"

RSpec.describe RemoteAgentReleaseTarget do
  let(:manifest_url) { "https://github.com/example/agent/releases/download/v1.2.3/manifest.json" }
  let(:user) { User.create!(username: "release-fence", password: "password123") }
  let(:agent) do
    user.remote_agents.create!(name: "Native", platform: "linux", architecture: "amd64", supported_executors: [ "native" ],
      public_key: "fixture-public-key", capabilities: { "execution_status_poll" => true })
  end

  def new_session
    RemoteAgentSession.issue!(remote_agent: agent).first
  end

  def legacy_placement
    workspace = user.workspaces.create!(environment: "linux", architecture: "amd64", os_name: "linux", os_version: "test", shell: "/bin/sh",
      workspace_root: "/workspace", state: "starting", last_activity_at: Time.current)
    workspace.create_remote_workspace_placement!(remote_agent: agent, executor: "native", operation_id: "WSOP-#{SecureRandom.hex(16)}",
      spec: { "executor" => "native" }, spec_hash: "fixture")
  end

  it "retains a single selection and validates the versioned URL" do
    [ "http://example.test/v1.2.3/manifest.json", "https://name:secret@example.test/v1.2.3/manifest.json",
      "https://example.test/v1.2.3/manifest.json?token=secret", "https://example.test/latest/manifest.json" ].each do |url|
      expect { described_class.publish!(url) }.to raise_error(ActiveRecord::RecordInvalid)
    end
    target = described_class.publish!(manifest_url)
    expect(described_class.publish!(manifest_url).directive_id).to eq(target.directive_id)
    expect { described_class.publish!(manifest_url.sub("1.2.3", "1.2.4")) }.to raise_error(ArgumentError)
    expect(RemoteAgentTransport.update_target(new_session, "v1.2.3")).to be_nil
    expect(agent.reload.update_fence).to be_nil
  end

  it "fences legacy work across sessions but accepts outstanding results and replays the target" do
    agent.update!(capabilities: agent.capabilities.merge("https_workspace_files" => true))
    session = new_session
    issued = legacy_placement
    issued_frame = RemoteAgentTransport.operations(session).fetch("operations").sole
    pending = legacy_placement
    data = issued.workspace.remote_workspace_operations.create!(operation_id: "WSOP-#{SecureRandom.hex(16)}",
      kind: "read_file", spec: { "path" => "notes" }, spec_hash: "fixture")

    target = described_class.publish!(manifest_url)
    frame = RemoteAgentTransport.update_target(session, "v1.2.2")
    expect(frame).to include("directive_id" => target.directive_id, "manifest_url" => manifest_url)
    expect(agent.reload.update_fence).to eq(target.directive_id)
    expect(RemoteAgentTransport.operations(session)).to eq("operations" => [])
    expect(pending.reload.state).to eq("pending")
    expect(data.reload.state).to eq("pending")
    result = issued_frame.slice("workspace", "operation_id", "spec_hash").merge("status" => "prepared")
    RemoteAgentTransport.result(session, issued.operation_id, result)
    expect(issued.reload.state).to eq("ready")

    replacement = new_session
    expect(RemoteAgentTransport.operations(replacement)).to eq("operations" => [])
    expect(RemoteAgentTransport.update_target(replacement, "v1.2.2")).to eq(frame.merge("generation" => replacement.generation))
    status = { "type" => "update_status", "directive_id" => target.directive_id, "generation" => replacement.generation,
      "stage" => "staged", "work" => "idle" }
    expect { RemoteAgentTransport.record_update_status!(session, status) }.to raise_error(SecurityError)
    expect { RemoteAgentTransport.record_update_status!(replacement, status.merge("log" => "secret")) }.to raise_error(ArgumentError)
    RemoteAgentTransport.record_update_status!(replacement, status)
    expect(agent.reload.update_observation).to include(status.slice("generation", "stage", "work"))
    expect(agent.update_fence).to eq(target.directive_id)
    installed = new_session
    expect { RemoteAgentTransport.update_target(replacement, "v1.2.3") }.to raise_error(SecurityError)
    expect(RemoteAgentTransport.update_target(installed, "v1.2.3")).to be_nil
    RemoteAgentTransport.record_update_status!(installed, status.merge("generation" => installed.generation))
    expect(agent.reload).to have_attributes(update_fence: nil, update_observation: include(
      "stage" => "installed", "version" => "v1.2.3", "directive_id" => target.directive_id, "generation" => installed.generation))
    expect(RemoteAgentTransport.operations(installed).fetch("operations")).to contain_exactly(
      include("operation_id" => pending.operation_id), include("operation_id" => data.operation_id))
  end

  it "defers v2 claims without recording grants and blocks further offers" do
    RemoteAgentV2.enable!(agent)
    placement = RemoteAgentV2.provision!(agent)
    execution = RemoteAgentV2.submit!(placement, argv: [ "true" ])
    session = new_session
    RemoteAgentV2.attach!(session, journal_id: SecureRandom.uuid)
    command = RemoteAgentV2.commands(session).sole
    claim = command.slice("generation", "execution_id", "command_id", "placement_id", "spec_hash")
      .merge("type" => "command_receipt", "receipt_id" => SecureRandom.uuid)
    peer = RemoteAgentV2.submit!(placement, argv: [ "true" ])
    described_class.publish!(manifest_url)
    expect(RemoteAgentV2.update_target(session, "v1.2.2")).to include("manifest_url" => manifest_url)
    expect(RemoteAgentV2.commands(session)).to be_empty
    expect(RemoteAgentV2.accept_claim(session, claim)).to include("disposition" => "deferred")
    expect(execution.reload.v2_claim_receipt_id).to be_nil
    expect(peer.reload.v2_offered_at).to be_nil
    described_class.withdraw!
    expect(RemoteAgentV2.accept_claim(session, claim)).to include("disposition" => "authorized")
  end

  context "with independent PostgreSQL connections" do
    self.use_transactional_tests = false

    after do
      described_class.withdraw!
      user.workspaces.destroy_all
      user.destroy!
    end

    it "makes a competing legacy dispatch wait for fence commit and then see the fence" do
      placement = legacy_placement
      session = new_session
      described_class.publish!(manifest_url)
      result = race_against_fence(-> { RemoteAgentTransport.update_target(session, "v1.2.2") }) do
        RemoteAgentTransport.operations(session)
      end
      expect(result).to eq("operations" => [])
      expect(placement.reload.state).to eq("pending")
    end

    it "serializes a v2 claim against the same fence as v2 offers" do
      RemoteAgentV2.enable!(agent)
      placement = RemoteAgentV2.provision!(agent)
      execution = RemoteAgentV2.submit!(placement, argv: [ "true" ])
      session = new_session
      RemoteAgentV2.attach!(session, journal_id: SecureRandom.uuid)
      command = RemoteAgentV2.commands(session).sole
      claim = command.slice("generation", "execution_id", "command_id", "placement_id", "spec_hash")
        .merge("type" => "command_receipt", "receipt_id" => SecureRandom.uuid)
      described_class.publish!(manifest_url)
      result = race_against_fence(-> { RemoteAgentV2.update_target(session, "v1.2.2") }) do
        RemoteAgentV2.accept_claim(session, claim)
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
