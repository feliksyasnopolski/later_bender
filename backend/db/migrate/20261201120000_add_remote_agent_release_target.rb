class AddRemoteAgentReleaseTarget < ActiveRecord::Migration[8.1]
  def change
    create_table :remote_agent_release_targets do |t|
      t.string :manifest_url
      t.uuid :directive_id
      t.check_constraint "id = 1", name: "remote_agent_release_target_singleton"
    end

    add_column :remote_agents, :update_fence, :uuid
    add_column :remote_agents, :update_observation, :jsonb
  end
end
