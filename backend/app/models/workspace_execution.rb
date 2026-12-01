class WorkspaceExecution < ApplicationRecord
  belongs_to :workspace
  has_many :remote_execution_reports
  MAX_REMOTE_OUTPUT_BYTES = 1.megabyte
  STATES = %w[running exited timed_out cancelled failed_to_start lost].freeze
  REMOTE_FINISHED_STATES = %w[exited timed_out cancelled].freeze
  OUTPUT_PENDING_STATES = (%w[queued running] + REMOTE_FINISHED_STATES).freeze
  validates :ref, :state, :stdout_handle, :stderr_handle, presence: true
  validates :state, inclusion: { in: STATES + %w[queued not_started unknown] }

  encrypts :secret_env_snapshot

  def public_state
    current = observed_state
    case current
    when "unknown" then "lost"
    when "not_started" then cancel_operation_id? ? "cancelled" : "failed_to_start"
    else current
    end
  end

  def observed_state
    state == "queued" ? RemoteAgentRuntime.queued_state(self) : state
  end

  def output_delivery(stream)
    receipt = v2_output_receipts[stream.to_s]
    return receipt.fetch("status") if receipt

    OUTPUT_PENDING_STATES.include?(observed_state) ? "pending" : "unavailable"
  end

  def failure_projection
    return nil if error_code.blank?

    { "code" => error_code, "stage" => failure_stage, "message" => error_message.to_s.truncate(500) }
  end
end
