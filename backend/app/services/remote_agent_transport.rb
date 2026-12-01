class RemoteAgentTransport
  def self.operations(session)
    with_session(session) do |agent|
      { "operations" => agent.update_fence? ? drain_polls(agent) : dispatch(agent) }
    end
  end

  def self.update_target(session, installed)
    RemoteAgentReleaseTarget.frame(session, installed, &method(:with_session))
  end

  def self.record_update_status!(session, message)
    with_session(session) { |agent| RemoteAgentReleaseTarget.observe!(agent, session, message) }
  end

  def self.with_session(session)
    RemoteAgent.transaction do
      agent = RemoteAgent.lock.find(session.remote_agent_id)
      current_agent!(RemoteAgentSession.find(session.id), agent)
      yield agent
    end
  end

  def self.dispatch(agent)
    placements = agent.remote_workspace_placements.legacy
      .where(state: %w[pending preparing]).includes(:workspace).order(:created_at)
    placements.each { |placement| placement.update!(state: "preparing") if placement.state == "pending" }
    executions = running_executions(agent)
      .where("workspace_executions.remote_start_accepted_at IS NULL OR workspace_executions.remote_next_poll_at IS NULL OR workspace_executions.remote_next_poll_at <= ?", Time.current)
      .includes(workspace: :remote_workspace_placement).order(:created_at)
    data_operations = RemoteWorkspaceOperation.joins(workspace: :remote_workspace_placement).merge(Workspace.legacy)
      .where(remote_workspace_placements: { remote_agent_id: agent.id }, state: %w[pending running])
    files = data_operations.where(kind: RemoteWorkspaceFiles::KINDS, workspaces: { state: "ready" }, remote_workspace_placements: { executor: "native", state: "ready" })
    data_operations = data_operations.where.not(kind: RemoteWorkspaceFiles::KINDS)
    data_operations = data_operations.or(files) if agent.capabilities["https_workspace_files"] == true
    data_operations = data_operations.includes(:workspace).order(:created_at)
    placements.map(&:prepare_payload) + data_operations.map { |operation|
      operation.update!(state: "running") if operation.state == "pending"
      payload = { "type" => operation.kind, "workspace" => operation.workspace.ref, "operation_id" => operation.operation_id, "spec_hash" => operation.spec_hash }
      payload.merge(RemoteWorkspaceFiles::KINDS.include?(operation.kind) ? RemoteWorkspaceFiles.offer(operation, agent) : { "spec" => operation.spec })
    } + executions.map { |execution|
      placement = execution.workspace.remote_workspace_placement
      if execution.cancel_operation_id.present?
        placement.cancel_payload(execution)
      elsif execution.remote_start_accepted_at.present? && agent.capabilities["execution_status_poll"] == true
        execution.update!(remote_next_poll_at: 2.seconds.from_now)
        placement.execution_payload(execution).merge("type" => "poll_execution")
      else
        placement.execution_payload(execution)
      end
    }
  end

  def self.running_executions(agent)
    WorkspaceExecution.joins(workspace: :remote_workspace_placement).merge(Workspace.legacy)
      .where(remote_workspace_placements: { remote_agent_id: agent.id }, state: "running")
  end

  def self.drain_polls(agent)
    return [] unless agent.capabilities["execution_status_poll"] == true

    # Only observe starts whose acceptance is already durable. Replaying a
    # start, cancellation, placement or file command could apply a side effect.
    running_executions(agent).where.not(remote_start_accepted_at: nil)
      .where("remote_next_poll_at IS NULL OR remote_next_poll_at <= ?", Time.current)
      .includes(workspace: :remote_workspace_placement).map do |execution|
        execution.update!(remote_next_poll_at: 2.seconds.from_now)
        execution.workspace.remote_workspace_placement.execution_payload(execution).except("spec").merge("type" => "poll_execution")
      end
  end

  def self.heartbeat(session, advertisement)
    current_agent!(session)
    session.heartbeat!(**advertisement.except(:name))
    { "ref" => session.remote_agent.ref, "last_seen_at" => session.reload.last_heartbeat_at, "availability" => "online" }
  end

  def self.result(session, operation_id, payload)
    agent = current_agent!(session)
    raise ArgumentError unless payload.fetch("operation_id") == operation_id

    placement = agent.remote_workspace_placements.legacy.find_by(operation_id:)
    if placement
      raise ArgumentError unless payload.fetch("workspace") == placement.workspace.ref
      raise ArgumentError unless payload.fetch("spec_hash") == placement.spec_hash
      apply_placement_result!(placement, payload)
      return { "operation_id" => operation_id, "workspace" => placement.workspace.ref, "state" => placement.state }
    end

    remote_operation = RemoteWorkspaceOperation.joins(workspace: :remote_workspace_placement).merge(Workspace.legacy)
      .where(operation_id:, remote_workspace_placements: { remote_agent_id: agent.id }).first
    if remote_operation
      raise ArgumentError unless payload.fetch("workspace") == remote_operation.workspace.ref
      raise ArgumentError unless payload.fetch("spec_hash") == remote_operation.spec_hash
      apply_data_result!(remote_operation, agent, payload)
      return { "operation_id" => operation_id, "workspace" => remote_operation.workspace.ref, "state" => remote_operation.state }
    end

    executions = WorkspaceExecution.joins(workspace: :remote_workspace_placement).merge(Workspace.legacy)
      .where(remote_workspace_placements: { remote_agent_id: agent.id })
    execution = executions.find_by(remote_operation_id: operation_id) || executions.find_by(cancel_operation_id: operation_id)
    raise ActiveRecord::RecordNotFound unless execution
    raise ArgumentError unless payload.fetch("workspace") == execution.workspace.ref
    raise ArgumentError unless payload.fetch("execution") == execution.ref
    raise ArgumentError unless payload.fetch("spec_hash") == execution.spec_hash
    apply_execution_result!(execution, payload)
    { "operation_id" => operation_id, "workspace" => execution.workspace.ref, "execution" => execution.ref, "state" => execution.state }
  end

  def self.apply_data_result!(operation, agent, payload)
    return RemoteWorkspaceFiles.accept_control!(operation, agent, payload) if RemoteWorkspaceFiles::KINDS.include?(operation.kind)

    result = payload.except("operation_id", "workspace", "spec_hash", "status")
    operation.update!(state: payload.fetch("status") == "failed" ? "failed" : "succeeded", result:, error_message: payload["message"])
  end

  def self.current_agent!(session, agent = nil)
    agent ||= session.reload.remote_agent
    raise SecurityError unless session.disconnected_at.nil? && agent.enabled? && agent.revoked_at.nil? && !agent.execution_reporting_v2? && session.generation == agent.session_generation
    agent
  end

  def self.apply_placement_result!(placement, payload)
    case payload.fetch("status")
    when "prepared"
      placement.with_lock do
        placement.update!(state: "ready", provider_workspace_ref: printable_value(payload["provider_workspace_ref"], 200), prepared_at: placement.prepared_at || Time.current, error_code: nil, failure_stage: nil, error_message: nil)
        placement.workspace.update!(state: "ready", last_activity_at: Time.current)
        placement.workspace.append_event!("workspace_prepared", {}) unless placement.workspace.workspace_events.exists?(kind: "workspace_prepared")
      end
    when "failed"
      placement.with_lock do
        placement.update!(state: "failed", error_code: printable_value(payload["code"], 80).presence || "workspace_prepare_failed", failure_stage: printable_value(payload["stage"], 80).presence || "prepare", error_message: printable_value(payload.fetch("message"), 500))
        placement.workspace.update!(state: "failed", last_activity_at: Time.current)
        unless placement.workspace.workspace_events.exists?(kind: "workspace_failed", payload: { "operation_id" => placement.operation_id })
          placement.workspace.append_event!("workspace_failed", placement.failure_projection.merge("operation_id" => placement.operation_id))
        end
      end
    when "destroyed"
      raise ArgumentError unless placement.operation_kind == "destroy"
      placement.with_lock do
        placement.update!(state: "destroyed", prepared_at: nil)
        placement.workspace.destroy!
      end
    else
      raise ArgumentError
    end
  end

  def self.apply_execution_result!(execution, payload)
    status = payload.fetch("status")
    execution.with_lock do
      return unless execution.state == "running"
      execution.stdout_data = bounded_output(payload["stdout_base64"]) if payload["stdout_base64"]
      execution.stderr_data = bounded_output(payload["stderr_base64"]) if payload["stderr_base64"]
      execution.finished_at = Time.current if %w[exited timed_out cancelled failed lost].include?(status)
      execution.state = status == "failed" ? "failed_to_start" : status if %w[running exited timed_out cancelled failed lost].include?(status)
      execution.remote_start_accepted_at ||= Time.current if status == "running"
      if status == "failed"
        execution.error_code = printable_value(payload["code"], 80).presence || "execution_start_failed"
        execution.failure_stage = printable_value(payload["stage"], 80).presence || "process_start"
        execution.error_message = printable_value(payload["message"], 500).presence || "Native execution could not start"
      end
      execution.exit_code = payload["exit_code"] if payload.key?("exit_code")
      execution.terminating_signal = printable_value(payload["terminating_signal"], 80) if payload.key?("terminating_signal")
      changed = execution.state_changed?
      execution.save!
      next unless changed
      execution.workspace.append_event!("execution", {
        "execution" => execution.ref, "invocation" => execution.invocation, "cwd" => execution.cwd,
        "secret_env_names" => execution.secret_env_names, "started_at" => execution.started_at,
        "finished_at" => execution.finished_at, "requested_timeout_seconds" => execution.requested_timeout_seconds,
        "state" => execution.state, "exit_code" => execution.exit_code, "terminating_signal" => execution.terminating_signal,
        "failure" => execution.failure_projection,
        "stdout_preview" => { "format" => "base64", "data" => "", "total_byte_size" => execution.stdout_data.to_s.bytesize, "inline_complete" => execution.state != "running" },
        "stderr_preview" => { "format" => "base64", "data" => "", "total_byte_size" => execution.stderr_data.to_s.bytesize, "inline_complete" => execution.state != "running" }
      })
    end
  end

  def self.bounded_output(value)
    decoded = Base64.strict_decode64(value.to_s)
    decoded.byteslice(0, WorkspaceExecution::MAX_REMOTE_OUTPUT_BYTES)
  rescue ArgumentError
    raise ArgumentError
  end

  def self.printable_value(value, max)
    return nil if value.nil?
    value = value.to_s
    raise ArgumentError unless value.match?("\\A[[:print:]]{1,#{max}}\\z")
    value
  end

  private_class_method :with_session, :dispatch, :running_executions, :drain_polls, :apply_placement_result!, :apply_execution_result!, :bounded_output, :printable_value
end
