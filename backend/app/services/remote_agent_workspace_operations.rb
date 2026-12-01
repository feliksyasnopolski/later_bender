class RemoteAgentWorkspaceOperations
  Invalid = RemoteAgentRuntime::Invalid
  RESULT_KEYS = %w[type kind generation workspace placement_id operation_id spec_hash status code stage byte_size sha256].freeze

  def self.offer(session, skip:)
    RemoteAgentRuntime.with_session(session) do |agent|
      next if agent.update_fence?

      placements = agent.remote_workspace_placements.joins(:workspace).where(executor: "native", workspaces: { user_id: agent.user_id })
      placement = placements.where(state: %w[pending preparing], operation_kind: "prepare", journal_id: [ nil, session.v2_journal_id ])
        .where.not(operation_id: skip).order(:id).first
      if placement
        placement.update!(state: "preparing", journal_id: session.v2_journal_id)
        workspace = placement.workspace
        spec = placement.spec.slice("resource_path").merge("credential_files" => workspace.credential_bindings.any? { |binding| binding["kind"] == "file" })
        next identity(session, placement, placement).merge("type" => "prepare_workspace", "spec" => spec)
      end

      operation = RemoteWorkspaceOperation.joins(workspace: :remote_workspace_placement)
        .where(workspaces: { state: "ready", user_id: agent.user_id }, remote_workspace_placements: { remote_agent_id: agent.id, executor: "native", state: "ready", journal_id: session.v2_journal_id })
        .where(kind: RemoteWorkspaceFiles::KINDS, state: %w[pending running]).where.not(operation_id: skip).order(:id).first
      next unless operation

      operation.update!(state: "running") if operation.state == "pending"
      identity(session, operation.workspace.remote_workspace_placement, operation).merge("type" => operation.kind).merge(RemoteWorkspaceFiles.offer(operation, agent))
    end
  end

  def self.result(session, message)
    RemoteAgentRuntime.with_session(session) do |agent|
      raise Invalid unless message["type"] == "workspace_operation_result" && message["generation"].eql?(session.generation) &&
        (message.keys - RESULT_KEYS).empty? && message.except("generation").values.all?(String)

      operation_id = message["operation_id"]
      raise Invalid unless /\AWSOP-[0-9a-f]{32}\z/.match?(operation_id) && RemoteAgentRuntime::UUID.match?(message["placement_id"])

      placement = agent.remote_workspace_placements.joins(:workspace).find_by(reporting_key: message["placement_id"], journal_id: session.v2_journal_id,
        workspaces: { ref: message["workspace"], user_id: agent.user_id })
      raise Invalid unless placement

      case message["kind"]
      when "prepare_workspace"
        raise Invalid unless message["spec_hash"] == placement.spec_hash

        # A destroy can supersede an in-flight prepare on this same journal.
        if placement.operation_kind == "prepare"
          raise Invalid unless operation_id == placement.operation_id

          prepare_result!(placement, message) if placement.state == "preparing"
        end
      when *RemoteWorkspaceFiles::KINDS
        operation = placement.workspace.remote_workspace_operations.find_by(operation_id:, kind: message["kind"], spec_hash: message["spec_hash"])
        raise Invalid unless operation

        RemoteWorkspaceFiles.accept_control!(operation, agent, message)
      else
        raise Invalid
      end

      { "type" => "workspace_operation_ack", "generation" => session.generation, "operation_id" => operation_id }
    end
  rescue ArgumentError, KeyError
    raise Invalid
  end

  def self.identity(session, placement, operation)
    { "generation" => session.generation, "journal_id" => session.v2_journal_id, "placement_id" => placement.reporting_key,
      "workspace" => placement.workspace.ref, "operation_id" => operation.operation_id, "spec_hash" => operation.spec_hash }
  end

  def self.prepare_result!(placement, message)
    workspace = placement.workspace
    case message.fetch("status")
    when "prepared"
      placement.update!(state: "ready", prepared_at: Time.current)
      workspace.update!(state: "ready", last_activity_at: Time.current)
      workspace.append_event!("workspace_prepared", {})
    when "failed"
      stage = message["stage"] == "materialize_workspace" ? "materialize_workspace" : "prepare"
      placement.update!(state: "failed", error_code: "workspace_prepare_failed", failure_stage: stage, error_message: "Native Workspace could not be prepared")
      workspace.update!(state: "failed", last_activity_at: Time.current)
      workspace.append_event!("workspace_failed", placement.failure_projection.merge("operation_id" => placement.operation_id))
    else
      raise Invalid
    end
  end

  private_class_method :identity, :prepare_result!
end
