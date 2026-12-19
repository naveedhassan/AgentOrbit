#!/bin/sh
# AgentOrbit sandbox entrypoint. The sandbox image runs it as the agent user.
# Runner images (a factory runner's dockerImage) run it from the toolbox
# volume at /opt/agentorbit as root: it checks the image, creates the agent
# user (uid 1000), runs the runner's setupCommands as root, then drops to
# uid 1000. POSIX sh: it must report an image without bash, not die on it.
#
# Exit 42: the image cannot run the agent. Exit 43: a bootstrap or setup
# command failed.
# The orchestrator fails the execution with the message, without retrying.
set -e

TOOLBOX=/opt/agentorbit
export PATH="$TOOLBOX/bin:/home/agent/.opencode/bin:$PATH"
export HOME=/home/agent
export OPENCODE_EXPERIMENTAL_OUTPUT_TOKEN_MAX=${OPENCODE_EXPERIMENTAL_OUTPUT_TOKEN_MAX:-16000}

die() {
  code=$1
  shift
  echo "agentorbit: $*" >&2
  exit "$code"
}

# ---- preflight (exit 42) ----
missing=""
command -v bash >/dev/null 2>&1 || missing="$missing bash"
if ! getconf GNU_LIBC_VERSION >/dev/null 2>&1 && ! ldd --version 2>&1 | grep -qiE 'glibc|gnu libc'; then
  missing="$missing glibc"
fi
if [ -n "$missing" ]; then
  die 42 "image lacks:$missing. Runner images need glibc, bash and git: use a Debian/Ubuntu tag (e.g. python:3.12-bookworm, not -alpine) or an image that installs them."
fi
command -v opencode >/dev/null 2>&1 || die 42 "opencode not found: the toolbox volume is not mounted or empty (run make toolbox)"
command -v jq >/dev/null 2>&1 || die 42 "jq not found: the toolbox volume is not mounted or empty (run make toolbox)"

# ---- runner bootstrap commands (exit 43), as root, before git is needed ----
# x-agentorbit.bootstrapCommands: e.g. install git on an image without it.
if [ -n "$BOOTSTRAP_COMMANDS" ] && [ "$BOOTSTRAP_COMMANDS" != "[]" ]; then
  [ "$(id -u)" = 0 ] || die 43 "bootstrap commands need the container to start as root"
  n=$(printf '%s' "$BOOTSTRAP_COMMANDS" | jq 'length') || die 43 "BOOTSTRAP_COMMANDS is not a JSON list"
  i=0
  while [ "$i" -lt "$n" ]; do
    cmd=$(printf '%s' "$BOOTSTRAP_COMMANDS" | jq -r ".[$i]")
    echo "agentorbit: bootstrap $((i + 1))/$n: $cmd" >&2
    rc=0
    (cd / && sh -c "$cmd") || rc=$? # set -e is on here: catch the failure
    if [ "$rc" -ne 0 ]; then
      die 43 "bootstrap command $((i + 1)) failed (exit $rc): $cmd"
    fi
    i=$((i + 1))
  done
fi
command -v git >/dev/null 2>&1 || die 42 "image lacks: git. Runner images need glibc, bash and git: use an image that has git (e.g. buildpack-deps:bookworm-scm, python:3.12-bookworm), or install it with the runner's x-agentorbit.bootstrapCommands (e.g. apt-get update && apt-get install -y git)."

# ---- the agent user (uid 1000) ----
AS_ROOT=0
AGENT_GID=1000
if [ "$(id -u)" = 0 ]; then
  AS_ROOT=1
  command -v gosu >/dev/null 2>&1 || die 42 "gosu not found: the toolbox volume is not mounted or empty (run make toolbox)"
  # An image that already has a uid 1000 user (node, ubuntu, ...) keeps it;
  # it runs the agent with HOME=/home/agent.
  agent_user=$(getent passwd 1000 | cut -d: -f1)
  if [ -z "$agent_user" ]; then
    if getent group 1000 >/dev/null 2>&1; then
      useradd -u 1000 -g 1000 -d /home/agent -M -s /bin/bash agent || die 42 "cannot create the agent user (uid 1000)"
    else
      useradd -u 1000 -U -d /home/agent -M -s /bin/bash agent || die 42 "cannot create the agent user (uid 1000)"
    fi
    agent_user=agent
  fi
  AGENT_GID=$(id -g "$agent_user")
fi
mkdir -p /home/agent/.config/opencode /home/agent/output /home/agent/.local/state /home/agent/.local/share /home/agent/.cache
if [ "$AS_ROOT" = 1 ]; then
  chown "1000:$AGENT_GID" /home/agent
  for d in .config .local .cache output; do chown -R "1000:$AGENT_GID" "/home/agent/$d" 2>/dev/null || true; done
  if [ -d /workspace ]; then chown "1000:$AGENT_GID" /workspace; fi
fi

# as_agent runs a command as the agent user.
as_agent() {
  if [ "$AS_ROOT" = 1 ]; then
    gosu "1000:$AGENT_GID" env HOME=/home/agent "$@"
  else
    "$@"
  fi
}

SKILLS_PATH="/home/agent/.templates/${TEMPLATE_ID:-explorer}"

CONFIG_FILE="/home/agent/.config/opencode/opencode.json"
# Scratch files go to a private directory removed below, never to fixed
# /tmp paths: in toolbox mode this runs as root, and a root-owned
# /tmp/opencode-base.json would stop the sc- restore path (setupEnvScript,
# run as uid 1000 in the same container) from writing its own.
WORK_TMP="$(mktemp -d /tmp/agentorbit-entry.XXXXXX)"
TMP_CONFIG="$WORK_TMP/opencode-base.json"

cat > "$TMP_CONFIG" << CONFIG
{
  "\$schema": "https://opencode.ai/config.json",
  "model": "OPENROUTER_MODEL_PLACEHOLDER",
  "permission": {
    "edit": "allow",
    "write": "allow",
    "bash": { "*": "allow" },
    "read": { "*": "deny", "/home/agent/**": "allow", "/workspace/**": "allow" },
    "glob": { "*": "deny", "/home/agent/**": "allow", "/workspace/**": "allow" },
    "grep": { "*": "deny", "/home/agent/**": "allow", "/workspace/**": "allow" },
    "external_directory": { "*": "deny", "/home/agent/**": "allow", "/workspace/**": "allow" },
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

# Per-agent overrides (names only, validated by the orchestrator against the
# workstream allow-list). Applied after the template merge so they win over the
# template's own model; the apiKey is still the per-sandbox LLM proxy token.
if [ -n "$AGENT_MODEL_OVERRIDE" ]; then
  jq --arg m "$AGENT_MODEL_OVERRIDE" '.model = $m' "$CONFIG_FILE" > "$WORK_TMP/oc-model.json" && mv "$WORK_TMP/oc-model.json" "$CONFIG_FILE"
fi
if [ -n "$AGENT_SKILLS_OVERRIDE" ]; then
  jq --arg s "$AGENT_SKILLS_OVERRIDE" '.skills.paths = ((.skills.paths // []) + ($s | split(",") | map(select(length > 0) | "/home/agent/.templates/" + .)))' "$CONFIG_FILE" > "$WORK_TMP/oc-skills.json" && mv "$WORK_TMP/oc-skills.json" "$CONFIG_FILE"
fi
if [ -n "$AGENT_MCP_OVERRIDE" ]; then
  jq --arg s "$AGENT_MCP_OVERRIDE" --arg base "${ORCHESTRATOR_BASE_URL:-http://orchestrator:8080}" '.mcp = ((.mcp // {}) + ($s | split(",") | map(select(length > 0)) | map({key: ., value: {type: "remote", url: ($base + "/mcp-proxy/" + . + "/sse")}}) | from_entries))' "$CONFIG_FILE" > "$WORK_TMP/oc-mcp.json" && mv "$WORK_TMP/oc-mcp.json" "$CONFIG_FILE"
fi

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
  ' "$CONFIG_FILE" > "$WORK_TMP/mcp-config.json" && mv "$WORK_TMP/mcp-config.json" "$CONFIG_FILE"
fi

# Sandboxes on remote hosts cannot be told apart by source address, so the
# orchestrator hands them an identity token. Send it with every LLM and MCP
# request. Local sandboxes get no token and are identified by address as before.
if [ -n "$SANDBOX_IDENTITY_TOKEN" ]; then
  jq --arg h "${SANDBOX_IDENTITY_HEADER:-X-Sandbox-Token}" --arg t "$SANDBOX_IDENTITY_TOKEN" '
    .provider.openrouter.options.headers = ((.provider.openrouter.options.headers // {}) + {($h): $t})
    | if .mcp then
        .mcp |= with_entries(
          if .value.type == "remote" then
            .value.headers = ((.value.headers // {}) + {($h): $t})
          else . end
        )
      else . end
  ' "$CONFIG_FILE" > "$WORK_TMP/oc-identity.json" && mv "$WORK_TMP/oc-identity.json" "$CONFIG_FILE"
fi

# ---- working tree ----
# /workspace outlives the container (a per-execution volume). A workstream
# worker gets its repo cloned there once, on its task branch; a restarted
# container finds the clone, with any uncommitted edits, in place.
# Keep in step with workspaceScript in internal/workspace_wip.go.
rm -rf "$WORK_TMP"
if [ "$AS_ROOT" = 1 ]; then chown "1000:$AGENT_GID" "$CONFIG_FILE" 2>/dev/null || true; fi
set +e
if [ -n "$SANDBOX_IDENTITY_TOKEN" ]; then
  as_agent git config --global http.extraHeader "${SANDBOX_IDENTITY_HEADER:-X-Sandbox-Token}: $SANDBOX_IDENTITY_TOKEN"
fi
as_agent git config --global user.name >/dev/null 2>&1 || as_agent git config --global user.name "AgentOrbit worker"
as_agent git config --global user.email >/dev/null 2>&1 || as_agent git config --global user.email "worker@agentorbit.invalid"
if [ -d /workspace ]; then as_agent mkdir -p /workspace/.cache; fi
if [ -n "$WORKSPACE_REPO_URL" ] && [ -n "$WORKSPACE_DIR" ] && [ ! -d "$WORKSPACE_DIR/.git" ]; then
  if as_agent git clone -q "$WORKSPACE_REPO_URL" "$WORKSPACE_DIR"; then
    as_agent git -C "$WORKSPACE_DIR" checkout -q -B "$WORKSPACE_BRANCH" || true
  else
    echo "workspace: clone of $WORKSPACE_REPO_URL failed" >&2
  fi
fi

# ---- runner setup commands (exit 43), as root, in the working tree ----
if [ -n "$SETUP_COMMANDS" ] && [ "$SETUP_COMMANDS" != "[]" ]; then
  [ "$AS_ROOT" = 1 ] || die 43 "setup commands need the container to start as root"
  n=$(printf '%s' "$SETUP_COMMANDS" | jq 'length') || die 43 "SETUP_COMMANDS is not a JSON list"
  dir="${WORKSPACE_DIR:-/workspace}"
  [ -d "$dir" ] || dir=/workspace
  [ -d "$dir" ] || dir=/
  i=0
  while [ "$i" -lt "$n" ]; do
    cmd=$(printf '%s' "$SETUP_COMMANDS" | jq -r ".[$i]")
    echo "agentorbit: setup $((i + 1))/$n: $cmd" >&2
    (cd "$dir" && sh -c "$cmd")
    rc=$?
    if [ "$rc" -ne 0 ]; then
      die 43 "setup command $((i + 1)) failed (exit $rc): $cmd"
    fi
    i=$((i + 1))
  done
  # Setup may leave root-owned files (caches, build output) in the tree.
  if [ -d /workspace ]; then chown -R "1000:$AGENT_GID" /workspace; fi
fi
cd "${WORKSPACE_DIR:-/nonexistent}" 2>/dev/null || cd /workspace 2>/dev/null || cd /home/agent
set -e

if [ "$AS_ROOT" = 1 ]; then
  exec gosu "1000:$AGENT_GID" env HOME=/home/agent opencode web --hostname 0.0.0.0 --port 4096
fi
exec opencode web --hostname 0.0.0.0 --port 4096
