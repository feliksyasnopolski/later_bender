class RemoteAgentV2
  class Unauthorized < StandardError; end
  class Invalid < StandardError; end

  ADMISSION_WINDOW = 20.seconds
  OBSERVATION_WINDOW = 15.seconds
  BATCH_SIZE = 4
  MAX_ACTIVE = 8
  MAX_PILOT_EXECUTIONS = 128 # Retained claims are not garbage-collected in this slice.
  MAX_SPEC_BYTES = 4096
  UUID = /\A[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}\z/
  REPORT_KEYS = %w[type generation report_id execution_id placement_id start_command_id spec_hash revision event].freeze
  NO_START_REASONS = { "not_started" => %w[lease_expired], "failed_to_start" => %w[spawn_failed capture_open_failed], "unknown" => %w[agent_restarted wait_unconfirmed] }.freeze

  # Pilot enrollment and admission are operator-only. The public Workspace API
  # scopes to v1; this slice has no public v2 create/read or lifecycle endpoints.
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
        raise Invalid unless agent.supported_executors.include?("native") && agent.platform == "linux"

        workspace = agent.user.workspaces.create!(remote_protocol_version: 2, state: "ready", environment: agent.platform,
          architecture: agent.architecture, os_name: agent.platform, os_version: "unknown", shell: "/bin/sh", last_activity_at: Time.current)
        workspace.create_remote_workspace_placement!(remote_agent: agent, executor: "native", state: "ready",
          reporting_key: SecureRandom.uuid, operation_id: "WSOP-#{SecureRandom.hex(16)}", spec: { "protocol" => 2 }, spec_hash: Digest::SHA256.hexdigest("v2"))
      end
    end
  end

  def self.submit!(placement, argv:)
    spec_json = JSON.generate("argv" => argv)
    raise Invalid unless argv.is_a?(Array) && argv.size.between?(1, 64) && argv.all? { |arg| arg.is_a?(String) && !arg.include?("\0") } &&
      argv.first.start_with?("/") && spec_json.bytesize <= MAX_SPEC_BYTES

    agent = placement.remote_agent
    agent.with_lock do
      require_pilot!(agent)
      placement.reload
      workspace = placement.workspace
      raise Invalid unless pilot_placement?(placement, agent)
      executions = executions_for(agent)
      raise Invalid if executions.count >= MAX_PILOT_EXECUTIONS

      active = executions.where(state: %w[queued running])
      raise Invalid if active.where("workspace_executions.state = 'running' OR v2_admit_before > ?", Time.current).count >= MAX_ACTIVE

      workspace.with_lock do
        ref = "WSE-#{SecureRandom.hex(12)}"
        execution = workspace.workspace_executions.create!(ref:, sequence: workspace.workspace_executions.maximum(:sequence).to_i + 1,
          state: "queued", invocation: { "kind" => "argv", "argv" => argv }, remote_spec: { "spec_json" => spec_json },
          spec_hash: Digest::SHA256.hexdigest(spec_json), remote_operation_id: "WSOP-#{SecureRandom.hex(16)}",
          v2_admit_before: ADMISSION_WINDOW.from_now, stdout_handle: "#{ref}:stdout", stderr_handle: "#{ref}:stderr")
        append_event!(execution, "queued")
        execution
      end
    end
  end

  def self.attach!(session)
    with_session(session, attached: false) do
      raise Unauthorized if session.v2_connected_at?

      session.update!(v2_connected_at: Time.current)
    end
  end

  def self.heartbeat!(session)
    with_session(session) { session.update!(last_heartbeat_at: Time.current) }
  end

  def self.disconnect!(session)
    with_session(session) { session.update!(disconnected_at: Time.current) }
  rescue Unauthorized, ActiveRecord::RecordNotFound
    # Reauthentication or revocation already retired this session.
  end

  def self.commands(session)
    with_session(session) do |agent|
      now = Time.current
      executions_for(agent).where(state: "queued", v2_offered_at: nil).where("v2_admit_before > ?", now)
        .includes(workspace: :remote_workspace_placement).order(:id).limit(BATCH_SIZE).map do |execution|
          # A committed offer is potentially delivered, even if the socket dies
          # before it actually writes. It is never reissued in this slice.
          execution.update!(v2_offered_at: now)
          { "type" => "command", "kind" => "start_execution", "generation" => session.generation,
            "execution_id" => execution.ref, "command_id" => execution.remote_operation_id, "spec_hash" => execution.spec_hash,
            "placement_id" => execution.workspace.remote_workspace_placement.reporting_key,
            "spec_json" => execution.remote_spec.fetch("spec_json"), "offered_at" => now.iso8601(6), "admit_before" => execution.v2_admit_before.iso8601(6) }
        end
    end
  end

  def self.ingest(session, message)
    with_session(session) do |agent|
      raise Unauthorized unless message["generation"].is_a?(Integer) && message["generation"] == session.generation
      raise Invalid unless message["type"] == "report" && message["execution_id"].is_a?(String)

      execution = executions_for(agent).find_by(ref: message["execution_id"])
      raise Invalid unless execution&.v2_offered_at && message["report_id"].is_a?(String) && UUID.match?(message["report_id"]) &&
        execution.workspace.remote_workspace_placement.reporting_key == message["placement_id"] &&
        execution.remote_operation_id == message["start_command_id"] && execution.spec_hash == message["spec_hash"]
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

      apply_report!(execution, message)
      reports.create!(revision:, report_id: message["report_id"], received_generation: session.generation, evidence:)
      append_event!(execution, execution.state, revision:)
      identity.merge("type" => "report_ack", "disposition" => "committed")
    end
  end

  def self.projection(execution)
    execution.with_lock do
      report = execution.remote_execution_reports.order(revision: :desc).first
      state, observation = observation_for(execution, report)
      output = report&.evidence&.fetch("output", nil)
      pending = %w[queued running].include?(state) || output&.values&.none? { |stream| stream.fetch("capture_failed") }
      { state:, observation:, started_at: execution.started_at, finished_at: execution.finished_at, exit_code: execution.exit_code,
        revision: report&.revision, last_observed_at: report&.created_at, output:, output_delivery: pending ? "pending" : "unavailable" }
    end
  end

  def self.observation_for(execution, report)
    state = execution.state
    observation = case state
    when "queued"
      if execution.v2_admit_before <= Time.current
        state = execution.v2_offered_at ? "unknown" : "not_started"
      end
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
      .where(workspaces: { remote_protocol_version: 2, user_id: agent.user_id, state: "ready" },
        remote_workspace_placements: { remote_agent_id: agent.id, executor: "native", state: "ready" }).where.not(remote_workspace_placements: { reporting_key: nil })
  end

  def self.apply_report!(execution, report)
    event = report.fetch("event", nil)
    fields = report.keys - REPORT_KEYS
    case event
    when "started"
      raise Invalid unless fields == [ "started_at" ] && execution.state == "queued"

      execution.update!(state: "running", started_at: parse_time(report["started_at"]))
    when "finished"
      raise Invalid unless fields.sort == %w[exit_code finished_at output] && execution.state == "running" &&
        report["exit_code"].is_a?(Integer) && report["exit_code"].between?(-1, 2_147_483_647) && valid_output?(report["output"])

      execution.update!(state: "exited", finished_at: parse_time(report["finished_at"]), exit_code: report["exit_code"])
    else
      allowed = event == "unknown" ? %w[queued running] : %w[queued]
      raise Invalid unless fields == [ "reason" ] && allowed.include?(execution.state) && NO_START_REASONS.fetch(event, []).include?(report["reason"])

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

  private_class_method :observation_for, :with_session, :require_pilot!, :pilot_placement?, :executions_for, :apply_report!, :parse_time, :valid_output?, :append_event!
end
