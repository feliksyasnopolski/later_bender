module Api
  class OauthController < BaseController
    def token_info
      if current_oauth_token
        return render json: { active: current_oauth_token.accessible?, user_id: current_user.id, client_id: current_oauth_token.application.uid, scope: current_oauth_token.scopes.to_s, exp: current_oauth_token.expires_at.to_i }
      end

      # Legacy API bearer tokens are revocable but do not expire. MCP's bearer
      # middleware requires an expiresAt value; each request is revalidated by
      # this endpoint, so a future verification horizon does not prevent revocation.
      if current_api_token
        return render json: { active: true, user_id: current_user.id, client_id: "api-token:#{current_api_token.id}", scope: "mcp", exp: 1.year.from_now.to_i }
      end

      render json: { error: "Authentication required" }, status: :unauthorized
    end
  end
end
