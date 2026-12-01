class RemoteWorkspacePlacement < ApplicationRecord
  belongs_to :workspace
  belongs_to :remote_agent

  scope :legacy, -> { joins(:workspace).merge(Workspace.legacy) }

  STATES = %w[pending preparing ready failed cleanup_pending destroyed].freeze
  EXECUTORS = %w[native docker].freeze

  validates :executor, inclusion: { in: EXECUTORS }
  validates :state, inclusion: { in: STATES }
  validates :operation_id, :spec_hash, :spec, presence: true

  def prepare_payload
    {
      "type" => self.operation_kind == "destroy" ? "destroy_workspace" : "prepare_workspace",
      "workspace" => workspace.ref,
      "operation_id" => operation_id,
      "executor" => executor,
      "spec" => spec,
      "spec_hash" => spec_hash,
      "expires_at" => workspace.expires_at&.iso8601
    }
  end

  def execution_payload(execution)
    {
      "type" => "start_execution",
      "workspace" => workspace.ref,
      "operation_id" => execution.remote_operation_id,
      "execution" => execution.ref,
      "executor" => executor,
      "spec_hash" => execution.spec_hash,
      "spec" => execution.remote_spec
    }
  end

  def cancel_payload(execution)
    {
      "type" => "cancel_execution",
      "workspace" => workspace.ref,
      "operation_id" => execution.cancel_operation_id,
      "execution" => execution.ref,
      "executor" => executor,
      "spec_hash" => execution.spec_hash
    }
  end

  def replace_operation!(kind:)
    update!(operation_kind: kind, operation_id: "WSOP-#{SecureRandom.hex(16)}", state: "pending", error_code: nil, failure_stage: nil, error_message: nil)
  end

  def failure_projection
    { "code" => error_code.presence || "workspace_prepare_failed", "stage" => failure_stage.presence || "prepare", "message" => error_message.to_s.truncate(500) }
  end
end
