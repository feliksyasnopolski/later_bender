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

  it "provisions native macOS only after pilot opt-in and rejects Windows placements" do
    agent.update!(platform: "darwin", architecture: "arm64")
    expect { described_class.provision!(agent) }.to raise_error(RemoteAgentV2::Unauthorized)
    described_class.enable!(agent)
    mac_placement = described_class.provision!(agent)
    expect(mac_placement.workspace).to have_attributes(environment: "darwin", architecture: "arm64", remote_protocol_version: 2)

    agent.update!(platform: "windows")
    expect { described_class.provision!(agent) }.to raise_error(RemoteAgentV2::Invalid)
  end

  it "records a Workspace-shaped invocation and rejects invalid or secret execution specs without queuing them" do
    execution = described_class.submit!(placement, command: "cat", cwd: "/workspace/sub/../child", env: { "LABEL.extra" => "value" },
      stdin: "hello\0world", pty: true, timeout_seconds: 0.75)
    expect(execution).to have_attributes(invocation: { "kind" => "shell", "command" => "cat" }, cwd: "/workspace/sub/../child", env: { "LABEL.extra" => "value" }, secret_env_names: [])
    expect(JSON.parse(execution.remote_spec.fetch("spec_json"))).to include("stdin" => "hello\0world", "pty" => true, "interactive" => false, "timeout_seconds" => 0.75)

    [ { command: "cat", argv: [ "cat" ] }, { argv: [ "" ] }, { argv: [ "a", 1 ] }, { argv: [ "cat" ], cwd: "/tmp" },
      { argv: [ "cat" ], cwd: "/workspace/../elsewhere" }, { argv: [ "cat" ], env: { "A=B" => "value" } },
      { argv: [ "cat" ], env: { "A" => "a\0b" } }, { argv: [ "cat" ], stdin: "\xff".b }, { argv: [ "cat" ], pty: "true" },
      { argv: [ "cat" ], stdin: "<" * described_class::MAX_SPEC_BYTES }, { argv: [ "cat" ], secret_env: { "TOKEN" => "never journal this" } } ].each do |invalid|
      expect { described_class.submit!(placement, **invalid) }.to raise_error(RemoteAgentV2::Invalid)
    end
    placement.workspace.update!(credential_bindings: [ { kind: "env", env_name: "TOKEN", ref: "credential" } ])
    expect { described_class.submit!(placement, argv: [ "cat" ]) }.to raise_error(RemoteAgentV2::Invalid)
    expect(placement.workspace.workspace_executions.count).to eq(1)
  end

  context "with v2 stdin" do
    let(:execution) { described_class.submit!(placement, argv: [ "cat" ], interactive: true) }
    let(:session) { attach(agent, journal_id: journal) }

    def confirm_start(execution, session)
      frame = described_class.commands(session).find { |entry| entry["execution_id"] == execution.ref }
      described_class.accept_claim(session, claim(frame))
      described_class.ingest(session, started(execution, session))
    end

    def input_ack(frame, bytes_written:, complete:)
      frame.except("journal_id", "input_offset", "input_final", "input_bytes").merge("type" => "input_ack", "bytes_written" => bytes_written, "complete" => complete)
    end

    it "dispatches bounded binary input once and commits only a matching actual write count" do
      confirm_start(execution, session)
      max = described_class::MAX_INPUT_BYTES
      expect { described_class.input!(execution, data: "x" * (max + 1)) }.to raise_error(RemoteAgentV2::Invalid)
      data = "\xff\0".b * (max / 2)
      op = described_class.input!(execution, data:)
      expect(op).to have_attributes(state: "pending", result: { "generation" => session.generation, "byte_size" => max })
      expect { described_class.input!(execution, data: "later") }.to raise_error(RemoteAgentV2::Invalid)

      frames = described_class.input_commands(session)
      expect(frames.size).to eq(8)
      expect(frames.map { |frame| frame["input_offset"] }).to eq((0...max).step(described_class::INPUT_PART_BYTES).to_a)
      expect(frames.map { |frame| Base64.strict_decode64(frame.fetch("input_bytes")) }.join).to eq(data)
      expect(frames.select { |frame| frame["input_final"] }).to eq([ frames.last ])
      expect(frames.all? { |frame| JSON.generate(frame).bytesize < 16 * 1024 }).to be(true)
      expect(described_class.input_commands(session)).to be_empty
      expect(op.reload).to have_attributes(state: "running", spec: { "execution" => execution.ref })

      ack = input_ack(frames.last, bytes_written: 4096, complete: false)
      %w[execution_id command_id placement_id spec_hash receipt_id input_id input_sequence].each do |key|
        expect { described_class.ingest_input(session, ack.merge(key => "wrong")) }.to raise_error(RemoteAgentV2::Invalid)
      end
      expect { described_class.ingest_input(session, ack.merge("complete" => true)) }.to raise_error(RemoteAgentV2::Invalid)
      described_class.ingest_input(session, ack)
      expect(op.reload).to have_attributes(state: "failed", result: include("outcome" => "partial", "bytes_written" => 4096))
      described_class.ingest_input(session, ack.merge("bytes_written" => max, "complete" => true))
      expect(op.reload.result).to include("outcome" => "partial", "bytes_written" => 4096)
    end

    it "distinguishes never dispatched input from an ambiguous write after generation replacement" do
      confirm_start(execution, session)
      dispatched = described_class.input!(execution, data: "maybe once")
      frame = described_class.input_commands(session).sole
      peer = described_class.submit!(placement, command: "read line", pty: true)
      confirm_start(peer, session)
      pending = described_class.input!(peer, data: "never delivered")

      replacement = attach(agent, journal_id: journal)
      expect(described_class.input_commands(replacement)).to be_empty
      expect(dispatched.reload).to have_attributes(state: "failed", result: include("outcome" => "unknown", "bytes_written" => nil))
      expect(pending.reload).to have_attributes(state: "failed", result: include("outcome" => "not_written", "bytes_written" => 0))
      expect(pending.spec).to eq("execution" => peer.ref)
      ack = input_ack(frame, bytes_written: 10, complete: true)
      expect { described_class.ingest_input(session, ack) }.to raise_error(RemoteAgentV2::Unauthorized)
      expect { described_class.ingest_input(replacement, ack.merge("generation" => replacement.generation)) }.to raise_error(RemoteAgentV2::Invalid)

      new_input = described_class.input!(execution, data: "fresh")
      expect(described_class.input_commands(replacement).sole).to include("input_id" => new_input.operation_id)
    end

    it "rejects non-interactive executions and retires a cancelled, undispatched write without delivery" do
      non_interactive = described_class.submit!(placement, argv: [ "cat" ], stdin: "one shot")
      confirm_start(non_interactive, session)
      expect { described_class.input!(non_interactive, data: "later") }.to raise_error(RemoteAgentV2::Invalid)
      confirm_start(execution, session)
      operation = described_class.input!(execution, data: "later")
      described_class.cancel!(execution)
      expect(described_class.input_commands(session)).to be_empty
      expect(operation.reload).to have_attributes(state: "failed", result: include("outcome" => "not_written", "bytes_written" => 0))
    end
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

  it "fences ungranted offers, retains granted starts and confirms cleanup only from the bound journal" do
    granted = execution
    offered = described_class.submit!(placement, argv: [ "true" ])
    session = attach(agent, journal_id: journal)
    grant, late = described_class.commands(session).map { |command| claim(command) }
    expect(described_class.accept_claim(session, grant)).to include("disposition" => "authorized")

    destroy = described_class.destroy!(placement)
    operation_id = destroy.operation_id
    expect(destroy).to have_attributes(state: "cleanup_pending")
    expect(described_class.destroy!(placement).operation_id).to eq(operation_id)
    expect { described_class.submit!(placement, argv: [ "true" ]) }.to raise_error(RemoteAgentV2::Invalid)
    expect(described_class.accept_claim(session, late)).to include("disposition" => "cancelled")
    expect(offered.reload).to have_attributes(state: "not_started", v2_claim_receipt_id: nil)
    expect(described_class.commands(session)).to contain_exactly(include("type" => "cancel_execution", "receipt_id" => grant["receipt_id"]))
    expect(described_class.cleanup_command(session)).to be_nil

    # A grant that won the lock can still report a real spawn after destroy.
    spawn = started(granted, session)
    described_class.ingest(session, spawn)
    expect(described_class.cleanup_command(session)).to be_nil
    manifest = %w[stderr stdout].index_with { { "retained_bytes" => 0, "truncated" => false, "capture_failed" => false } }
    finished = spawn.except("started_at").merge("event" => "finished", "revision" => 2, "report_id" => SecureRandom.uuid,
      "finished_at" => Time.current.iso8601(6), "exit_code" => 0, "output" => manifest)
    described_class.ingest(session, finished)
    command = described_class.cleanup_command(session)
    expect(command).to include("destroy_command_id" => operation_id, "journal_id" => journal)

    stranger = attach(agent, journal_id: SecureRandom.uuid)
    expect(described_class.cleanup_command(stranger)).to be_nil
    expect { described_class.ingest_cleanup(session, command.merge("type" => "cleanup_result", "outcome" => "confirmed"), command) }.to raise_error(RemoteAgentV2::Unauthorized)
    replacement = attach(agent, journal_id: journal)
    cleanup = described_class.cleanup_command(replacement)
    expect(cleanup).to eq(command.merge("generation" => replacement.generation))
    receipt = cleanup.merge("type" => "cleanup_result", "outcome" => "pending")
    described_class.ingest_cleanup(replacement, receipt, cleanup)
    expect(placement.reload.state).to eq("cleanup_pending")
    described_class.ingest_cleanup(replacement, receipt.merge("outcome" => "confirmed"), cleanup)
    expect(described_class.destroy!(placement)).to have_attributes(state: "destroyed", operation_id:)
    expect(described_class.ingest(replacement, finished.merge("generation" => replacement.generation))).to include("disposition" => "committed")
    expect(granted.remote_execution_reports.count).to eq(2)
    expect(placement.workspace.workspace_events.where(kind: %w[workspace_destroy_requested workspace_cleanup_confirmed]).count).to eq(2)
  end

  it "settles a destroy without grants even while offline, but preserves an ambiguous pre-handshake offer" do
    execution
    legacy_offer = described_class.commands(attach(agent)).sole
    expect(legacy_offer).to include("execution_id" => execution.ref)
    clean = described_class.provision!(agent)
    queued = described_class.submit!(clean, argv: [ "true" ])
    expect(described_class.destroy!(clean).state).to eq("destroyed")
    expect(queued.reload.state).to eq("not_started")

    expect(described_class.destroy!(placement).state).to eq("cleanup_pending")
    execution.reload.update!(v2_admit_before: 1.second.ago)
    expect(described_class.projection(execution)).to include(state: "unknown")
    expect(described_class.cleanup_command(attach(agent, journal_id: journal))).to be_nil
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

  it "fences admission when cancellation commits before a grant, even with an offer in flight" do
    execution
    session = attach(agent, journal_id: journal)
    receipt = claim(described_class.commands(session).sole)
    cancelled = described_class.cancel!(execution)
    expect(described_class.cancel!(execution).cancel_operation_id).to eq(cancelled.cancel_operation_id)
    expect(described_class.accept_claim(session, receipt)).to include("disposition" => "cancelled")
    expect(execution.reload).to have_attributes(state: "not_started", started_at: nil, v2_claim_receipt_id: nil)
    expect(described_class.commands(session)).to be_empty
    report = started(execution, session)
    expect { described_class.ingest(session, report) }.to raise_error(RemoteAgentV2::Invalid)

    no_start = report.except("started_at").merge("event" => "not_started", "reason" => "cancelled")
    ack = described_class.ingest(session, no_start)
    expect(ack).to include("type" => "report_ack", "revision" => 1)
    expect(described_class.ingest(session, no_start)).to eq(ack)
    expect(execution.workspace.workspace_events.order(:sequence).map { |event| event.payload.fetch("state") }).to eq(%w[queued not_started])
  end

  it "only sends a granted cancellation to the original journal without settling process state" do
    execution
    session = attach(agent, journal_id: journal)
    receipt = claim(described_class.commands(session).sole)
    described_class.accept_claim(session, receipt)
    cancelled = described_class.cancel!(execution)
    expect(cancelled).to have_attributes(state: "queued", started_at: nil, v2_claim_receipt_id: receipt["receipt_id"])

    other = attach(agent, journal_id: SecureRandom.uuid)
    expect(described_class.commands(other)).to be_empty
    resumed = attach(agent, journal_id: journal)
    frame = described_class.commands(resumed).sole
    expect(frame).to include(receipt.except("generation", "type").merge("type" => "cancel_execution", "cancel_command_id" => cancelled.cancel_operation_id,
      "generation" => resumed.generation, "journal_id" => journal))
    expect(described_class.commands(resumed, sent: [ cancelled.cancel_operation_id ])).to be_empty
    expect(described_class.accept_claim(resumed, receipt.merge("generation" => resumed.generation))).to include("disposition" => "cancelled")
    expect(execution.remote_execution_reports).to be_empty
  end

  context "with v2 output" do
    let(:session) do
      execution
      attached = attach(agent, journal_id: journal)
      described_class.accept_claim(attached, claim(described_class.commands(attached).sole))
      described_class.ingest(attached, started(execution, attached))
      attached
    end

    def output_frame(type, stream = "stdout", **fields)
      started(execution, session).slice("generation", "execution_id", "start_command_id", "placement_id", "spec_hash")
        .merge("type" => type, "stream" => stream).merge(fields.stringify_keys)
    end

    def chunk(offset, bytes)
      output_frame("output_chunk", offset:, data: Base64.strict_encode64(bytes))
    end

    def finish_with(retained_bytes, capture_failed: false, truncated: false)
      streams = {
        "stdout" => { "retained_bytes" => retained_bytes, "capture_failed" => capture_failed, "truncated" => truncated },
        "stderr" => { "retained_bytes" => 0, "capture_failed" => false, "truncated" => false }
      }
      report = started(execution, session).except("started_at").merge("event" => "finished", "revision" => 2,
        "finished_at" => Time.current.iso8601(6), "exit_code" => 7, "output" => streams)
      expect(described_class.ingest(session, report)).to include("type" => "report_ack")
    end

    it "accepts identical byte overlap, returns the durable cursor on replay, and rejects gaps or conflicting bytes" do
      bytes = "\x00\xFF\xC3\xA9".b
      first = chunk(0, bytes)
      expect(described_class.ingest_output(session, first)).to include("disposition" => "committed", "offset" => 0, "byte_count" => 4, "next_offset" => 4)
      expect(described_class.ingest_output(session, chunk(2, bytes.byteslice(2..) + "end"))).to include("disposition" => "committed", "next_offset" => 7)
      expect(described_class.ingest_output(session, first)).to include("disposition" => "committed", "next_offset" => 7)
      expect(described_class.ingest_output(session, chunk(8, "gap"))).to include("disposition" => "gap", "next_offset" => 7)
      expect(described_class.ingest_output(session, chunk(3, "conflict"))).to include("disposition" => "conflict")
      expect(execution.reload.stdout_data).to eq(bytes + "end")
    end

    it "enforces the chunk and stream caps, strict base64, and the authenticated journal" do
      oversized = chunk(0, "x" * (8.kilobytes + 1))
      bad = chunk(0, "x").merge("data" => "!!!")
      past_cap = chunk(WorkspaceExecution::MAX_REMOTE_OUTPUT_BYTES, "x")
      [ oversized, bad, past_cap, chunk(0, "x").merge("stream" => "stdin") ].each do |frame|
        expect { described_class.ingest_output(session, frame) }.to raise_error(RemoteAgentV2::Invalid)
      end
      original = chunk(0, "x")
      other = attach(agent, journal_id: SecureRandom.uuid)
      expect { described_class.ingest_output(session, original) }.to raise_error(RemoteAgentV2::Unauthorized)
      expect { described_class.ingest_output(other, original.merge("generation" => other.generation)) }.to raise_error(RemoteAgentV2::Invalid)
      expect(execution.reload.stdout_data).to be_nil
    end

    it "keeps terminal evidence independent until verified retained bytes and a stream receipt commit" do
      stream = "text\0".b
      finish_with(stream.bytesize, truncated: true)
      expect(described_class.projection(execution)).to include(state: "exited", exit_code: 7, output_delivery: "pending")
      ending = output_frame("output_end", status: "complete", sha256: Digest::SHA256.hexdigest(stream))
      expect(described_class.ingest_output(session, ending)).to include("disposition" => "conflict")
      expect(described_class.ingest_output(session, chunk(0, stream + "!"))).to include("disposition" => "conflict")
      described_class.ingest_output(session, chunk(0, stream))
      expect(described_class.ingest_output(session, ending.merge("sha256" => "0" * 64))).to include("disposition" => "conflict")
      ack = described_class.ingest_output(session, ending)
      expect(ack).to include("disposition" => "committed", "part" => "output_end", "sha256" => ending.fetch("sha256"))
      expect(described_class.ingest_output(session, ending)).to eq(ack)
      described_class.ingest_output(session, output_frame("output_end", "stderr", status: "complete", sha256: Digest::SHA256.hexdigest("")))
      expect(described_class.projection(execution)).to include(output_delivery: "complete", output: include("stdout" => include("truncated" => true)))
      expect(execution.reload.stdout_data).to eq(stream)
      expect(execution.remote_execution_reports.count).to eq(2)
      expect(execution.workspace.workspace_events.count).to eq(3)
    end

    it "retains partial bytes without claiming complete capture on failure" do
      described_class.ingest_output(session, chunk(0, "partial"))
      finish_with(7, capture_failed: true)
      premature = output_frame("output_end", status: "complete", sha256: Digest::SHA256.hexdigest("partial"))
      expect(described_class.ingest_output(session, premature)).to include("disposition" => "conflict")
      expect(described_class.ingest_output(session, output_frame("output_end", status: "unavailable"))).to include("disposition" => "committed")
      expect(described_class.ingest_output(session, premature)).to include("disposition" => "settled")
      expect(execution.reload.output_delivery("stdout")).to eq("unavailable")
      expect(execution.stdout_data).to eq("partial")
      expect(execution.state).to eq("exited")
    end
  end
end
