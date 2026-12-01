namespace :remote_agents do
  namespace :release do
    desc "Select one versioned signed manifest for the entire Remote Agent fleet"
    task publish: :environment do
      target = RemoteAgentReleaseTarget.publish!(ENV.fetch("MANIFEST_URL"))
      puts "Release target selected (#{target.directive_id})"
    end

    desc "Show the selected release and last update observations (operator only)"
    task status: :environment do
      target = RemoteAgentReleaseTarget.find_by(id: 1)
      agents = RemoteAgent.where.not(update_fence: nil).order(:id).map do |agent|
        { agent_id: agent.id, ref: agent.ref, session_generation: agent.session_generation, drain: "pending", observation: agent.update_observation }
      end
      installed = target&.directive_id? ? RemoteAgent.where("update_observation->>'directive_id' = ?", target.directive_id).order(:id).map { |agent|
        { agent_id: agent.id, ref: agent.ref, observation: agent.update_observation }
      } : []
      puts JSON.pretty_generate(manifest_url: target&.manifest_url, directive_id: target&.directive_id, fenced_agents: agents, installed_agents: installed)
    end

    desc "Withdraw the release target and reopen dispatch on all fenced Remote Agents"
    task withdraw: :environment do
      RemoteAgentReleaseTarget.withdraw!
    end
  end
end
