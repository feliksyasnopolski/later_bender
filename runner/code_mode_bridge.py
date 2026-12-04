"""Authenticated host-to-MCP callback. Credentials never cross worker IPC."""

import json
import os
import urllib.error
import urllib.request


MAX_REPLY = 2 * 1024 * 1024
MAX_REQUEST = 96 * 1024


def failure(code, message, retryable=False):
    return {"error": {"code": code, "message": message, "retryable": retryable}}


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def configured():
    return bool(os.environ.get("LB_CODE_MODE_MCP_URL") and os.environ.get("LB_CODE_MODE_BRIDGE_KEY"))


def call(token, request_body):
    request = urllib.request.Request(
        os.environ["LB_CODE_MODE_MCP_URL"].rstrip("/") + "/internal/code-mode/sdk",
        request_body,
        {"Content-Type": "application/json", "Authorization": f"Bearer {token}",
         "X-Code-Mode-Key": os.environ["LB_CODE_MODE_BRIDGE_KEY"]},
    )
    try:
        # A transport bound only; closing this connection cannot undo an operation.
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
        with opener.open(request, timeout=70) as response:
            data = response.read(MAX_REPLY + 1)
            if len(data) > MAX_REPLY:
                return failure("sdk_response_too_large", "LB response exceeded the SDK limit; effects may have occurred")
            payload = json.loads(data)
            if not isinstance(payload, dict) or not ({"value", "error"} & payload.keys()):
                raise ValueError("Invalid SDK response")
            return payload
    except urllib.error.HTTPError as error:
        with error:
            if error.code in (401, 403):
                return {**failure("unauthorized", "The submitting credential is no longer authorized"), "no_effects": True}
    except (OSError, ValueError):
        pass
    return failure("backend_unavailable", "SDK response unavailable; effects may have occurred")


def references(value):
    """Record small identifiers, never credential values, sources or full responses."""
    found = []
    remaining = 128

    def visit(item):
        nonlocal remaining
        remaining -= 1
        if remaining < 0 or len(found) >= 8:
            return
        if isinstance(item, dict):
            for key, child in item.items():
                if key in ("ref", "id", "slug") and (type(child) is int or isinstance(child, str) and len(child) <= 100):
                    found.append({key: child})
                else:
                    visit(child)
                if remaining < 0 or len(found) >= 8:
                    break
        elif isinstance(item, list):
            for child in item[:8]:
                visit(child)

    visit(value)
    return found
