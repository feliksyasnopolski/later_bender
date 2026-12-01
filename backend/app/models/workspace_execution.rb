class WorkspaceExecution < ApplicationRecord
  belongs_to :workspace
  has_many :remote_execution_reports
  MAX_REMOTE_OUTPUT_BYTES = 1.megabyte
  STATES = %w[running exited timed_out cancelled failed_to_start lost].freeze
  V2_FINISHED_STATES = %w[exited timed_out cancelled].freeze
  V2_OUTPUT_PENDING_STATES = (%w[queued running] + V2_FINISHED_STATES).freeze
  V2_STATES = (V2_OUTPUT_PENDING_STATES + %w[failed_to_start not_started unknown]).freeze
  scope :readable, -> { joins(:workspace).where("workspaces.remote_protocol_version = 1 OR (workspaces.remote_protocol_version = 2 AND workspace_executions.started_at IS NOT NULL)") }
  validates :ref, :state, :stdout_handle, :stderr_handle, presence: true
  validates :state, inclusion: { in: ->(execution) { execution.reporting_v2? ? V2_STATES : STATES } }
  validates :started_at, presence: true, unless: :reporting_v2?

  encrypts :secret_env_snapshot

  def reporting_v2? = workspace&.remote_protocol_version == 2

  # V1 clients already understand a started execution whose outcome is lost.
  # Queued/prespawn v2 executions stay outside that public read contract.
  def public_state = reporting_v2? && state == "unknown" ? "lost" : state

  def output_delivery(stream)
    return state == "running" ? "pending" : "complete" unless reporting_v2?

    receipt = v2_output_receipts[stream.to_s]
    return receipt.fetch("status") if receipt

    V2_OUTPUT_PENDING_STATES.include?(state) ? "pending" : "unavailable"
  end

  def failure_projection
    return nil if error_code.blank?

    { "code" => error_code, "stage" => failure_stage, "message" => error_message.to_s.truncate(500) }
  end
end
