class RemoteAgentV2
  class Unauthorized < StandardError; end
  class Invalid < StandardError; end

  ADMISSION_WINDOW = 20.seconds
  OBSERVATION_WINDOW = 15.seconds
  BATCH_SIZE = 4
  MAX_ACTIVE = 8
  MAX_PILOT_EXECUTIONS = 128 # Retained claims are not garbage-collected in this slice.
  MAX_SPEC_BYTES = 4096
  MAX_INPUT_BYTES = 64 * 1024
  INPUT_PART_BYTES = 8 * 1024
  INPUT_WINDOW = 10.seconds
  UUID = /\A[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}\z/
  REPORT_KEYS = %w[type generation report_id execution_id placement_id start_command_id spec_hash revision event].freeze
  RECEIPT_KEYS = %w[type generation execution_id command_id placement_id spec_hash receipt_id].freeze
  INPUT_ACK_KEYS = %w[type generation input_id input_sequence execution_id command_id placement_id spec_hash receipt_id bytes_written complete].freeze
  NO_START_REASONS = { "not_started" => %w[lease_expired authority_lost cancelled], "failed_to_start" => %w[spawn_failed capture_open_failed invalid_cwd], "unknown" => %w[agent_restarted wait_unconfirmed] }.freeze
  FINISHED_FIELDS = %w[exit_code finished_at output].freeze
  STOP_STATES = { "timeout" => "timed_out", "cancelled" => "cancelled", "agent_shutdown" => "exited" }.freeze
  STOPPED_STATES = %w[not_started failed_to_start exited timed_out cancelled].freeze

  # Pilot enrollment, admission and cancellation are operator-only. Public
  # reads can address spawn-confirmed evidence through the existing routes.
  def self.enable!(agent)
    agent.with_lock do
      raise Invalid unless agent.enabled? && agent.revoked_at.nil? && !agent.remote_workspace_placements.exists?

      agent.update!(execution_reporting_v2: true)
    end
  end

  def self.provision!(agent)
    # Workspace public ref allocation locks the owner; match legacy create order.
    agent.user.with_lock do
      agent.with_lock do
        require_pilot!(agent)
        raise Invalid unless agent.supported_executors.include?("native") && agent.platform.in?(%w[linux darwin])

        workspace = agent.user.workspaces.create!(remote_protocol_version: 2, state: "ready", environment: agent.platform,
          architecture: agent.architecture, os_name: agent.platform, os_version: "unknown", shell: "/bin/sh", last_activity_at: Time.current)
        workspace.create_remote_workspace_placement!(remote_agent: agent, executor: "native", state: "ready",
          reporting_key: SecureRandom.uuid, operation_id: "WSOP-#{SecureRandom.hex(16)}", spec: { "protocol" => 2 }, spec_hash: Digest::SHA256.hexdigest("v2"))
      end
    end
  end

  def self.submit!(placement, command: nil, argv: nil, cwd: "/workspace", env: {}, stdin: nil, pty: false, interactive: false, timeout_seconds: nil, secret_env: nil)
    raise Invalid unless secret_env.nil? || secret_env == {}
    invocation = invocation!(command, argv)
    raise Invalid unless valid_cwd?(cwd) && env.is_a?(Hash) && env.all? { |key, value| valid_text?(key) && !key.empty? && !key.include?("=") && valid_text?(value) }
    raise Invalid unless [ true, false ].include?(pty) && [ true, false ].include?(interactive)
    raise Invalid unless stdin.nil? || valid_text?(stdin, allow_nul: true)
    raise Invalid unless timeout_seconds.nil? || ((timeout_seconds.is_a?(Integer) || timeout_seconds.is_a?(Float)) && timeout_seconds.between?(0.001, 3600))

    spec_json = JSON.generate({ invocation:, cwd:, env:, stdin:, pty:, interactive:, timeout_seconds: }.compact)
    raise Invalid if spec_json.bytesize > MAX_SPEC_BYTES

    agent = placement.remote_agent
    agent.with_lock do
      require_pilot!(agent)
      placement.reload
      workspace = placement.workspace
      raise Invalid unless pilot_placement?(placement, agent) && workspace.credential_bindings.blank?
      executions = executions_for(agent)
      raise Invalid if executions.count >= MAX_PILOT_EXECUTIONS

      active = executions.where(state: %w[queued running])
      raise Invalid if active.where("workspace_executions.state = 'running' OR v2_admit_before > ?", Time.current).count >= MAX_ACTIVE

      workspace.with_lock do
        ref = "WSE-#{SecureRandom.hex(12)}"
        execution = workspace.workspace_executions.create!(ref:, sequence: workspace.workspace_executions.maximum(:sequence).to_i + 1,
          state: "queued", invocation:, cwd:, env:, remote_spec: { "spec_json" => spec_json }, requested_timeout_seconds: timeout_seconds,
          spec_hash: Digest::SHA256.hexdigest(spec_json), remote_operation_id: "WSOP-#{SecureRandom.hex(16)}",
          v2_admit_before: ADMISSION_WINDOW.from_now, stdout_handle: "#{ref}:stdout", stderr_handle: "#{ref}:stderr")
        append_event!(execution, "queued")
        execution
      end
    end
  end

  def self.invocation!(command, argv)
    raise Invalid unless command.nil? ^ argv.nil?

    if command
      raise Invalid unless valid_text?(command)

      { "kind" => "shell", "command" => command }
    else
      raise Invalid unless argv.is_a?(Array) && argv.size.between?(1, 64) && argv.all? { |arg| valid_text?(arg) } && !argv.first.empty?

      { "kind" => "argv", "argv" => argv }
    end
  end

  def self.valid_text?(value, allow_nul: false)
    value.is_a?(String) && (value.ascii_only? || (value.encoding == Encoding::UTF_8 && value.valid_encoding?)) && (allow_nul || !value.include?("\0"))
  end

  def self.valid_cwd?(cwd)
    return false unless valid_text?(cwd)
    return true if cwd == "/workspace"

    relative = Pathname.new(cwd.delete_prefix("/workspace/")).cleanpath.to_s
    relative != ".." && !relative.start_with?("/", "../")
  end

  def self.cancel!(execution)
    agent = execution.workspace.remote_workspace_placement&.remote_agent
    raise Invalid unless agent

    agent.with_lock do
      require_pilot!(agent)
      target = executions_for(agent).find_by(id: execution.id)
      raise Invalid unless target
      next target if target.cancel_operation_id? || !%w[queued running].include?(target.state)
      # Pre-handshake offers are ambiguous: there is no bound journal to stop.
      raise Invalid if target.v2_offered_at? && !target.v2_journal_id?

      target.cancel_operation_id = "WSOP-#{SecureRandom.hex(16)}"
      if target.state == "queued" && !target.v2_claim_receipt_id?
        # Under the same lock as grant issuance, no start can have been authorized.
        target.update!(state: "not_started")
        append_event!(target, target.state)
      else
        target.save!
      end
      target
    end
  end

  def self.destroy!(placement)
    agent = placement.remote_agent
    agent.with_lock do
      placement.reload
      next placement if placement.operation_kind == "destroy"
      raise Invalid unless pilot_placement?(placement, agent)

      workspace = placement.workspace
      placement.update!(operation_kind: "destroy", operation_id: "WSOP-#{SecureRandom.hex(16)}", state: "cleanup_pending")
      workspace.update!(state: "stopping")
      workspace.append_event!("workspace_destroy_requested", { "operation_id" => placement.operation_id })
      workspace.remote_workspace_operations.where(kind: "input_execution", state: "pending").each do |operation|
        settle_input!(operation, "not_written", bytes: 0)
      end

      # This lock also guards grant issuance. A journal-bound offer without
      # a grant can be settled here; pre-handshake offers had no such fence.
      workspace.workspace_executions.where(state: %w[queued running]).each do |execution|
        execution.cancel_operation_id ||= "WSOP-#{SecureRandom.hex(16)}"
        if execution.state == "queued" && !execution.v2_claim_receipt_id? && !unbound_offer?(execution)
          execution.update!(state: "not_started")
          append_event!(execution, execution.state)
        else
          execution.save!
        end
      end

      executions = workspace.workspace_executions
      unless executions.where.not(v2_claim_receipt_id: nil).or(executions.where.not(v2_offered_at: nil).where(v2_journal_id: nil)).exists?
        # No start authority was ever issued, so no v2 worker could have
        # created a root (including during preflight).
        confirm_cleanup!(placement)
      end
      placement
    end
  end

  def self.cleanup_command(session, skip: [])
    return unless session.v2_journal_id

    with_session(session) do |agent|
      next if agent.update_fence?

      placement = cleanup_eligible(agent, session.v2_journal_id).where.not(operation_id: skip).order(:id).first
      next unless placement

      { "type" => "cleanup_workspace", "generation" => session.generation, "journal_id" => session.v2_journal_id,
        "placement_id" => placement.reporting_key, "destroy_command_id" => placement.operation_id }
    end
  end

  def self.ingest_cleanup(session, message, command)
    with_session(session) do |agent|
      check_generation!(session, message)
      outcome = message["outcome"]
      raise Invalid unless command && %w[confirmed pending].include?(outcome) &&
        message == command.merge("type" => "cleanup_result", "outcome" => outcome)

      placement = cleanup_eligible(agent, session.v2_journal_id).find_by(reporting_key: command.fetch("placement_id"), operation_id: command.fetch("destroy_command_id"))
      raise Invalid unless placement

      confirm_cleanup!(placement) if outcome == "confirmed"
    end
  end

  def self.cleanup_eligible(agent, journal_id)
    placements = agent.remote_workspace_placements.joins(:workspace).where(workspaces: { user_id: agent.user_id, remote_protocol_version: 2 },
      executor: "native", operation_kind: "destroy", state: "cleanup_pending").where.not(reporting_key: nil)
    executions = WorkspaceExecution.where(workspace_id: placements.select(:workspace_id))
    grants = executions.where.not(v2_claim_receipt_id: nil)
    unknown = executions.where.not(state: STOPPED_STATES)
      .or(executions.where.not(v2_offered_at: nil).where(v2_journal_id: nil))
      .or(grants.where.not(v2_journal_id: journal_id))
    # A replacement journal cannot safely clean data owned by a different
    # one. Public destroy stays pending if proof is incomplete or split.
    placements.where(workspace_id: grants.where(v2_journal_id: journal_id).select(:workspace_id))
      .where.not(workspace_id: unknown.select(:workspace_id))
  end

  def self.unbound_offer?(execution)
    execution.v2_offered_at? && !execution.v2_journal_id?
  end

  def self.confirm_cleanup!(placement)
    placement.update!(state: "destroyed")
    placement.workspace.append_event!("workspace_cleanup_confirmed", { "operation_id" => placement.operation_id })
  end

  # Pilot-only like submit!. A caller observes this operation's real outcome;
  # creating the record does not acknowledge any bytes.
  def self.input!(execution, data:)
    raise Invalid unless data.is_a?(String) && data.bytesize <= MAX_INPUT_BYTES

    agent = execution.workspace.remote_workspace_placement&.remote_agent
    raise Invalid unless agent

    agent.with_lock do
      require_pilot!(agent)
      target = executions_for(agent).find_by(id: execution.id)
      raise Invalid unless accepts_input?(target)

      session = agent.remote_agent_sessions.find_by(generation: agent.session_generation, disconnected_at: nil)
      raise Invalid unless session&.v2_connected_at? && session.v2_journal_id? && session.v2_journal_id == target.v2_journal_id

      operations = current_inputs!(agent, session.generation)
      raise Invalid if operations.size >= MAX_ACTIVE || operations.any? { |operation| operation.spec["execution"] == target.ref }

      spec = { "execution" => target.ref, "input_bytes" => Base64.strict_encode64(data) }
      target.workspace.remote_workspace_operations.create!(operation_id: "WSOP-#{SecureRandom.hex(16)}", kind: "input_execution",
        spec:, spec_hash: Digest::SHA256.hexdigest(JSON.generate(spec)), result: { "generation" => session.generation, "byte_size" => data.bytesize })
    end
  end

  def self.input_commands(session)
    with_session(session) do |agent|
      next [] if agent.update_fence?

      operation = current_inputs!(agent, session.generation).find { |entry| entry.state == "pending" }
      next [] unless operation

      execution = executions_for(agent).find_by(ref: operation.spec.fetch("execution"))
      unless accepts_input?(execution) && execution.v2_journal_id == session.v2_journal_id
        settle_input!(operation, "not_written", bytes: 0)
        next []
      end

      data = Base64.strict_decode64(operation.spec.fetch("input_bytes"))
      # Commit before the socket sees any bytes. Neither a lost ACK nor a
      # Rails or agent crash can make this operation eligible for dispatch again.
      operation.update!(state: "running", spec: operation.spec.except("input_bytes"))
      input_frames(session, execution, operation, data)
    end
  end

  def self.ingest_input(session, message)
    with_session(session) do |agent|
      check_generation!(session, message)
      raise Invalid unless message["type"] == "input_ack" && message.keys.sort == INPUT_ACK_KEYS.sort && message["input_sequence"].is_a?(Integer)

      execution = assigned_execution!(agent, session, message, "command_id")
      raise Invalid unless execution.v2_claim_receipt_id? && message["receipt_id"] == execution.v2_claim_receipt_id

      operation = execution.workspace.remote_workspace_operations.find_by(id: message["input_sequence"], kind: "input_execution")
      raise Invalid unless operation && operation.operation_id == message["input_id"] && operation.spec["execution"] == execution.ref && operation.result["generation"] == session.generation

      next unless operation.state == "running" # Late or duplicate ACK; never revise a settled result.

      size = operation.result.fetch("byte_size")
      bytes, complete = message.values_at("bytes_written", "complete")
      raise Invalid unless bytes.is_a?(Integer) && bytes.between?(0, size) && [ true, false ].include?(complete) &&
        (complete ? bytes == size : bytes < size || size.zero?)

      settle_input!(operation, complete ? "written" : bytes.zero? ? "not_written" : "partial", bytes:)
    end
  end

  def self.accepts_input?(execution)
    return false unless execution&.state == "running" && execution.v2_claim_receipt_id? && !execution.cancel_operation_id?

    spec = JSON.parse(execution.remote_spec.fetch("spec_json"))
    spec["pty"] == true || spec["interactive"] == true
  end

  def self.current_inputs!(agent, generation)
    operations = RemoteWorkspaceOperation.joins(workspace: :remote_workspace_placement)
      .where(workspaces: { remote_protocol_version: 2, user_id: agent.user_id }, remote_workspace_placements: { remote_agent_id: agent.id })
      .where(kind: "input_execution", state: %w[pending running]).order(:id)
    deadline = INPUT_WINDOW.ago
    operations.select do |operation|
      next true if generation && operation.result["generation"] == generation && operation.updated_at > deadline

      pending = operation.state == "pending"
      settle_input!(operation, pending ? "not_written" : "unknown", bytes: pending ? 0 : nil)
      false
    end
  end

  def self.settle_input!(operation, outcome, bytes:)
    operation.update!(state: outcome == "written" ? "succeeded" : "failed", spec: operation.spec.except("input_bytes"),
      result: operation.result.merge("outcome" => outcome, "bytes_written" => bytes))
  end

  def self.input_frames(session, execution, operation, data)
    identity = { "type" => "input_execution", "generation" => session.generation, "journal_id" => session.v2_journal_id,
      "execution_id" => execution.ref, "command_id" => execution.remote_operation_id, "spec_hash" => execution.spec_hash,
      "placement_id" => execution.workspace.remote_workspace_placement.reporting_key, "receipt_id" => execution.v2_claim_receipt_id,
      "input_id" => operation.operation_id, "input_sequence" => operation.id }
    (0...[ data.bytesize, 1 ].max).step(INPUT_PART_BYTES).map do |offset|
      part = data.byteslice(offset, INPUT_PART_BYTES)
      identity.merge("input_offset" => offset, "input_bytes" => Base64.strict_encode64(part), "input_final" => offset + part.bytesize == data.bytesize)
    end
  end

  def self.attach!(session, journal_id: nil)
    with_session(session, attached: false) do
      raise Unauthorized if session.v2_connected_at? || (journal_id && !UUID.match?(journal_id))

      session.update!(v2_connected_at: Time.current, v2_journal_id: journal_id)
    end
  end

  def self.heartbeat!(session)
    with_session(session) { session.update!(last_heartbeat_at: Time.current) }
  end

  def self.update_target(session, installed)
    RemoteAgentReleaseTarget.frame(session, installed, &method(:with_session))
  end

  def self.record_update_status!(session, message)
    with_session(session) { |agent| RemoteAgentReleaseTarget.observe!(agent, session, message) }
  rescue ArgumentError
    raise Invalid
  end

  def self.disconnect!(session)
    with_session(session) do |agent|
      current_inputs!(agent, nil)
      session.update!(disconnected_at: Time.current)
    end
  rescue Unauthorized, ActiveRecord::RecordNotFound
    # Reauthentication or revocation already retired this session.
  end

  def self.commands(session, sent: [])
    with_session(session) do |agent|
      next [] if agent.update_fence?

      now = Time.current
      executions = executions_for(agent)
      cancels = cancellation_frames(executions, session, sent)
      candidates = executions.where(remote_workspace_placements: { state: "ready" })
        .where(state: "queued", v2_claim_conflict: false, cancel_operation_id: nil).where("v2_admit_before > ?", now).where.not(ref: sent)
      unoffered = candidates.where(v2_offered_at: nil)
      # Stage 3 had no claim handshake, so an offer without a journal ID can
      # never be replayed. A Stage 4 offer is bound before the socket sees it.
      candidates = session.v2_journal_id ? unoffered.or(candidates.where(v2_journal_id: session.v2_journal_id)) : unoffered
      starts = candidates
        .includes(workspace: :remote_workspace_placement).order(:id).limit(BATCH_SIZE - cancels.size).map do |execution|
          execution.update!(v2_offered_at: now, v2_journal_id: session.v2_journal_id) unless execution.v2_offered_at?
          frame = { "type" => "command", "kind" => "start_execution", "generation" => session.generation,
            "execution_id" => execution.ref, "command_id" => execution.remote_operation_id, "spec_hash" => execution.spec_hash,
            "placement_id" => execution.workspace.remote_workspace_placement.reporting_key,
            "spec_json" => execution.remote_spec.fetch("spec_json"), "offered_at" => now.iso8601(6), "admit_before" => execution.v2_admit_before.iso8601(6) }
          frame["journal_id"] = session.v2_journal_id if session.v2_journal_id
          frame
        end
      cancels + starts
    end
  end

  def self.accept_claim(session, message)
    with_session(session) do |agent|
      check_generation!(session, message)
      receipt = message["receipt_id"]
      raise Invalid unless session.v2_journal_id && message["type"] == "command_receipt" &&
        message.keys.sort == RECEIPT_KEYS.sort && receipt.is_a?(String) && UUID.match?(receipt)

      execution = assigned_execution!(agent, session, message, "command_id")
      raise Invalid unless execution.v2_journal_id

      ack = message.slice("generation", "execution_id", "command_id", "receipt_id").merge("type" => "command_ack")
      next ack.merge("disposition" => "deferred") if agent.update_fence?

      next ack.merge("disposition" => "cancelled") unless execution.workspace.remote_workspace_placement.state == "ready"

      if execution.v2_claim_conflict? || (execution.v2_claim_receipt_id && execution.v2_claim_receipt_id != receipt)
        execution.update!(v2_claim_conflict: true) unless execution.v2_claim_conflict?
        next ack.merge("disposition" => "conflict")
      end
      next ack.merge("disposition" => "cancelled") if execution.cancel_operation_id? && %w[queued running not_started].include?(execution.state)

      # An in-flight duplicate receipt may arrive after the process report.
      next ack.merge("disposition" => "settled") unless execution.state == "queued"

      now = Time.current
      next ack.merge("disposition" => "expired") unless execution.v2_admit_before > now

      execution.update!(v2_claim_receipt_id: receipt) unless execution.v2_claim_receipt_id
      ack.merge("disposition" => "authorized", "authorized_at" => now.iso8601(6), "admit_before" => execution.v2_admit_before.iso8601(6))
    end
  end

  def self.ingest(session, message)
    with_session(session) do |agent|
      check_generation!(session, message)
      raise Invalid unless message["type"] == "report" && message["report_id"].is_a?(String) && UUID.match?(message["report_id"])

      execution = assigned_execution!(agent, session, message, "start_command_id")
      raise Invalid if execution.v2_journal_id && !execution.v2_claim_receipt_id && message["event"] != "not_started"
      revision = message["revision"]
      raise Invalid unless revision.is_a?(Integer) && revision.positive?

      identity = message.slice("generation", "execution_id", "report_id", "revision")
      evidence = message.except("generation")
      reports = execution.remote_execution_reports
      prior = reports.find_by(revision:) || reports.find_by(report_id: message["report_id"])
      if prior
        next identity.merge("type" => "report_ack", "disposition" => "committed") if prior.evidence == evidence

        next identity.merge("type" => "report_error", "code" => "report_conflict")
      end
      expected = reports.maximum(:revision).to_i + 1
      if revision != expected
        next identity.merge("type" => "report_error", "code" => "revision_gap", "expected_revision" => expected)
      end

      already_settled = execution.state == "not_started"
      apply_report!(execution, message)
      reports.create!(revision:, report_id: message["report_id"], received_generation: session.generation, evidence:)
      append_event!(execution, execution.state, revision:) unless already_settled
      identity.merge("type" => "report_ack", "disposition" => "committed")
    end
  end

  def self.ingest_output(session, message)
    with_session(session) do |agent|
      check_generation!(session, message)
      execution = assigned_execution!(agent, session, message, "start_command_id")
      RemoteAgentV2Output.ingest(execution, message)
    end
  end

  def self.projection(execution)
    execution.with_lock do
      report = execution.remote_execution_reports.order(revision: :desc).first
      state, observation = observation_for(execution, report)
      output = report&.evidence&.fetch("output", nil)
      deliveries = %i[stdout stderr].map { |stream| execution.output_delivery(stream) }
      delivery = if deliveries.all?("complete")
        "complete"
      elsif deliveries.include?("pending") && WorkspaceExecution::V2_OUTPUT_PENDING_STATES.include?(state)
        "pending"
      else
        "unavailable"
      end
      { state:, observation:, started_at: execution.started_at, finished_at: execution.finished_at, exit_code: execution.exit_code,
        terminating_signal: execution.terminating_signal, stop_cause: report&.evidence&.fetch("stop_cause", nil),
        admission: admission_for(execution, state), revision: report&.revision, last_observed_at: report&.created_at,
        output:, output_delivery: delivery }
    end
  end

  def self.observation_for(execution, report)
    state = execution.state
    observation = case state
    when "queued"
      state = queued_state(execution)
      state == "queued" ? "unconfirmed" : state == "unknown" ? "unknown" : "confirmed"
    when "running"
      agent = execution.workspace.remote_workspace_placement.remote_agent
      active = agent.enabled? && agent.revoked_at.nil? && agent.remote_agent_sessions.where(generation: report.received_generation, disconnected_at: nil)
        .where("last_heartbeat_at > ?", OBSERVATION_WINDOW.ago).exists?
      active && report.created_at > OBSERVATION_WINDOW.ago ? "current" : "stale"
    when "unknown" then "unknown"
    else "confirmed"
    end
    [ state, observation ]
  end

  def self.queued_state(execution)
    return "unknown" if execution.v2_claim_conflict?

    if execution.v2_journal_id
      latest_journal = execution.workspace.remote_workspace_placement.remote_agent.remote_agent_sessions
        .where.not(v2_connected_at: nil).order(generation: :desc).pick(:v2_journal_id)
      return "unknown" if latest_journal != execution.v2_journal_id
    end
    return "queued" if execution.v2_admit_before > Time.current

    # An unoffered or journal-bound never-authorized command cannot spawn.
    execution.v2_claim_receipt_id || (execution.v2_offered_at && !execution.v2_journal_id) ? "unknown" : "not_started"
  end

  def self.admission_for(execution, state)
    # A missing outcome does not erase a previously confirmed spawn.
    return "started" if execution.started_at?

    case state
    when "unknown" then "unknown"
    when "not_started", "failed_to_start" then "not_started"
    else
      execution.v2_claim_receipt_id ? "claimed" : "unconfirmed"
    end
  end

  def self.check_generation!(session, message)
    raise Unauthorized unless message["generation"].is_a?(Integer) && message["generation"] == session.generation
  end

  def self.assigned_execution!(agent, session, message, command_key)
    raise Invalid unless message["execution_id"].is_a?(String)

    execution = executions_for(agent).find_by(ref: message["execution_id"])
    raise Invalid unless execution&.v2_offered_at && (!execution.v2_journal_id || execution.v2_journal_id == session.v2_journal_id) &&
      execution.workspace.remote_workspace_placement.reporting_key == message["placement_id"] &&
      execution.remote_operation_id == message[command_key] && execution.spec_hash == message["spec_hash"]

    execution
  end

  def self.with_session(session, attached: true)
    RemoteAgent.transaction(requires_new: true) do
      RemoteAgent.connection.execute("SET LOCAL lock_timeout = '2s'")
      RemoteAgent.connection.execute("SET LOCAL statement_timeout = '5s'")
      agent = RemoteAgent.lock.find(session.remote_agent_id)
      require_pilot!(agent)
      session.reload
      raise Unauthorized unless session.generation == agent.session_generation && session.disconnected_at.nil? && (!attached || session.v2_connected_at?)

      yield agent
    end
  end

  def self.require_pilot!(agent)
    raise Unauthorized unless agent.execution_reporting_v2? && agent.enabled? && agent.revoked_at.nil?
  end

  def self.pilot_placement?(placement, agent)
    workspace = placement.workspace
    placement.remote_agent_id == agent.id && placement.executor == "native" && placement.state == "ready" &&
      placement.reporting_key.present? && workspace.remote_protocol_version == 2 && workspace.user_id == agent.user_id && workspace.state == "ready"
  end

  def self.executions_for(agent)
    WorkspaceExecution.joins(workspace: :remote_workspace_placement)
      .where(workspaces: { remote_protocol_version: 2, user_id: agent.user_id },
        remote_workspace_placements: { remote_agent_id: agent.id, executor: "native", state: %w[ready cleanup_pending destroyed] }).where.not(remote_workspace_placements: { reporting_key: nil })
  end

  def self.cancellation_frames(executions, session, sent)
    return [] unless session.v2_journal_id

    executions.where(state: %w[queued running], v2_journal_id: session.v2_journal_id)
      .where.not(v2_claim_receipt_id: nil).where.not(cancel_operation_id: nil).where.not(cancel_operation_id: sent)
      .includes(workspace: :remote_workspace_placement).order(:id).limit(BATCH_SIZE).map do |execution|
        { "type" => "cancel_execution", "generation" => session.generation, "journal_id" => session.v2_journal_id,
          "execution_id" => execution.ref, "command_id" => execution.remote_operation_id, "spec_hash" => execution.spec_hash,
          "placement_id" => execution.workspace.remote_workspace_placement.reporting_key, "receipt_id" => execution.v2_claim_receipt_id,
          "cancel_command_id" => execution.cancel_operation_id }
      end
  end

  def self.apply_report!(execution, report)
    event = report.fetch("event", nil)
    fields = report.keys - REPORT_KEYS
    case event
    when "started"
      raise Invalid unless fields == [ "started_at" ] && execution.state == "queued"

      execution.update!(state: "running", started_at: parse_time(report["started_at"]))
    when "finished"
      raise Invalid unless (fields - %w[stop_cause terminating_signal]).sort == FINISHED_FIELDS && execution.state == "running" &&
        report["exit_code"].is_a?(Integer) && report["exit_code"].between?(-1, 2_147_483_647) && valid_output?(report["output"])

      signal = report["terminating_signal"]
      raise Invalid if report.key?("terminating_signal") && (!signal.is_a?(String) || !/\ASIG[A-Z0-9]{1,16}\z/.match?(signal) || report["exit_code"] != -1)

      cause = report["stop_cause"]
      raise Invalid if report.key?("stop_cause") && !STOP_STATES.key?(cause)
      raise Invalid if cause == "cancelled" && !execution.cancel_operation_id?

      execution.update!(state: STOP_STATES.fetch(cause, "exited"), finished_at: parse_time(report["finished_at"]), exit_code: report["exit_code"], terminating_signal: signal)
    else
      allowed = event == "unknown" ? %w[queued running] : %w[queued]
      allowed += [ "not_started" ] if event == "not_started" && execution.cancel_operation_id? && !execution.v2_claim_receipt_id?
      raise Invalid unless fields == [ "reason" ] && allowed.include?(execution.state) && NO_START_REASONS.fetch(event, []).include?(report["reason"])
      raise Invalid if report["reason"] == "cancelled" && !execution.cancel_operation_id?

      execution.update!(state: event)
    end
  end

  def self.parse_time(value)
    raise Invalid unless value.is_a?(String) && value.bytesize <= 40

    Time.iso8601(value)
  rescue ArgumentError
    raise Invalid
  end

  def self.valid_output?(output)
    output.is_a?(Hash) && output.keys.sort == %w[stderr stdout] && output.values.all? do |stream|
      stream.is_a?(Hash) && stream.keys.sort == %w[capture_failed retained_bytes truncated] &&
        stream["retained_bytes"].is_a?(Integer) && stream["retained_bytes"].between?(0, WorkspaceExecution::MAX_REMOTE_OUTPUT_BYTES) &&
        [ true, false ].include?(stream["capture_failed"]) && [ true, false ].include?(stream["truncated"])
    end
  end

  def self.append_event!(execution, state, revision: nil)
    execution.workspace.append_event!("execution", { "execution" => execution.ref, "state" => state, "revision" => revision,
      "started_at" => execution.started_at, "finished_at" => execution.finished_at, "exit_code" => execution.exit_code })
  end

  private_class_method :observation_for, :queued_state, :admission_for, :check_generation!, :assigned_execution!, :with_session,
    :require_pilot!, :pilot_placement?, :executions_for, :cancellation_frames, :apply_report!, :parse_time, :valid_output?, :append_event!,
    :invocation!, :valid_text?, :valid_cwd?, :accepts_input?, :current_inputs!, :settle_input!, :input_frames,
    :cleanup_eligible, :unbound_offer?, :confirm_cleanup!
end
