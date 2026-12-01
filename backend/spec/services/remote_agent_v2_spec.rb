require "rails_helper"

RSpec.describe RemoteAgentV2 do
  let(:owner) { User.create!(username: "v2-owner", password: "password123") }
  let(:agent) { create_agent(owner) }
  let(:placement) do
    described_class.enable!(agent)
    described_class.provision!(agent)
  end
  let(:execution) { described_class.submit!(placement, argv: [ "/bin/true" ]) }
  let(:journal) { SecureRandom.uuid }

  def create_agent(user)
    user.remote_agents.create!(name: "Pilot", platform: "linux", architecture: "amd64", supported_executors: [ "native" ],
      public_key: Base64.strict_encode64(Ed25519::SigningKey.generate.verify_key.to_bytes))
  end

  def attach(agent, journal_id: nil)
    session, = RemoteAgentSession.issue!(remote_agent: agent)
    described_class.attach!(session, journal_id:)
    session
  end

  def claim(command)
    command.slice("generation", "execution_id", "command_id", "placement_id", "spec_hash")
      .merge("type" => "command_receipt", "receipt_id" => SecureRandom.uuid)
  end

  def started(execution, session)
    { "type" => "report", "event" => "started", "revision" => 1, "report_id" => SecureRandom.uuid, "generation" => session.generation,
      "placement_id" => execution.workspace.remote_workspace_placement.reporting_key, "execution_id" => execution.ref,
      "start_command_id" => execution.remote_operation_id, "spec_hash" => execution.spec_hash, "started_at" => Time.current.iso8601(6) }
  end

  it "requires pilot opt-in and permits a single socket per current generation" do
    legacy, = RemoteAgentSession.issue!(remote_agent: agent)
    expect { described_class.attach!(legacy) }.to raise_error(RemoteAgentV2::Unauthorized)
    execution
    session = attach(agent)
    expect { described_class.attach!(session) }.to raise_error(RemoteAgentV2::Unauthorized)
  end

  it "does not reoffer potentially delivered work and distinguishes unknown from never offered" do
    offered = execution
    never_offered = described_class.submit!(placement, argv: [ "/bin/true" ])
    never_offered.update!(v2_admit_before: 1.second.ago)
    session = attach(agent)
    expect(described_class.commands(session)).to contain_exactly(include("execution_id" => offered.ref, "kind" => "start_execution"))
    expect(described_class.commands(attach(agent))).to be_empty
    expect(described_class.projection(offered)).to include(state: "queued", observation: "unconfirmed", started_at: nil)
    offered.update!(v2_admit_before: 1.second.ago)
    expect(described_class.projection(offered)).to include(state: "unknown", observation: "unknown")
    expect(described_class.projection(never_offered)).to include(state: "not_started", observation: "confirmed")
  end

  it "rejects gaps, conflicting revisions and IDs, and terminal regression" do
    execution
    session = attach(agent)
    described_class.commands(session)
    claim = started(execution, session)
    expect(described_class.ingest(session, claim.merge("revision" => 2))).to include("code" => "revision_gap", "expected_revision" => 1)
    expect(described_class.ingest(session, claim)).to include("type" => "report_ack", "revision" => 1, "report_id" => claim["report_id"])
    expect(described_class.ingest(session, claim.merge("report_id" => SecureRandom.uuid))).to include("code" => "report_conflict")
    expect(described_class.ingest(session, claim.merge("revision" => 2))).to include("code" => "report_conflict")
    expect(described_class.ingest(session, claim.merge("started_at" => 1.minute.ago.iso8601))).to include("code" => "report_conflict")

    unknown = claim.except("started_at").merge("event" => "unknown", "reason" => "agent_restarted", "revision" => 2, "report_id" => SecureRandom.uuid)
    expect(described_class.ingest(session, unknown)).to include("type" => "report_ack", "revision" => 2)
    expect(described_class.projection(execution)).to include(state: "unknown", observation: "unknown", admission: "started")
    expect { described_class.ingest(session, claim.merge("revision" => 3, "report_id" => SecureRandom.uuid)) }.to raise_error(RemoteAgentV2::Invalid)
    expect(execution.remote_execution_reports.count).to eq(2)
    expect(execution.workspace.workspace_events.order(:sequence).map { |event| event.payload.fetch("state") }).to eq(%w[queued running unknown])
  end

  it "fences retired sessions and separates generation from exact receipt identity" do
    execution
    original = attach(agent)
    described_class.commands(original)
    report = started(execution, original)
    ack = described_class.ingest(original, report)
    expect(described_class.projection(execution)).to include(state: "running", observation: "current")

    current = attach(agent)
    expect(described_class.projection(execution)).to include(state: "running", observation: "stale")
    expect { described_class.ingest(original, report) }.to raise_error(RemoteAgentV2::Unauthorized)
    expect { described_class.ingest(current, report) }.to raise_error(RemoteAgentV2::Unauthorized)
    expect(described_class.ingest(current, report.merge("generation" => current.generation))).to eq(ack.merge("generation" => current.generation))
    expect(execution.remote_execution_reports.sole.received_generation).to eq(original.generation)
  end

  it "cannot ingest with mismatched assignment, placement, command or spec" do
    execution
    session = attach(agent)
    described_class.commands(session)
    report = started(execution, session)
    other_owner = User.create!(username: "other-v2-owner", password: "password123")
    other = create_agent(other_owner)
    described_class.enable!(other)
    other_session = attach(other)

    expect { described_class.ingest(other_session, report.merge("generation" => other_session.generation)) }.to raise_error(RemoteAgentV2::Invalid)
    %w[placement_id start_command_id spec_hash].each do |field|
      expect { described_class.ingest(session, report.merge(field => "invalid")) }.to raise_error(RemoteAgentV2::Invalid)
    end
    expect(execution.remote_execution_reports).to be_empty
    expect(execution.reload.state).to eq("queued")
  end

  it "rolls back both projection and receipt if the matching transcript event fails" do
    execution
    session = attach(agent)
    described_class.commands(session)
    allow_any_instance_of(Workspace).to receive(:append_event!).and_raise(ActiveRecord::RecordInvalid)

    expect { described_class.ingest(session, started(execution, session)) }.to raise_error(ActiveRecord::RecordInvalid)
    expect(execution.reload.state).to eq("queued")
    expect(execution.remote_execution_reports).to be_empty
  end

  it "reoffers within the original lease only to the same journal and does not infer a spawn from a claim" do
    execution
    original = attach(agent, journal_id: journal)
    offer = described_class.commands(original).sole
    expect(described_class.commands(original, sent: [ execution.ref ])).to be_empty
    expect { described_class.ingest(original, started(execution, original)) }.to raise_error(RemoteAgentV2::Invalid)

    current = attach(agent, journal_id: journal)
    retry_offer = described_class.commands(current).sole
    expect(retry_offer.except("offered_at", "generation")).to eq(offer.except("offered_at", "generation"))
    receipt = claim(retry_offer)
    expect { described_class.accept_claim(original, receipt) }.to raise_error(RemoteAgentV2::Unauthorized)
    ack = described_class.accept_claim(current, receipt)
    expect(ack).to include("disposition" => "authorized", "admit_before" => offer["admit_before"], "receipt_id" => receipt["receipt_id"])
    expect(described_class.projection(execution)).to include(state: "queued", admission: "claimed", started_at: nil)

    resumed = attach(agent, journal_id: journal)
    expect(described_class.accept_claim(resumed, receipt.merge("generation" => resumed.generation))).to include(ack.except("generation", "authorized_at"))
    expect(execution.reload.v2_claim_receipt_id).to eq(receipt["receipt_id"])
    agent.revoke!
    expect { described_class.accept_claim(resumed, receipt.merge("generation" => resumed.generation)) }.to raise_error(RemoteAgentV2::Unauthorized)
  end

  it "does not regrant to a replacement journal or a different receipt from the original journal" do
    execution
    original = attach(agent, journal_id: journal)
    receipt = claim(described_class.commands(original).sole)
    described_class.accept_claim(original, receipt)

    replacement = attach(agent, journal_id: SecureRandom.uuid)
    expect(described_class.commands(replacement)).to be_empty
    expect { described_class.accept_claim(replacement, receipt.merge("generation" => replacement.generation)) }.to raise_error(RemoteAgentV2::Invalid)
    expect(described_class.projection(execution)).to include(state: "unknown", admission: "unknown")

    current = attach(agent, journal_id: journal)
    collision = claim(described_class.commands(current).sole)
    expect(described_class.accept_claim(current, collision)).to include("disposition" => "conflict")
    expect(execution.reload.v2_claim_receipt_id).to eq(receipt["receipt_id"])
    expect(described_class.commands(current)).to be_empty
    expect(described_class.projection(execution)).to include(state: "unknown", admission: "unknown")
  end

  it "distinguishes expired ungranted work from an expired claim that might have spawned" do
    ungranted = execution
    granted = described_class.submit!(placement, argv: [ "/bin/true" ])
    session = attach(agent, journal_id: journal)
    first, second = described_class.commands(session).map { |command| claim(command) }
    described_class.accept_claim(session, second)
    [ ungranted, granted ].each { |item| item.update!(v2_admit_before: 1.second.ago) }

    expect(described_class.projection(ungranted)).to include(state: "not_started", admission: "not_started")
    expect(described_class.projection(granted)).to include(state: "unknown", admission: "unknown")
    expect(described_class.accept_claim(session, first)).to include("disposition" => "expired")
    expect(described_class.accept_claim(session, second)).to include("disposition" => "expired")
    expect(described_class.commands(session)).to be_empty

    no_start = started(granted, session).except("started_at").merge("event" => "not_started", "reason" => "lease_expired")
    expect(described_class.ingest(session, no_start)).to include("type" => "report_ack")
    expect(described_class.projection(granted)).to include(state: "not_started", admission: "not_started")
  end

  it "does not reoffer a Stage 3 command after a journal-capable agent connects" do
    execution
    legacy = attach(agent)
    described_class.commands(legacy)
    current = attach(agent, journal_id: journal)
    expect(described_class.commands(current)).to be_empty
    expect(described_class.ingest(current, started(execution, current))).to include("type" => "report_ack")
  end
end
