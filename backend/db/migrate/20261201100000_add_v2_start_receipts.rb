class AddV2StartReceipts < ActiveRecord::Migration[8.1]
  def change
    add_column :remote_agent_sessions, :v2_journal_id, :uuid
    add_column :workspace_executions, :v2_journal_id, :uuid
    add_column :workspace_executions, :v2_claim_receipt_id, :uuid
    add_column :workspace_executions, :v2_claim_conflict, :boolean, null: false, default: false
  end
end
