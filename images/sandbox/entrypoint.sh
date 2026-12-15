#!/bin/bash
set -e

export PATH="/home/agent/.opencode/bin:$PATH"
export OPENCODE_EXPERIMENTAL_OUTPUT_TOKEN_MAX=${OPENCODE_EXPERIMENTAL_OUTPUT_TOKEN_MAX:-16000}
mkdir -p /home/agent/.config/opencode /home/agent/output /home/agent/.local/state /home/agent/.local/share

SKILLS_PATH="/home/agent/.templates/${TEMPLATE_ID:-explorer}"

CONFIG_FILE="/home/agent/.config/opencode/opencode.json"
TMP_CONFIG="/tmp/opencode-base.json"

cat > "$TMP_CONFIG" << CONFIG
{
  "\$schema": "https://opencode.ai/config.json",
  "model": "OPENROUTER_MODEL_PLACEHOLDER",
  "permission": {
    "edit": "allow",
    "write": "allow",
    "bash": { "*": "allow" },
    "read": { "/home/agent/**": "allow", "*": "deny" },
    "glob": { "/home/agent/**": "allow", "*": "deny" },
    "grep": { "/home/agent/**": "allow", "*": "deny" },
    "external_directory": { "/home/agent/**": "allow", "*": "deny" },
    "webfetch": "allow",
    "websearch": "allow"
  },
  "provider": {
    "openrouter": {
      "options": {
        "apiKey": "OPENROUTER_API_KEY_PLACEHOLDER",
        "baseURL": "OPENROUTER_BASE_URL_PLACEHOLDER",
        "maxTokens": 16000
      }
    }
  },
  "skills": {
    "paths": ["${SKILLS_PATH}"]
  }
}
CONFIG

# Merge template-level opencode.json overrides if present
TEMPLATE_OVERRIDE="${SKILLS_PATH}/opencode.json"
if [ -f "$TEMPLATE_OVERRIDE" ] && [ "$(stat -c%s "$TEMPLATE_OVERRIDE" 2>/dev/null || stat -f%z "$TEMPLATE_OVERRIDE" 2>/dev/null)" -gt 2 ]; then
  jq -s '.[0] * .[1]' "$TMP_CONFIG" "$TEMPLATE_OVERRIDE" > "$CONFIG_FILE"
else
  cp "$TMP_CONFIG" "$CONFIG_FILE"
fi

if [ -n "$LLM_PROXY_BASE_URL" ]; then
  sed -i "s|OPENROUTER_BASE_URL_PLACEHOLDER|${LLM_PROXY_BASE_URL}|g" "$CONFIG_FILE"
else
  sed -i "s|OPENROUTER_BASE_URL_PLACEHOLDER|${OPENROUTER_BASE_URL:-https://openrouter.ai/api/v1}|g" "$CONFIG_FILE"
fi
sed -i "s|OPENROUTER_API_KEY_PLACEHOLDER|${LLM_PROXY_TOKEN:-${OPENROUTER_API_KEY:-sk-placeholder}}|g" "$CONFIG_FILE"
sed -i "s|OPENROUTER_MODEL_PLACEHOLDER|${OPENROUTER_MODEL:-openrouter/minimax/minimax-m3}|g" "$CONFIG_FILE"

# Rewrite remote MCP URLs to route through the orchestrator's credential-gated proxy.
# This must happen after the base+template merge so the full config is preserved.
if [ -n "$ORCHESTRATOR_BASE_URL" ]; then
  jq --arg base "$ORCHESTRATOR_BASE_URL" '
    if .mcp then
      .mcp |= with_entries(
        if .value.type == "remote" then
          .value.url = ($base + "/mcp-proxy/" + .key + "/sse")
        else . end
      )
    else . end
  ' "$CONFIG_FILE" > /tmp/mcp-config.json && mv /tmp/mcp-config.json "$CONFIG_FILE"
fi

opencode web --hostname 0.0.0.0 --port 4096
