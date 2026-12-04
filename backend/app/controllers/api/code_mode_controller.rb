module Api
  class CodeModeController < BaseController
    wrap_parameters false

    before_action :authenticate_bridge!, prepend: true

    RUNNER_VALIDATION = %w[invalid_source invalid_label invalid_timeout invalid_wait invalid_offset invalid_projection invalid_cell_id invalid_recovery invalid_loss_marker invalid_effect_query].freeze
    RUNNER_NOT_FOUND = %w[workspace_not_found session_not_found cell_not_found effect_not_found].freeze
    RUNNER_CAPACITY = %w[session_limit cell_limit].freeze

    def create
      return error_response("validation_failed", "Invalid Code Mode request", 422) if request.content_length.to_i > 512.kilobytes

      input = request_payload["code_mode_payload"]
      return error_response("validation_failed", "Invalid Code Mode session", 422) unless input.is_a?(Hash) && input["session"].to_s.match?(/\AJS-[a-f0-9]{48}\z/)

      action = input["action"]
      return error_response("validation_failed", "Invalid Code Mode action", 422) unless (WorkspaceCodeMode::ACTIONS - [ "log" ]).include?(action)

      payload = input.slice("session", "id", "source", "label", "timeout_seconds", "wait_seconds", "since", "max_chars", "allow_create", "recover_bindings", "diagnostics", "seen_loss")
      payload["projection"] = true
      if action == "submit"
        payload["sdk_token"] = request.headers["Authorization"].split.last
        payload["conversation"] = input["conversation"]
        payload["sdk_names"] = input["sdk_names"]
      elsif action == "effects"
        payload.merge!(input.slice("before", "all_effects"))
        if input.key?("reconciliation")
          report = input["reconciliation"]
          unless report.is_a?(Hash) && report["note_id"].is_a?(Integer) && report["note_id"].between?(1, 2**53 - 1)
            return error_response("invalid_effect_query", "Pass an owned Note ID with the reconciliation report", 422)
          end
          current_user.notes.find(report["note_id"])
          payload["reconciliation"] = report.slice("effect", "result", "note_id")
        end
      end
      render json: WorkspaceCodeMode.new(user: current_user).call(action, payload)
    rescue WorkspaceRunnerClient::Unavailable => error
      if RUNNER_NOT_FOUND.include?(error.code)
        error_response("not_found", "Code Mode session or cell not found", 404)
      elsif RUNNER_VALIDATION.include?(error.code)
        error_response(error.code, "Invalid Code Mode request (#{error.code})", 422)
      elsif RUNNER_CAPACITY.include?(error.code)
        error_response(error.code, "Code Mode capacity reached (#{error.code})", 422)
      else
        error_response("code_mode_unavailable", "Runner unavailable; check the session before retrying a submission or reset", 503)
      end
    end

    private

    def authenticate_bridge!
      key = ENV["LB_CODE_MODE_BRIDGE_KEY"]
      supplied = request.headers["X-Code-Mode-Key"]
      return if key.present? && supplied.present? && ActiveSupport::SecurityUtils.secure_compare(key, supplied)

      error_response("not_found", "Resource not found", 404)
    end

    def error_response(code, message, status)
      render json: { error: { code: code, message: message } }, status: status
    end
  end
end
