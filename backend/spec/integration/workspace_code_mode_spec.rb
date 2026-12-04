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

  it "requires both bridge and user credentials, and never resolves a session against another user's Workspace" do
    key = "local-bridge-key"
    allow(ENV).to receive(:[]).and_call_original
    allow(ENV).to receive(:[]).with("LB_CODE_MODE_BRIDGE_KEY").and_return(key)
    owner = create(:user)
    other = create(:user)
    _, owner_token = ApiToken.issue!(user: owner, name: "owner")
    _, other_token = ApiToken.issue!(user: other, name: "other")
    workspace = owner.workspaces.create!(Workspace.hosted_attributes({ "ref" => "WSR-managed" }, {}).merge(managed_code_mode: true))
    session = "JS-#{'a' * 48}"
    path = "/internal/code-mode"
    runner = instance_double(WorkspaceRunnerClient)
    allow(WorkspaceRunnerClient).to receive(:new).and_return(runner)

    body = { code_mode_payload: { action: "observe", session: session, user_id: owner.id, workspace: workspace.ref } }.to_json
    post path, params: body, headers: json_headers(owner_token)
    expect(response).to have_http_status(:not_found)
    post path, params: body, headers: json_headers.merge("X-Code-Mode-Key" => key)
    expect(response).to have_http_status(:unauthorized)
    post path, params: body, headers: json_headers(other_token).merge("X-Code-Mode-Key" => key)
    expect(response).to have_http_status(:not_found)

    expect(runner).to receive(:request).with(:post, "/workspaces/WSR-managed/code-mode/observe", { "session" => session, "projection" => true })
      .and_raise(WorkspaceRunnerClient::Unavailable.new("cell_not_found", code: "cell_not_found"))
    post path, params: body, headers: json_headers(owner_token).merge("X-Code-Mode-Key" => key)
    expect(response).to have_http_status(:not_found)
    expect(json_body.dig("error", "code")).to eq("not_found")

    marker = "a" * 64
    loss = { "reason" => "supervisor_restarted", "epoch" => 1, "marker" => marker }
    body = { code_mode_payload: { action: "observe", session: session, wait_seconds: 45, seen_loss: marker, diagnostics: true } }.to_json
    expect(runner).to receive(:request).with(:post, "/workspaces/WSR-managed/code-mode/observe", {
      "session" => session, "wait_seconds" => 45, "seen_loss" => marker, "diagnostics" => true, "projection" => true
    }).and_return("status" => "ok", "loss" => loss)
    post path, params: body, headers: json_headers(owner_token).merge("X-Code-Mode-Key" => key)
    expect(response).to have_http_status(:ok)
    expect(json_body["loss"]).to eq(loss)
  end

  it "routes effect inspection and verifies the owner of the reconciliation evidence" do
    key = "local-bridge-key"
    allow(ENV).to receive(:[]).and_call_original
    allow(ENV).to receive(:[]).with("LB_CODE_MODE_BRIDGE_KEY").and_return(key)
    owner = create(:user)
    _, token = ApiToken.issue!(user: owner, name: "owner")
    owner.workspaces.create!(Workspace.hosted_attributes({ "ref" => "WSR-managed" }, {}).merge(managed_code_mode: true))
    note = create(:note, user: owner)
    other_note = create(:note, user: create(:user))
    session = "JS-#{'a' * 48}"
    effect = "EFF-#{'b' * 24}"
    headers = json_headers(token).merge("X-Code-Mode-Key" => key)
    runner = instance_double(WorkspaceRunnerClient)
    allow(WorkspaceRunnerClient).to receive(:new).and_return(runner)

    expect(runner).to receive(:request).with(:post, "/workspaces/WSR-managed/code-mode/effects", {
      "session" => session, "projection" => true, "all_effects" => true, "before" => effect
    }).and_return("effects" => [])
    post "/internal/code-mode", params: { code_mode_payload: { action: "effects", session: session, all_effects: true, before: effect } }.to_json, headers: headers
    expect(response).to have_http_status(:ok)

    report = { "effect" => effect, "result" => "confirmed_effect", "note_id" => note.id }
    expect(runner).to receive(:request).with(:post, "/workspaces/WSR-managed/code-mode/effects", {
      "session" => session, "projection" => true, "reconciliation" => report.merge("actor" => owner.id.to_s)
    }).and_return("effects" => [ { "id" => effect } ])
    [ other_note.id, note.id ].each do |note_id|
      payload = { action: "effects", session: session, reconciliation: report.merge("note_id" => note_id, "actor" => "spoofed", "reason" => "ignored") }
      post "/internal/code-mode", params: { code_mode_payload: payload }.to_json, headers: headers
      expect(response).to have_http_status(note_id == note.id ? :ok : :not_found)
    end

    report = { "effect" => effect, "result" => "dismissed" }
    [
      report.merge("reason" => "model guessed"),
      report.merge("acknowledge_unknown" => "true"),
      report.merge("result" => "confirmed_no_effect")
    ].each do |invalid_report|
      payload = { action: "effects", session: session, reconciliation: invalid_report }
      post "/internal/code-mode", params: { code_mode_payload: payload }.to_json, headers: headers
      expect(response).to have_http_status(:unprocessable_content)
      expect(json_body.dig("error", "code")).to eq("invalid_effect_query")
    end

    [ report.merge("acknowledge_unknown" => true), report.merge("result" => "inconclusive", "note_id" => note.id) ].each do |valid_report|
      expect(runner).to receive(:request).with(:post, "/workspaces/WSR-managed/code-mode/effects", {
        "session" => session, "projection" => true, "reconciliation" => valid_report.merge("actor" => owner.id.to_s)
      }).and_return("effects" => [])
      payload = { action: "effects", session: session, reconciliation: valid_report }
      post "/internal/code-mode", params: { code_mode_payload: payload }.to_json, headers: headers
      expect(response).to have_http_status(:ok)
    end
  end

  it "routes generation and Workspace-wide effect queries and preserves qualified cursor expiry" do
    key = "local-bridge-key"
    allow(ENV).to receive(:[]).and_call_original
    allow(ENV).to receive(:[]).with("LB_CODE_MODE_BRIDGE_KEY").and_return(key)
    owner = create(:user)
    _, token = ApiToken.issue!(user: owner, name: "owner")
    _, other_token = ApiToken.issue!(user: create(:user), name: "other")
    workspace = owner.workspaces.create!(Workspace.hosted_attributes({ "ref" => "WSR-managed" }, {}).merge(managed_code_mode: true))
    runner = instance_double(WorkspaceRunnerClient)
    allow(WorkspaceRunnerClient).to receive(:new).and_return(runner)
    headers = json_headers(token).merge("X-Code-Mode-Key" => key)
    session = "JS-#{'a' * 48}"
    generation = "b" * 32
    cursor = "EFC-#{'c' * 24}-#{generation}-#{'d' * 32}"
    coverage = { "pruned_any" => true, "pruned_count" => nil }
    restart = { "session" => session, "generation" => generation, "all" => true }

    expect(runner).to receive(:request).with(:post, "/workspaces/WSR-managed/code-mode/effects", {
      "session" => session, "generation" => generation, "before" => cursor, "all_effects" => true, "projection" => true
    }).and_return({
      "scope" => { "workspace" => "WSR-managed", "session" => session, "generation" => generation }, "coverage" => coverage,
      "effects" => [], "error" => { "code" => "cursor_expired" }, "restart" => restart
    })
    payload = { action: "effects", session: session, generation: generation, before: cursor, all_effects: true }
    post "/internal/code-mode", params: { code_mode_payload: payload }.to_json, headers: headers
    expect(response).to have_http_status(:ok)
    expect(json_body).to include("coverage" => coverage, "restart" => restart, "error" => { "code" => "cursor_expired" })
    expect(json_body["scope"]).to eq("workspace" => workspace.ref, "session" => session, "generation" => generation)

    payload = { action: "effects", workspace_scope: true }
    post "/internal/code-mode", params: { code_mode_payload: payload }.to_json, headers: json_headers(other_token).merge("X-Code-Mode-Key" => key)
    expect(response).to have_http_status(:not_found)

    [ { session: session }, { generation: generation }, { action: "observe" } ].each do |conflict|
      post "/internal/code-mode", params: { code_mode_payload: payload.merge(conflict) }.to_json, headers: headers
      expect(response).to have_http_status(:unprocessable_content)
    end

    expect(runner).to receive(:request).with(:post, "/workspaces/WSR-managed/code-mode/effects", { "projection" => true }).and_return({
      "scope" => { "workspace" => "WSR-managed", "session" => nil, "generation" => nil }, "coverage" => coverage, "effects" => []
    })
    post "/internal/code-mode", params: { code_mode_payload: payload }.to_json, headers: headers
    expect(response).to have_http_status(:ok)
    expect(json_body).to include("coverage" => coverage, "effects" => [], "scope" => { "workspace" => workspace.ref, "session" => nil, "generation" => nil })
  end
end
