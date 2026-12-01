class RemoteWorkspaceFiles
  KINDS = %w[put_file read_file promote_file].freeze
  MAX_READ_BYTES = 16.kilobytes
  MAX_READ_REPORT_BYTES = 128.kilobytes
  ERROR_MESSAGES = {
    "path_invalid" => "Invalid Workspace path",
    "path_not_found" => "Workspace path was not found",
    "path_not_file" => "Workspace path is not a regular file",
    "path_exists" => "Workspace path already exists",
    "invalid_range" => "Invalid line range",
    "invalid_cursor" => "Invalid file cursor",
    "invalid_format" => "Invalid file format",
    "not_text" => "Workspace file is not text",
    "file_too_large" => "Workspace file exceeds the transfer or read limit",
    "workspace_unavailable" => "Workspace file transfer failed"
  }.freeze

  def self.offer(operation, agent)
    spec = operation.spec.slice("path", "file", "byte_size", "sha256", "overwrite", "locator", "cursor", "format")
    spec["byte_size"] = spec["byte_size"].to_s if operation.kind == "put_file"
    spec["max_bytes"] = StoredFileIngestor::MAX_BYTES if operation.kind == "promote_file"
    { "spec" => spec, "transfer_grant" => encryptor.encrypt_and_sign(scope(operation, agent), expires_in: 15.minutes) }
  end

  def self.authorize!(session:, workspace_ref:, operation_id:, kind:, grant:)
    RemoteAgentRuntime.with_session(session) do |agent|
      workspace = agent.user.workspaces.find_by!(ref: workspace_ref)
      operation = workspace.remote_workspace_operations.find_by!(operation_id:, kind:)
      raise ActiveRecord::RecordNotFound unless ready?(workspace, agent, session.v2_journal_id) && operation.state.in?(%w[running succeeded])
      raise ActiveRecord::RecordNotFound unless encryptor.decrypt_and_verify(grant) == scope(operation, agent)

      operation
    end
  rescue ActiveSupport::MessageEncryptor::InvalidMessage
    raise ActiveRecord::RecordNotFound
  end

  def self.canonical_file!(operation, ref)
    spec = operation.spec
    raise ActiveRecord::RecordNotFound unless operation.state == "running" && spec["file"] == ref

    file = StoredFile.joins(:project).where(projects: { user_id: operation.workspace.user_id }).find(spec["stored_file_id"])
    raise ActiveRecord::RecordNotFound unless file.byte_size == spec["byte_size"] && file.sha256 == spec["sha256"]

    file
  end

  def self.accept_promotion!(operation, session, body, size_header, sha256)
    return if operation.state == "succeeded"
    raise ArgumentError unless size_header.match?(/\A\d{1,19}\z/) && sha256.match?(/\A[0-9a-f]{64}\z/)

    size = Integer(size_header, 10)
    raise ArgumentError if size > StoredFileIngestor::MAX_BYTES

    Tempfile.create("lb-workspace-promotion", binmode: true) do |temp|
      digest = Digest::SHA256.new
      received = 0
      while (chunk = body.read(64.kilobytes))
        received += chunk.bytesize
        raise ArgumentError if received > size

        digest.update(chunk)
        temp.write(chunk)
      end
      raise ArgumentError unless received == size && digest.hexdigest == sha256

      temp.rewind
      store_promotion!(operation, session, temp, size, sha256)
    end
  end

  def self.accept_read!(operation, session, body)
    return if operation.state == "succeeded"

    raw = body.read(MAX_READ_REPORT_BYTES + 1).to_s
    raise ArgumentError if raw.bytesize > MAX_READ_REPORT_BYTES

    result = JSON.parse(raw)
    raise ArgumentError unless result.is_a?(Hash) && result["data"].is_a?(String)

    data = case result["format"]
    when "text" then result["data"]
    when "base64" then Base64.strict_decode64(result["data"])
    else raise ArgumentError
    end
    chunk, total, cursor = result.values_at("chunk_byte_size", "total_byte_size", "next_cursor")
    raise ArgumentError unless chunk.is_a?(Integer) && chunk == data.bytesize && chunk <= MAX_READ_BYTES && total.is_a?(Integer) && total >= chunk
    raise ArgumentError if result["format"] == "text" && (!data.valid_encoding? || data.include?("\0"))
    raise ArgumentError unless cursor.nil? || (cursor.is_a?(String) && cursor.match?(/\A\d{1,19}\z/) && cursor.to_i < total)

    result = result.slice("format", "data", "chunk_byte_size", "total_byte_size", "next_cursor")
    result.merge!("path" => Pathname.new(operation.spec.fetch("path").delete_prefix("/workspace/")).cleanpath.to_s, "stream_complete" => cursor.nil?,
      "media_type" => result["format"] == "text" ? "text/plain" : "application/octet-stream")
    if (locator = operation.spec["locator"])
      raise ArgumentError unless cursor.nil? && result["format"] == "text"

      result.merge!("content" => data, "range" => locator.slice("start", "end").merge("kind" => "lines", "complete" => true))
    end
    finish_http!(operation, session) { operation.update!(state: "succeeded", result:) }
  end

  # WSS only acknowledges transport completion, stable errors and import integrity.
  def self.accept_control!(operation, agent, payload)
    workspace = operation.workspace
    workspace.with_lock do
      operation.reload
      return if operation.state.in?(%w[succeeded failed]) || !ready?(workspace, agent)
      raise ArgumentError unless operation.state == "running"

      case payload.fetch("status")
      when "failed"
        code = ERROR_MESSAGES.key?(payload["code"]) ? payload["code"] : "workspace_unavailable"
        operation.update!(state: "failed", result: { "code" => code }, error_message: ERROR_MESSAGES.fetch(code))
      when "succeeded"
        raise ArgumentError unless operation.kind == "put_file"

        spec = operation.spec
        if payload["byte_size"] != spec["byte_size"].to_s || payload["sha256"] != spec["sha256"]
          operation.update!(state: "failed", result: { "code" => "workspace_unavailable" }, error_message: "Workspace file import integrity acknowledgement was invalid")
        else
          result = spec.slice("file", "path", "byte_size", "sha256")
          operation.update!(state: "succeeded", result:)
          workspace.append_event!("file_imported", result)
        end
      else
        raise ArgumentError
      end
    end
  end

  def self.finish_http!(operation, session)
    RemoteAgentRuntime.with_session(session) do |agent|
      raise ActiveRecord::RecordNotFound unless ready?(operation.workspace.reload, agent, session.v2_journal_id)

      operation.reload
      return if operation.state == "succeeded"
      raise ActiveRecord::RecordNotFound unless operation.state == "running"

      yield
    end
  end

  def self.store_promotion!(operation, session, temp, size, sha256)
    spec = operation.spec
    filename = spec["filename"].presence || File.basename(spec.fetch("path"))
    blob = ActiveStorage::Blob.build_after_unfurling(io: temp, filename:, content_type: spec["media_type"])
    cleanup_on_rollback = false
    # Stage bytes before taking the Workspace lock. An ordinary attach(io:)
    # uploads after commit, which would expose a File before it has bytes.
    blob.upload_without_unfurling(temp)
    finish_http!(operation, session) do
      ActiveRecord::Base.current_transaction.after_rollback { blob.delete }
      cleanup_on_rollback = true
      promote!(operation, blob, filename, size, sha256)
    end
  ensure
    blob&.delete unless cleanup_on_rollback
  end

  def self.promote!(operation, blob, filename, size, sha256)
    workspace = operation.workspace
    spec = operation.spec
    project = workspace.user.projects.find(spec["project_id"])
    file = project.stored_files.new(filename:, media_type: blob.content_type, byte_size: size, sha256:)
    file.original.attach(blob)
    file.save!
    TagReconciler.call(file, spec["tags"]) if spec["tags"]
    result = { "ref" => file.ref, "filename" => file.filename, "media_type" => file.media_type, "byte_size" => size, "sha256" => sha256 }
    operation.update!(state: "succeeded", result:)
    workspace.append_event!("file_promoted", { "file" => file.ref, "path" => spec.fetch("path").delete_prefix("/workspace/"), "byte_size" => size, "sha256" => sha256 })
  end

  def self.scope(operation, agent)
    [ agent.id, operation.workspace_id, operation.operation_id, operation.kind, operation.spec_hash ]
  end

  def self.ready?(workspace, agent, journal_id = nil)
    placement = workspace.remote_workspace_placement
    workspace.state == "ready" && workspace.user_id == agent.user_id && placement&.remote_agent_id == agent.id && placement.executor == "native" &&
      placement.state == "ready" && (!journal_id || placement.journal_id == journal_id)
  end

  def self.encryptor
    key = Rails.application.key_generator.generate_key("remote-workspace-file-grant", ActiveSupport::MessageEncryptor.key_len)
    ActiveSupport::MessageEncryptor.new(key, serializer: :json)
  end

  private_class_method :scope, :ready?, :encryptor, :finish_http!, :store_promotion!, :promote!
end
