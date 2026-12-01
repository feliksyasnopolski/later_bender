module Api
  class RemoteAgentProtocolController < ActionController::API
    require "base64"
    before_action :set_session, only: %i[workspace_credentials workspace_file_download workspace_file_upload workspace_file_read]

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
      agents = RemoteAgent.where(ref: payload.fetch("agent"), public_key: payload.fetch("public_key"), enabled: true, revoked_at: nil).limit(2)
      raise ActiveRecord::RecordNotFound unless agents.one?

      agent = agents.first
      nonce = SecureRandom.hex(32)
      challenge = RemoteAgentChallenge.issue!(remote_agent: agent, nonce:)
      render json: { challenge_id: challenge.challenge_id, nonce:, expires_at: challenge.expires_at, signed_bytes: RemoteAgentCrypto.signed_bytes(agent.ref, challenge.challenge_id, nonce, challenge.expires_at) }
    rescue KeyError
      render json: { error: { code: "validation_failed", message: "agent and public_key are required" } }, status: :unprocessable_content
    rescue ActiveRecord::RecordNotFound
      render json: { error: { code: "authentication_failed", message: "Agent authentication failed" } }, status: :unauthorized
    end

    def authenticate
      payload = request_payload
      challenge = RemoteAgentChallenge.find_by!(challenge_id: payload.fetch("challenge_id"))
      agent = challenge.remote_agent
      raise ActiveRecord::RecordNotFound unless agent.ref == payload.fetch("agent")
      nonce = payload.fetch("nonce")
      raise RemoteAgentCrypto::InvalidSignature unless Digest::SHA256.hexdigest(nonce) == challenge.nonce_digest

      challenge.consume!
      RemoteAgentCrypto.verify!(agent.public_key, payload.fetch("signature"), RemoteAgentCrypto.signed_bytes(agent.ref, challenge.challenge_id, nonce, challenge.expires_at))
      session, raw = RemoteAgentSession.issue!(remote_agent: agent)
      render json: { session_token: raw, ref: agent.ref, connected_at: session.connected_at }
    rescue KeyError, ActiveRecord::RecordNotFound, RemoteAgentCrypto::InvalidSignature
      render json: { error: { code: "authentication_failed", message: "Agent authentication failed" } }, status: :unauthorized
    end

    def stream
      head :bad_request
    end

    def workspace_credentials
      raise ActiveRecord::RecordNotFound unless request.ssl?

      credentials = RemoteAgentRuntime.with_session(@session) do |agent|
        workspace = agent.user.workspaces.find_by!(ref: params[:workspace_ref])
        placement = workspace.remote_workspace_placement
        raise ActiveRecord::RecordNotFound unless placement&.remote_agent_id == agent.id && placement.journal_id == @session.v2_journal_id

        if request.headers["X-Remote-Execution-Id"].present?
          execution = workspace.workspace_executions.find_by!(ref: request.headers["X-Remote-Execution-Id"], v2_journal_id: @session.v2_journal_id, state: "queued")
          raise ActiveRecord::RecordNotFound unless placement.state == "ready" && workspace.state == "ready" && execution.v2_claim_receipt_id? && !execution.cancel_operation_id?

          next JSON.parse(execution.secret_env_snapshot.to_s.presence || "{}")
        end
        raise ActiveRecord::RecordNotFound unless placement.state.in?(%w[preparing ready])

        snapshot = JSON.parse(workspace.credential_snapshot.to_s.presence || "{}")
        snapshot.transform_values { |value| value["secret"] }.merge("__bindings" => workspace.credential_bindings)
      end
      response.headers["Cache-Control"] = "no-store"
      render json: { credentials: }
    rescue ActiveRecord::RecordNotFound, RemoteAgentRuntime::Unauthorized
      head :not_found
    end

    def workspace_file_download
      file = RemoteWorkspaceFiles.canonical_file!(file_transfer!("put_file"), params[:file_ref])
      blob = file.original.blob
      response.headers["Content-Type"] = "application/octet-stream"
      response.headers["Content-Length"] = file.byte_size.to_s
      response.headers["Cache-Control"] = "no-store"
      self.response_body = Enumerator.new { |stream| blob.download { |chunk| stream << chunk } }
    rescue ActiveRecord::RecordNotFound, RemoteAgentRuntime::Unauthorized
      head :not_found
    end

    def workspace_file_upload
      operation = file_transfer!("promote_file")
      RemoteWorkspaceFiles.accept_promotion!(operation, @session, request.body, request.headers["X-Byte-Size"].to_s, request.headers["X-SHA256"].to_s)
      head :no_content
    rescue ActiveRecord::RecordNotFound, RemoteAgentRuntime::Unauthorized
      head :not_found
    rescue ArgumentError, ActiveRecord::RecordInvalid
      render json: { error: { code: "validation_failed", message: "Invalid transfer" } }, status: :unprocessable_content
    end

    def workspace_file_read
      RemoteWorkspaceFiles.accept_read!(file_transfer!("read_file"), @session, request.body)
      head :no_content
    rescue ActiveRecord::RecordNotFound, RemoteAgentRuntime::Unauthorized
      head :not_found
    rescue ArgumentError, JSON::ParserError
      render json: { error: { code: "validation_failed", message: "Invalid transfer" } }, status: :unprocessable_content
    end

    private

    def file_transfer!(kind)
      raise ActiveRecord::RecordNotFound unless request.ssl?
      raise ArgumentError unless request.get? || request.media_type == "application/octet-stream"

      RemoteWorkspaceFiles.authorize!(session: @session, workspace_ref: params[:workspace_ref], kind:,
        operation_id: request.headers["X-Remote-Operation-Id"], grant: request.headers["X-Remote-File-Grant"].to_s)
    end

    def request_payload
      return JSON.parse(request.raw_post) if request.content_mime_type == Mime[:json]

      params.to_unsafe_h
    end

    def set_session
      @session = RemoteAgentSession.authenticate(request.headers["Authorization"].to_s.delete_prefix("Bearer "))
      valid = @session&.remote_agent&.enabled? && @session.remote_agent.revoked_at.nil?
      return if valid

      render json: { error: { code: "authentication_required", message: "Authenticated Agent session required" } }, status: :unauthorized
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
  end
end
