require "rails_helper"

RSpec.describe WorkspaceReaper do
  it "removes the Rails record when the runner already reaped its container" do
    workspace = Workspace.create!(
      user: create(:user), ref: "WSR-expired", environment: "linux", architecture: "arm64",
      os_name: "Linux", os_version: "test", shell: "/bin/bash", workspace_root: "/workspace",
      state: "ready", runner_handle: "WSR-expired", last_activity_at: 1.minute.ago, expires_at: 1.minute.ago
    )
    allow_any_instance_of(WorkspaceRunnerClient).to receive(:request).and_raise(WorkspaceRunnerClient::Unavailable, "Workspace not found")

    expect { described_class.call }.to change(Workspace, :count).by(-1)
  end

  it "queues durable cleanup for an expired native Workspace even when its Agent is offline" do
    agent = create(:user).remote_agents.create!(name: "Native", platform: "linux", architecture: "amd64", public_key: "fixture",
      supported_executors: [ "native" ])
    placement = create_remote_placement(agent, state: "ready", journal_id: SecureRandom.uuid)
    workspace = placement.workspace
    workspace.update!(expires_at: 1.minute.ago)

    expect { described_class.call }.not_to change(Workspace, :count)
    expect(placement.reload).to have_attributes(operation_kind: "destroy", state: "cleanup_pending")
    expect(workspace.reload.state).to eq("stopping")
  end
end
