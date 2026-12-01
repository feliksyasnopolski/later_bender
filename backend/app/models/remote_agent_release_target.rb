class RemoteAgentReleaseTarget < ApplicationRecord
  VERSION = /\Av(0|[1-9][0-9]{0,19})\.(0|[1-9][0-9]{0,19})\.(0|[1-9][0-9]{0,19})\z/
  STAGES = %w[staging staged failed installed].freeze
  WORK = %w[active idle unknown].freeze

  validate :versioned_manifest_url

  def self.publish!(url)
    target = create_or_find_by!(id: 1)
    target.with_lock do
      next if target.manifest_url == url && target.directive_id?
      raise ArgumentError, "Withdraw the active release target before publishing another" if target.directive_id?
      raise ArgumentError, "A manifest URL is required" if url.blank?

      target.update!(manifest_url: url, directive_id: SecureRandom.uuid)
    end
    target
  end

  def self.withdraw!
    target = find_by(id: 1)
    target&.with_lock do
      # Use the same row locks as admission, including on other Rails processes.
      RemoteAgent.where(update_fence: target.directive_id).update_all(update_fence: nil, update_observation: nil) if target.directive_id?
      target.update!(manifest_url: nil, directive_id: nil)
    end
  end

  def self.frame(session, installed, &with_agent)
    version = version_parts(installed)
    return unless version

    target = find_by(id: 1)
    target&.with_lock("FOR SHARE") do
      next unless target.directive_id?

      with_agent.call(session) do |agent|
        unless (target.version <=> version).positive?
          if agent.update_fence == target.directive_id
            # Only the installed version on the current authenticated socket
            # clears the fence. A staged/idle status from the old agent cannot.
            agent.update!(update_fence: nil, update_observation: {
              "directive_id" => target.directive_id, "generation" => session.generation,
              "stage" => "installed", "version" => installed, "observed_at" => Time.current.iso8601(6)
            })
          end
          next
        end

        agent.update!(update_fence: target.directive_id, update_observation: nil) unless agent.update_fence?
        { "type" => "update_target", "generation" => session.generation,
          "directive_id" => target.directive_id, "manifest_url" => target.manifest_url }
      end
    end
  end

  def self.observe!(agent, session, message)
    raise ArgumentError unless message.keys.sort == %w[directive_id generation stage type work] &&
      message["type"] == "update_status" && message["generation"].is_a?(Integer) && message["generation"] == session.generation &&
      STAGES.include?(message["stage"]) && WORK.include?(message["work"])

    # A report delayed past operator withdrawal cannot restore the fence.
    return unless agent.update_fence? && message["directive_id"] == agent.update_fence

    observation = message.slice("generation", "stage", "work")
    return if agent.update_observation&.slice(*observation.keys) == observation

    agent.update!(update_observation: observation.merge("observed_at" => Time.current.iso8601(6)))
  end

  def self.version_parts(tag)
    match = VERSION.match(tag.to_s)
    parts = match&.captures&.map(&:to_i)
    parts if parts&.all? { |part| part < 2**64 }
  end

  def version
    self.class.version_parts(URI.parse(manifest_url).path.split("/")[-2])
  end

  private

  def versioned_manifest_url
    return if manifest_url.nil?

    uri = URI.parse(manifest_url)
    return if manifest_url.bytesize <= 512 && uri.is_a?(URI::HTTPS) && uri.hostname.present? &&
      !uri.userinfo && !uri.query && !uri.fragment && uri.path.end_with?("/manifest.json") && version

    errors.add(:manifest_url, "must be a versioned HTTPS manifest.json URL without credentials, query, or fragment")
  rescue URI::InvalidURIError
    errors.add(:manifest_url, "is invalid")
  end
end
