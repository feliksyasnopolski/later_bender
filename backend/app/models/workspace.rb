class Workspace < ApplicationRecord
  belongs_to :user
  has_many :workspace_executions, dependent: :delete_all
  has_many :workspace_events, dependent: :delete_all
  has_one :remote_workspace_placement, dependent: :destroy
  has_many :remote_workspace_operations, dependent: :delete_all

  encrypts :credential_snapshot

  before_validation :assign_public_identity, on: :create

  STATES = %w[starting ready stopping failed].freeze
  validates :ref, :environment, :architecture, :os_name, :os_version, :shell, :workspace_root, :state, presence: true
  validates :state, inclusion: { in: STATES }
  validates :public_number, numericality: { only_integer: true, greater_than: 0 }, presence: true

  def self.find_by_public_ref(ref)
    where(ref:).or(where(legacy_ref: ref)).first
  end

  def self.hosted_attributes(result, payload)
    {
      label: payload["label"], state: result.fetch("state", "ready"),
      environment: result.fetch("environment", payload["environment"] || "linux"),
      architecture: result.fetch("architecture", payload["architecture"] || "arm64"),
      os_name: result.dig("os", "name") || "Linux", os_version: result.dig("os", "version") || "unknown",
      shell: result.fetch("shell", "/bin/bash"), workspace_root: result.fetch("workspace_root", "/workspace"),
      limits: result.fetch("limits", {}), capabilities: result.fetch("capabilities", {}),
      runner_handle: result["runner_handle"] || result["ref"], last_activity_at: Time.current, expires_at: result["expires_at"]
    }
  end

  def os = { name: os_name, version: os_version }

  def next_sequence
    workspace_events.maximum(:sequence).to_i + 1
  end

  def append_event!(kind, payload = {})
    with_lock { workspace_events.create!(sequence: next_sequence, kind:, payload:, occurred_at: Time.current) }
  end

  private

  def assign_public_identity
    return if public_number.present? && ref.present?

    user.with_lock { self.public_number ||= user.workspaces.maximum(:public_number).to_i + 1 }
    self.ref ||= "WS-#{public_number}"
  end
end
