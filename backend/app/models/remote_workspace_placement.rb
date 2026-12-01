class RemoteWorkspacePlacement < ApplicationRecord
  belongs_to :workspace
  belongs_to :remote_agent

  STATES = %w[pending preparing ready failed cleanup_pending destroyed].freeze
  EXECUTORS = %w[native docker].freeze

  validates :executor, inclusion: { in: EXECUTORS }
  validates :state, inclusion: { in: STATES }
  validates :operation_id, :spec_hash, :spec, presence: true
  before_create { self.reporting_key ||= SecureRandom.uuid }

  def failure_projection
    { "code" => error_code.presence || "workspace_prepare_failed", "stage" => failure_stage.presence || "prepare", "message" => error_message.to_s.truncate(500) }
  end
end
