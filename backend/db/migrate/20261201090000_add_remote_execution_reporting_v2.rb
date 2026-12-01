class AddRemoteExecutionReportingV2 < ActiveRecord::Migration[8.1]
  def change
    add_column :remote_agents, :execution_reporting_v2, :boolean, null: false, default: false
    add_column :remote_agent_sessions, :v2_connected_at, :datetime
    add_column :workspaces, :remote_protocol_version, :integer, null: false, default: 1
    add_column :remote_workspace_placements, :reporting_key, :uuid
    add_index :remote_workspace_placements, :reporting_key, unique: true
    change_column_null :workspace_executions, :started_at, true
    add_column :workspace_executions, :v2_admit_before, :datetime
    add_column :workspace_executions, :v2_offered_at, :datetime

    create_table :remote_execution_reports do |t|
      t.references :workspace_execution, null: false, index: false, foreign_key: { on_delete: :cascade }
      t.uuid :report_id, null: false
      t.integer :revision, null: false
      t.bigint :received_generation, null: false
      t.jsonb :evidence, null: false
      t.datetime :created_at, null: false
      t.index %i[workspace_execution_id revision], unique: true
      t.index %i[workspace_execution_id report_id], unique: true
    end
  end
end
