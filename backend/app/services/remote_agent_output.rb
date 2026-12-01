class RemoteAgentOutput
  CHUNK_BYTES = 8.kilobytes
  IDENTITY = %w[generation execution_id stream].freeze
  BASE_FIELDS = IDENTITY + %w[type placement_id start_command_id spec_hash]
  DIGEST = /\A[0-9a-f]{64}\z/

  # Called inside the authenticated Agent transaction. The execution row lock
  # also keeps bytea and stream receipts consistent with readers' snapshots.
  def self.ingest(execution, frame)
    stream = frame["stream"]
    raise RemoteAgentRuntime::Invalid unless %w[output_chunk output_end].include?(frame["type"]) && %w[stdout stderr].include?(stream) && execution.started_at?

    execution.with_lock do
      identity = frame.slice(*IDENTITY).merge("type" => "output_ack", "part" => frame.fetch("type"))
      bytes = execution.public_send("#{stream}_data").to_s.b
      receipt = execution.v2_output_receipts[stream]
      if WorkspaceExecution::REMOTE_FINISHED_STATES.include?(execution.state)
        manifest = execution.remote_execution_reports.order(revision: :desc).first&.evidence&.dig("output", stream)
      end
      if frame["type"] == "output_chunk"
        append(execution, frame, identity, stream, bytes, receipt, manifest)
      else
        finish(execution, frame, identity, stream, bytes, receipt, manifest)
      end
    end
  end

  def self.append(execution, frame, identity, stream, bytes, receipt, manifest)
    offset = frame["offset"]
    data = frame["data"]
    raise RemoteAgentRuntime::Invalid unless (frame.keys - BASE_FIELDS).sort == %w[data offset] && offset.is_a?(Integer) && offset >= 0 &&
      data.is_a?(String) && data.bytesize <= 4 * (CHUNK_BYTES + 2).div(3)

    chunk = Base64.strict_decode64(data)
    raise RemoteAgentRuntime::Invalid unless chunk.bytesize.between?(1, CHUNK_BYTES) && offset + chunk.bytesize <= WorkspaceExecution::MAX_REMOTE_OUTPUT_BYTES

    ack = identity.merge("offset" => offset, "byte_count" => chunk.bytesize)
    size = bytes.bytesize
    return ack.merge("disposition" => "gap", "next_offset" => size) if offset > size

    overlap = [ size - offset, chunk.bytesize ].min
    return ack.merge("disposition" => "conflict") unless bytes.byteslice(offset, overlap) == chunk.byteslice(0, overlap)
    if overlap < chunk.bytesize
      limit = manifest&.fetch("retained_bytes") || WorkspaceExecution::MAX_REMOTE_OUTPUT_BYTES
      return ack.merge("disposition" => "conflict") if receipt || execution.state == "unknown" || offset + chunk.bytesize > limit

      bytes << chunk.byteslice(overlap..)
      execution.update!("#{stream}_data" => bytes)
    end
    ack.merge("disposition" => "committed", "next_offset" => bytes.bytesize)
  rescue ArgumentError
    raise RemoteAgentRuntime::Invalid
  end

  def self.finish(execution, frame, identity, stream, bytes, receipt, manifest)
    result = frame.slice("status", "sha256")
    case result["status"]
    when "complete"
      raise RemoteAgentRuntime::Invalid unless (frame.keys - BASE_FIELDS).sort == %w[sha256 status] && result["sha256"].is_a?(String) && DIGEST.match?(result["sha256"])
    when "unavailable"
      raise RemoteAgentRuntime::Invalid unless (frame.keys - BASE_FIELDS) == [ "status" ]
    else
      raise RemoteAgentRuntime::Invalid
    end
    raise RemoteAgentRuntime::Invalid unless manifest

    ack = identity.merge(result)
    return ack.merge("disposition" => receipt == result ? "committed" : "settled") if receipt

    if result["status"] == "complete" && (manifest.fetch("capture_failed") || manifest.fetch("retained_bytes") != bytes.bytesize || Digest::SHA256.hexdigest(bytes) != result["sha256"])
      return ack.merge("disposition" => "conflict")
    end

    execution.update!(v2_output_receipts: execution.v2_output_receipts.merge(stream => result))
    ack.merge("disposition" => "committed")
  end

  private_class_method :append, :finish
end
