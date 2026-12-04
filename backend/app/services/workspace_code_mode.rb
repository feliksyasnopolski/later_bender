# Internal prototype entry point. The caller supplies the authenticated user;
# public session resolution and the SDK bridge belong to the next stage.
class WorkspaceCodeMode
  ACTIONS = %w[submit observe cancel log reset-interpreter reset-container].freeze

  def initialize(user:, runner: WorkspaceRunnerClient.new)
    @user = user
    @runner = runner
  end

  def workspace!
    created = false
    workspace = @user.with_lock do
      @user.workspaces.find_by(managed_code_mode: true) || begin
        result = @runner.request(:post, "/code-mode/workspaces", { owner: @user.id })
        record = @user.workspaces.create!(Workspace.hosted_attributes(result, result).merge(managed_code_mode: true))
        record.append_event!("workspace_created", {})
        created = true
        record
      end
    end
    LiveEvents.publish(user: @user, type: "workspace.updated", ref: workspace.ref) if created
    workspace
  end

  def call(action, payload = {})
    raise ArgumentError, "Unknown Code Mode action" unless ACTIONS.include?(action)

    workspace = action == "submit" ? workspace! : @user.workspaces.find_by!(managed_code_mode: true)
    @runner.request(:post, "/workspaces/#{workspace.runner_handle}/code-mode/#{action}", payload)
  end
end
