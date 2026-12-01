class ConvergeRemoteAgentRuntime < ActiveRecord::Migration[8.1]
  def up
    add_column :remote_workspace_placements, :journal_id, :uuid

    # Preserve canonical history without replaying starts or touching directories
    # owned by the retired agent runtime. Owners can create a new Workspace.
    execute <<~SQL
      UPDATE workspace_executions AS execution
      SET state = CASE WHEN execution.state = 'running' THEN 'lost' ELSE execution.state END,
          v2_output_receipts = '{"stdout":{"status":"complete"},"stderr":{"status":"complete"}}'::jsonb
      FROM remote_workspace_placements AS placement, workspaces AS workspace
      WHERE execution.workspace_id = placement.workspace_id AND workspace.id = placement.workspace_id
        AND workspace.remote_protocol_version = 1
    SQL
    execute <<~SQL
      UPDATE remote_workspace_operations AS operation
      SET state = 'failed', spec = operation.spec - 'data' - 'input_bytes',
          result = '{"code":"workspace_unavailable"}'::jsonb, error_message = 'Remote Agent runtime retired'
      FROM remote_workspace_placements AS placement, workspaces AS workspace
      WHERE operation.workspace_id = placement.workspace_id AND workspace.id = placement.workspace_id
        AND workspace.remote_protocol_version = 1 AND operation.state IN ('pending', 'running')
    SQL
    execute <<~SQL
      UPDATE remote_workspace_placements AS placement SET journal_id = (
        SELECT v2_journal_id FROM workspace_executions
        WHERE workspace_id = placement.workspace_id AND v2_journal_id IS NOT NULL
        ORDER BY (v2_claim_receipt_id IS NOT NULL) DESC, id LIMIT 1
      ) WHERE reporting_key IS NOT NULL
    SQL
    execute <<~SQL
      UPDATE remote_workspace_placements
      SET state = 'failed', operation_kind = 'prepare', error_code = 'workspace_unavailable',
          failure_stage = 'prepare', error_message = 'Recreate this Workspace on the updated Remote Agent'
      WHERE journal_id IS NULL AND state <> 'destroyed'
    SQL
    execute <<~SQL
      UPDATE workspaces SET state = 'failed'
      WHERE id IN (SELECT workspace_id FROM remote_workspace_placements WHERE journal_id IS NULL AND state = 'failed')
    SQL
    execute <<~SQL
      UPDATE workspace_executions SET state = 'unknown' WHERE v2_offered_at IS NOT NULL
        AND v2_journal_id IS NULL AND state IN ('queued', 'running')
    SQL
    execute <<~SQL
      UPDATE remote_agent_sessions SET disconnected_at = CURRENT_TIMESTAMP WHERE disconnected_at IS NULL;
      UPDATE remote_agents SET capabilities = capabilities - 'execution_status_poll';
    SQL

    remove_column :remote_agents, :execution_reporting_v2, :boolean
    remove_column :workspaces, :remote_protocol_version, :integer
    remove_column :workspace_executions, :remote_start_accepted_at, :datetime
    remove_column :workspace_executions, :remote_next_poll_at, :datetime
  end

  def down
    raise ActiveRecord::IrreversibleMigration
  end
end
