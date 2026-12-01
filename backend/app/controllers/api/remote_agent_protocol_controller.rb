module Api
  class RemoteAgentProtocolController < ActionController::API
    require "base64"
    before_action :set_session, only: %i[heartbeat operations operation_result workspace_credentials workspace_file_download workspace_file_upload]

    def enroll
      payload = request_payload
      token = RemoteAgentEnrollmentToken.find_by(token_digest: RemoteAgentEnrollmentToken.digest(payload.fetch("enrollment_token")))
      raise ActiveRecord::RecordNotFound unless token

      attributes = normalized_advertisement(payload)
      public_key = decode_public_key(payload.fetch("public_key"))
      agent = nil
      token.transaction do
        token.consume!
        agent = token.user.remote_agents.create!(attributes.merge(public_key: public_key))
      end
      render json: { ref: agent.ref, name: agent.name, platform: agent.platform, architecture: agent.architecture, supported_executors: agent.supported_executors, capabilities: agent.capabilities }, status: :created
    rescue KeyError, ArgumentError, ActiveRecord::RecordInvalid
      render json: { error: { code: "validation_failed", message: "Invalid enrollment" } }, status: :unprocessable_content
    rescue ActiveRecord::RecordNotFound
      render json: { error: { code: "enrollment_invalid", message: "Enrollment token is invalid or expired" } }, status: :unprocessable_content
    end

    def challenge
      payload = request_payload
      agents = RemoteAgent.where(ref: payload.fetch("agent"), enabled: true, revoked_at: nil)
      if payload["public_key"].present?
        agents = agents.where(public_key: payload["public_key"])
      end
      agents = agents.limit(2)
      raise ActiveRecord::RecordNotFound unless agents.one?

      agent = agents.first
      nonce = SecureRandom.hex(32)
      challenge = RemoteAgentChallenge.issue!(remote_agent: agent, nonce:)
      render json: { challenge_id: challenge.challenge_id, nonce:, expires_at: challenge.expires_at, signed_bytes: RemoteAgentCrypto.signed_bytes(agent.ref, challenge.challenge_id, nonce, challenge.expires_at) }
    rescue KeyError
      render json: { error: { code: "validation_failed", message: "agent is required" } }, status: :unprocessable_content
    rescue ActiveRecord::RecordNotFound
      render json: { error: { code: "authentication_failed", message: "Agent authentication failed" } }, status: :unauthorized
    end

    def authenticate
      payload = request_payload
      challenge = RemoteAgentChallenge.find_by!(challenge_id: payload.fetch("challenge_id"))
      agent = challenge.remote_agent
      raise ActiveRecord::RecordNotFound unless agent.ref == payload.fetch("agent")
      reject_agent!(agent)
      nonce = payload.fetch("nonce")
      raise RemoteAgentCrypto::InvalidSignature unless Digest::SHA256.hexdigest(nonce) == challenge.nonce_digest

      challenge.consume!
      RemoteAgentCrypto.verify!(agent.public_key, payload.fetch("signature"), RemoteAgentCrypto.signed_bytes(agent.ref, challenge.challenge_id, nonce, challenge.expires_at))
      session, raw = RemoteAgentSession.issue!(remote_agent: agent)
      agent.update!(last_seen_at: Time.current)
      LiveEvents.publish(user: agent.user, type: "remote_agent.updated", ref: agent.ref)
      render json: { session_token: raw, ref: agent.ref, connected_at: session.connected_at, heartbeat_interval_seconds: 30 }
    rescue KeyError, ActiveRecord::RecordNotFound, RemoteAgentCrypto::InvalidSignature
      render json: { error: { code: "authentication_failed", message: "Agent authentication failed" } }, status: :unauthorized
    end

    def stream
      head :bad_request
    end

    def heartbeat
      payload = request_payload
      advertisement = normalized_advertisement(payload)
      was_online = @session.remote_agent.online?
      @session.heartbeat!(**advertisement.except(:name))
      LiveEvents.publish(user: @session.remote_agent.user, type: "remote_agent.updated", ref: @session.remote_agent.ref) unless was_online
      render json: { ref: @session.remote_agent.ref, last_seen_at: @session.reload.last_heartbeat_at, availability: "online" }
    rescue KeyError, ActiveRecord::RecordInvalid
      render json: { error: { code: "validation_failed", message: "Invalid heartbeat" } }, status: :unprocessable_content
    end

    def operations
      operations = @session.remote_agent.remote_workspace_placements.legacy
        .where(state: %w[pending preparing]).includes(:workspace).order(:created_at)
      operations.each { |placement| placement.update!(state: "preparing") if placement.state == "pending" }
      executions = WorkspaceExecution.joins(workspace: :remote_workspace_placement).merge(Workspace.legacy)
        .where(remote_workspace_placements: { remote_agent_id: @session.remote_agent.id }, state: "running")
        .where("workspace_executions.remote_start_accepted_at IS NULL OR workspace_executions.remote_next_poll_at IS NULL OR workspace_executions.remote_next_poll_at <= ?", Time.current)
        .includes(workspace: :remote_workspace_placement).order(:created_at)
      execution_operations = executions.map do |execution|
        placement = execution.workspace.remote_workspace_placement
        if execution.cancel_operation_id.present?
          placement.cancel_payload(execution)
        elsif execution.remote_start_accepted_at.present? && @session.remote_agent.capabilities["execution_status_poll"] == true
          execution.update!(remote_next_poll_at: 2.seconds.from_now)
          placement.execution_payload(execution).merge("type" => "poll_execution")
        else
          placement.execution_payload(execution)
        end
      end
      data_operations = RemoteWorkspaceOperation.joins(workspace: :remote_workspace_placement).merge(Workspace.legacy)
        .where(remote_workspace_placements: { remote_agent_id: @session.remote_agent.id }, state: %w[pending running]).includes(:workspace).order(:created_at)
      data_operations.each { |operation| operation.update!(state: "running") if operation.state == "pending" }
      render json: { operations: operations.map(&:prepare_payload) + data_operations.map { |operation| { "type" => operation.kind, "workspace" => operation.workspace.ref, "operation_id" => operation.operation_id, "spec_hash" => operation.spec_hash, "spec" => operation.spec } } + execution_operations }
    end

    def operation_result
      payload = request_payload
      remote_operation = RemoteWorkspaceOperation.joins(workspace: :remote_workspace_placement).merge(Workspace.legacy).where(operation_id: params[:operation_id], remote_workspace_placements: { remote_agent_id: @session.remote_agent.id }).first
      if remote_operation
        raise ArgumentError unless payload.fetch("operation_id") == remote_operation.operation_id
        raise ArgumentError unless payload.fetch("workspace") == remote_operation.workspace.ref && payload.fetch("spec_hash") == remote_operation.spec_hash
        result = payload.except("operation_id", "workspace", "spec_hash", "status")
        result["range"] = JSON.parse(result.delete("range_json")) if result["range_json"]
        remote_operation.update!(state: payload.fetch("status") == "failed" ? "failed" : "succeeded", result:, error_message: payload["message"])
        return render json: { operation_id: remote_operation.operation_id, workspace: remote_operation.workspace.ref, state: remote_operation.state }
      end

      placement = @session.remote_agent.remote_workspace_placements.legacy.find_by!(operation_id: params[:operation_id])
      raise ArgumentError unless payload.fetch("operation_id") == placement.operation_id
      raise ArgumentError unless payload.fetch("workspace") == placement.workspace.ref
      raise ArgumentError unless payload.fetch("spec_hash") == placement.spec_hash

      case payload.fetch("status")
      when "prepared"
        placement.with_lock do
          placement.update!(state: "ready", provider_workspace_ref: printable_value(payload["provider_workspace_ref"], 200), prepared_at: placement.prepared_at || Time.current, error_code: nil, failure_stage: nil, error_message: nil)
          placement.workspace.update!(state: "ready", last_activity_at: Time.current)
          placement.workspace.append_event!("workspace_prepared", {}) unless placement.workspace.workspace_events.exists?(kind: "workspace_prepared")
        end
      when "failed"
        message = printable_value(payload.fetch("message"), 500)
        placement.with_lock do
          placement.update!(state: "failed", error_code: printable_value(payload["code"], 80).presence || "workspace_prepare_failed", failure_stage: printable_value(payload["stage"], 80).presence || "prepare", error_message: message)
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
      render json: { operation_id: placement.operation_id, workspace: placement.workspace.ref, state: placement.state }
    rescue ActiveRecord::RecordNotFound
      executions = WorkspaceExecution.joins(workspace: :remote_workspace_placement).merge(Workspace.legacy).where(remote_workspace_placements: { remote_agent_id: @session.remote_agent.id })
      execution = executions.find_by(remote_operation_id: params[:operation_id]) || executions.find_by(cancel_operation_id: params[:operation_id])
      raise unless execution
      payload = request_payload
      raise ArgumentError unless payload.fetch("operation_id") == params[:operation_id] && payload.fetch("workspace") == execution.workspace.ref && payload.fetch("execution") == execution.ref
      raise ArgumentError unless payload.fetch("spec_hash") == execution.spec_hash
      apply_execution_result!(execution, payload)
      render json: { operation_id: params[:operation_id], workspace: execution.workspace.ref, execution: execution.ref, state: execution.state }
    rescue KeyError, ArgumentError, ActiveRecord::RecordInvalid
      render json: { error: { code: "validation_failed", message: "Invalid Workspace operation result" } }, status: :unprocessable_content
    rescue ActiveRecord::RecordNotFound
      render json: { error: { code: "operation_not_found", message: "Workspace operation was not found" } }, status: :not_found
    end

    def workspace_credentials
      workspace = @session.remote_agent.user.workspaces.legacy.find_by!(ref: params[:workspace_ref])
      raise ActiveRecord::RecordNotFound unless workspace.remote_workspace_placement&.remote_agent_id == @session.remote_agent.id
      if request.headers["X-Remote-Execution-Id"].present?
        execution = workspace.workspace_executions.find_by!(ref: request.headers["X-Remote-Execution-Id"])
        return render json: { credentials: JSON.parse(execution.secret_env_snapshot.to_s.presence || "{}") }
      end
      snapshot = JSON.parse(workspace.credential_snapshot.to_s.presence || "{}")
      render json: { credentials: snapshot.transform_values { |value| value["secret"] }.merge("__bindings" => workspace.credential_bindings) }
    end

    def workspace_file_download
      workspace = @session.remote_agent.user.workspaces.legacy.find_by!(ref: params[:workspace_ref])
      raise ActiveRecord::RecordNotFound unless workspace.remote_workspace_placement&.remote_agent_id == @session.remote_agent.id
      operation = workspace.remote_workspace_operations.find_by!(operation_id: request.headers["X-Remote-Operation-Id"])
      raise ActiveRecord::RecordNotFound unless operation.kind == "put_file" && operation.spec["file"] == params[:file_ref]
      shorthand, number = params[:file_ref].to_s.split("-F", 2)
      file = workspace.user.projects.where(shorthand: shorthand.to_s.upcase).joins(:stored_files).merge(StoredFile.where(number: number)).first!.stored_files.find_by!(number: number)
      send_data file.original.download, filename: file.filename, type: file.media_type, disposition: "attachment"
    end

    def workspace_file_upload
      workspace = @session.remote_agent.user.workspaces.legacy.find_by!(ref: params[:workspace_ref])
      raise ActiveRecord::RecordNotFound unless workspace.remote_workspace_placement&.remote_agent_id == @session.remote_agent.id
      operation = workspace.remote_workspace_operations.find_by!(operation_id: request.headers["X-Remote-Operation-Id"])
      raise ActiveRecord::RecordNotFound unless operation.kind == "promote_file"
      return render json: operation.result if operation.state == "succeeded"
      project = workspace.user.projects.find_by!(slug: operation.spec.fetch("project"))
      bytes = request.body.read
      expected_size = request.headers["X-Byte-Size"]
      expected_sha = request.headers["X-SHA256"]
      raise ArgumentError unless expected_size.to_i == bytes.bytesize && expected_sha.to_s == Digest::SHA256.hexdigest(bytes)
      file = StoredFileBytesCreator.call(project:, bytes:, filename: operation.spec["filename"] || File.basename(operation.spec.fetch("path")), media_type: operation.spec["media_type"], tags: operation.spec["tags"])
      operation.update!(state: "succeeded", result: { "ref" => file.ref, "filename" => file.filename, "media_type" => file.media_type, "byte_size" => file.byte_size, "sha256" => file.sha256 })
      render json: operation.result
    rescue KeyError, ArgumentError
      render json: { error: { code: "validation_failed", message: "Invalid transfer" } }, status: :unprocessable_content
    end

    private

    def apply_execution_result!(execution, payload)
      status = payload.fetch("status")
      execution.with_lock do
        return unless execution.state == "running"
        if payload["stdout_base64"]
          execution.stdout_data = bounded_output(payload["stdout_base64"])
        end
        if payload["stderr_base64"]
          execution.stderr_data = bounded_output(payload["stderr_base64"])
        end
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
        if changed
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
    end

    def bounded_output(value)
      decoded = Base64.strict_decode64(value.to_s)
      decoded.byteslice(0, WorkspaceExecution::MAX_REMOTE_OUTPUT_BYTES)
    rescue ArgumentError
      raise ArgumentError
    end

    def request_payload
      return JSON.parse(request.raw_post) if request.content_mime_type == Mime[:json]

      params.to_unsafe_h
    end

    def set_session
      @session = RemoteAgentSession.authenticate(request.headers["Authorization"].to_s.delete_prefix("Bearer "))
      valid = @session&.remote_agent&.enabled? && @session.remote_agent.revoked_at.nil? && !@session.remote_agent.execution_reporting_v2?
      return if valid

      render json: { error: { code: "authentication_required", message: "Authenticated Agent session required" } }, status: :unauthorized
    end

    def reject_agent!(agent)
      raise ActiveRecord::RecordNotFound unless agent.enabled? && agent.revoked_at.nil?
    end

    def decode_public_key(value)
      bytes = Base64.strict_decode64(value.to_s)
      raise ArgumentError unless bytes.bytesize == Ed25519::KEY_SIZE

      Base64.strict_encode64(Ed25519::VerifyKey.new(bytes).to_bytes)
    rescue ArgumentError, TypeError
      raise ArgumentError
    end

    def normalized_advertisement(payload)
      platform = payload.fetch("platform").to_s
      architecture = payload.fetch("architecture").to_s
      executors = Array(payload.fetch("supported_executors")).map(&:to_s).uniq
      capabilities = payload.fetch("capabilities", {})
      raise ArgumentError unless platform.match?(/\A[[:print:]]{1,80}\z/) && architecture.match?(/\A[[:print:]]{1,80}\z/)
      raise ArgumentError unless executors.length <= 2 && (executors - RemoteAgent::EXECUTORS).empty?
      raise ArgumentError unless capabilities.is_a?(Hash) && capabilities.length <= 32 && capabilities.all? { |key, value| key.to_s.match?(/\A[a-z0-9_.-]{1,64}\z/) && (value == true || value == false || value.is_a?(String) && value.bytesize <= 200) }

      { name: payload.fetch("name").to_s.match?(/\A[[:print:]]{1,120}\z/) ? payload.fetch("name").to_s : (raise ArgumentError), platform:, architecture:, supported_executors: executors, capabilities: }
    end

    def printable_value(value, max)
      return nil if value.nil?
      value = value.to_s
      raise ArgumentError unless value.match?("\\A[[:print:]]{1,#{max}}\\z")
      value
    end
  end
end
