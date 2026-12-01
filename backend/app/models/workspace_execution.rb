class WorkspaceExecution < ApplicationRecord
  belongs_to :workspace
  has_many :remote_execution_reports
  MAX_REMOTE_OUTPUT_BYTES = 1.megabyte
  STATES = %w[running exited timed_out cancelled failed_to_start lost].freeze
  V2_STATES = %w[queued running exited failed_to_start not_started unknown].freeze
  validates :ref, :state, :stdout_handle, :stderr_handle, presence: true
  validates :state, inclusion: { in: ->(execution) { execution.workspace&.remote_protocol_version == 2 ? V2_STATES : STATES } }
  validates :started_at, presence: true, unless: -> { workspace&.remote_protocol_version == 2 }

  encrypts :secret_env_snapshot

  def failure_projection
    return nil if error_code.blank?

    { "code" => error_code, "stage" => failure_stage, "message" => error_message.to_s.truncate(500) }
  end
end
