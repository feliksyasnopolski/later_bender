class AddV2OutputReceipts < ActiveRecord::Migration[8.1]
  def change
    add_column :workspace_executions, :v2_output_receipts, :jsonb, null: false, default: {}
  end
end
