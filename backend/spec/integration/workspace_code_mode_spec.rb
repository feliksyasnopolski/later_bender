require "rails_helper"

RSpec.describe "Managed Code Mode Workspace", type: :request do
  it "provisions once for the authenticated owner and exposes the Workspace through ordinary owner-scoped reads" do
    owner = create(:user)
    other = create(:user)
    _, owner_token = ApiToken.issue!(user: owner, name: "owner")
    _, other_token = ApiToken.issue!(user: other, name: "other")
    runner = instance_double(WorkspaceRunnerClient)
    expect do
      WorkspaceCodeMode.new(user: other, runner: runner).call("observe", { session: "alpha" })
    end.to raise_error(ActiveRecord::RecordNotFound)
    expect(runner).to receive(:request).with(:post, "/code-mode/workspaces", { owner: owner.id }).once.and_return(
      "ref" => "WSR-managed", "label" => "Code Mode", "capabilities" => { "code_mode" => true }, "expires_at" => nil
    )
    expect(runner).to receive(:request).with(:post, "/workspaces/WSR-managed/code-mode/submit", { source: "2 + 3", session: "alpha" })
      .and_return("status" => "queued")

    service = WorkspaceCodeMode.new(user: owner, runner: runner)
    expect(service.call("submit", { source: "2 + 3", session: "alpha" })).to eq("status" => "queued")
    workspace = service.workspace!
    expect(workspace.expires_at).to be_nil

    get "/api/workspaces/#{workspace.ref}", headers: json_headers(owner_token)
    expect(response).to have_http_status(:ok)
    expect(json_body).to include("ref" => workspace.ref, "label" => "Code Mode", "expires_at" => nil)

    get "/api/workspaces/#{workspace.ref}", headers: json_headers(other_token)
    expect(response).to have_http_status(:not_found)
  end
end
