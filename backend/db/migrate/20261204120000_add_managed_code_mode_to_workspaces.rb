class AddManagedCodeModeToWorkspaces < ActiveRecord::Migration[8.1]
  def change
    add_column :workspaces, :managed_code_mode, :boolean, null: false, default: false
    add_index :workspaces, :user_id, unique: true, where: "managed_code_mode", name: "index_workspaces_on_managed_code_mode_owner"
  end
end
