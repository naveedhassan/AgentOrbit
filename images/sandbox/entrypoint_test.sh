#!/bin/sh
# Runs the shared entrypoint the way the orchestrator runs a runner image:
# toolbox volume at /opt/agentorbit, --user 0, its entrypoint.
#
#   make sandbox-image toolbox && sh images/sandbox/entrypoint_test.sh
#
# - python:3.12-bookworm: setup commands run as root in /workspace, opencode
#   then serves on :4096 as uid 1000 with HOME=/home/agent.
# - a failing setup command: the container exits 43 with the command named.
# - python:3.12-alpine (musl, no bash): the container exits 42 with a hint.
# - ubuntu:24.04 (no git): exits 42 naming git and bootstrapCommands; with
#   BOOTSTRAP_COMMANDS installing git it starts; a failing bootstrap exits 43.
# - the sandbox image itself still starts as before (no toolbox, no root).
set -u

TOOLBOX_VOLUME=${TOOLBOX_VOLUME:-agentorbit_toolbox}
SANDBOX_IMAGE=${SANDBOX_IMAGE:-af-sandbox:latest}
BOOKWORM=${BOOKWORM_IMAGE:-python:3.12-bookworm}
ALPINE=${ALPINE_IMAGE:-python:3.12-alpine}
NOGIT=${NOGIT_IMAGE:-ubuntu:24.04}
fails=0
names=""

ok() { echo "ok   - $*"; }
bad() {
  echo "FAIL - $*"
  fails=$((fails + 1))
}
cleanup() { [ -n "$names" ] && docker rm -f $names >/dev/null 2>&1; }
trap cleanup EXIT

# run NAME IMAGE [docker args...] starts a runner-style container.
run_runner() {
  name=$1
  image=$2
  shift 2
  names="$names $name"
  docker rm -f "$name" >/dev/null 2>&1
  ws=$(docker volume create "${name}-ws")
  docker run -d --name "$name" --user 0 --entrypoint /opt/agentorbit/entrypoint.sh \
    -v "$TOOLBOX_VOLUME:/opt/agentorbit:ro" -v "$ws:/workspace" \
    -e OPENCODE_SERVER_PASSWORD=pw -e TEMPLATE_ID=explorer "$@" "$image" >/dev/null
}

# wait_exit NAME SECONDS prints the exit code, or "running".
wait_exit() {
  i=0
  while [ "$i" -lt "$2" ]; do
    st=$(docker inspect -f '{{.State.Status}} {{.State.ExitCode}}' "$1" 2>/dev/null)
    case "$st" in exited*) echo "${st#exited }"; return ;; esac
    sleep 1
    i=$((i + 1))
  done
  echo running
}

# wait_port NAME SECONDS waits until :4096 accepts inside the container.
wait_port() {
  i=0
  while [ "$i" -lt "$2" ]; do
    if docker exec "$1" bash -c 'exec 3<>/dev/tcp/127.0.0.1/4096' >/dev/null 2>&1; then return 0; fi
    st=$(docker inspect -f '{{.State.Status}}' "$1" 2>/dev/null)
    [ "$st" = running ] || return 1
    sleep 1
    i=$((i + 1))
  done
  return 1
}

docker image inspect "$SANDBOX_IMAGE" >/dev/null 2>&1 || { echo "build $SANDBOX_IMAGE first (make sandbox-image toolbox)"; exit 2; }
docker run --rm -v "$TOOLBOX_VOLUME:/t:ro" --entrypoint sh "$SANDBOX_IMAGE" -c 'test -x /t/entrypoint.sh && test -x /t/bin/opencode' ||
  { echo "toolbox volume $TOOLBOX_VOLUME is empty (make toolbox)"; exit 2; }

# 1. bookworm starts, setup runs as root in /workspace, agent runs as uid 1000.
run_runner ao-ep-bookworm "$BOOKWORM" \
  -e 'SETUP_COMMANDS=["id -u > setup-uid && pwd > setup-pwd", "pip --version > /dev/null"]' \
  -e PIP_CACHE_DIR=/workspace/.cache/pip
if wait_port ao-ep-bookworm 120; then
  ok "$BOOKWORM: opencode serves on :4096"
else
  bad "$BOOKWORM: opencode did not start"
  docker logs --tail 30 ao-ep-bookworm 2>&1 | sed 's/^/     /'
fi
setup=$(docker exec ao-ep-bookworm sh -c 'cat /workspace/setup-uid /workspace/setup-pwd' 2>/dev/null | tr '\n' ' ')
[ "$setup" = "0 /workspace " ] && ok "setup commands ran as root in /workspace" || bad "setup ran as/in: '$setup'"
uids=$(docker exec ao-ep-bookworm bash -c 'for p in /proc/[0-9]*; do a=$(tr "\0" " " < $p/cmdline 2>/dev/null); case "$a" in "opencode web "*|*/opencode\ web\ *) stat -c %u $p;; esac; done' 2>/dev/null | sort -u | tr '\n' ' ')
[ "$uids" = "1000 " ] && ok "opencode runs as uid 1000" || bad "opencode uids: '$uids'"
home=$(docker exec -u 1000 ao-ep-bookworm sh -c 'stat -c %u /home/agent /home/agent/.config/opencode/opencode.json /workspace/setup-uid' 2>/dev/null | tr '\n' ' ')
[ "$home" = "1000 1000 1000 " ] && ok "home, config and setup output belong to the agent" || bad "owners: '$home'"

# The sc- restore path's execs (SetupEnvironment, StartAgent, the WIP push)
# run as uid 1000 with this prelude (agentExecPrelude in sandbox_spec.go).
prelude='export HOME=/home/agent PATH=/opt/agentorbit/bin:/home/agent/.opencode/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin'
tools=$(docker exec -u 1000 ao-ep-bookworm bash -c "$prelude; command -v opencode jq git >/dev/null && touch /home/agent/.config/opencode/probe && echo \$HOME" 2>&1)
[ "$tools" = /home/agent ] && ok "an agent exec finds opencode, jq and git and can write its config" || bad "agent exec: '$tools'"

# opencode evaluates permission rules last-match-wins (and disables a tool
# whose last rule is "*": deny). With the cwd in /workspace, the agent must
# still write /home/agent/shared and read /workspace, and nothing else.
perm() { docker exec -u 1000 -w /workspace ao-ep-bookworm bash -c "$prelude; opencode debug agent build --tool $1 --params '$2' 2>&1"; }
docker exec -u 1000 ao-ep-bookworm mkdir -p /home/agent/shared/out
perm write '{"filePath":"/home/agent/shared/out/x.md","content":"hi"}' | grep -q 'Wrote file successfully' &&
  [ "$(docker exec ao-ep-bookworm cat /home/agent/shared/out/x.md 2>/dev/null)" = hi ] &&
  ok "the agent's write tool may write /home/agent/shared from /workspace" || bad "write to /home/agent/shared: $(perm write '{"filePath":"/home/agent/shared/out/x.md","content":"hi"}' | tail -2)"
perm read '{"filePath":"/workspace/setup-pwd"}' | grep -q '/workspace' && ok "the read tool is enabled and reads /workspace" || bad "read /workspace: $(perm read '{"filePath":"/workspace/setup-pwd"}' | tail -2)"
perm read '{"filePath":"/etc/hostname"}' | grep -q 'prevents you from using this specific tool call' && ok "reads outside /home/agent and /workspace stay denied" || bad "read /etc: $(perm read '{"filePath":"/etc/hostname"}' | tail -2)"

# The sc- restore path re-runs the environment setup (SetupEnvironment) as
# uid 1000 in a container whose entrypoint ran as root. It used to fail on a
# root-owned /tmp/opencode-base.json left behind by the entrypoint.
if [ -n "${SETUP_ENV_SCRIPT:-}" ] && [ -f "$SETUP_ENV_SCRIPT" ]; then
  left=$(docker exec ao-ep-bookworm sh -c 'ls /tmp/opencode-base.json /tmp/oc-*.json /tmp/agentorbit-entry.* 2>/dev/null' | tr '\n' ' ')
  [ -z "$left" ] && ok "the root entrypoint leaves no scratch files in /tmp" || bad "left in /tmp: $left"
  # Even with a root-owned file at the old fixed path, the restore script works.
  docker exec ao-ep-bookworm sh -c 'echo root > /tmp/opencode-base.json && chmod 600 /tmp/opencode-base.json'
  out=$(docker exec -u 1000 -e TEMPLATE_ID=explorer ao-ep-bookworm bash -c "$(cat "$SETUP_ENV_SCRIPT")" 2>&1)
  rc=$?
  cfg=$(docker exec -u 1000 ao-ep-bookworm bash -c "$prelude; jq -r '.permission.external_directory | keys_unsorted | first' /home/agent/.config/opencode/opencode.json" 2>&1)
  [ "$rc" = 0 ] && [ "$cfg" = "*" ] && ok "the restore-path setup script runs as uid 1000 after the root entrypoint" ||
    bad "restore setup (exit $rc, config: $cfg): $out"
else
  bad "SETUP_ENV_SCRIPT not set (run through make entrypoint-test)"
fi

# 2. a failing setup command exits 43 and names the command.
run_runner ao-ep-setupfail "$BOOKWORM" -e 'SETUP_COMMANDS=["true", "exit 7"]'
code=$(wait_exit ao-ep-setupfail 60)
logs=$(docker logs ao-ep-setupfail 2>&1)
[ "$code" = 43 ] && ok "failing setup command exits 43" || bad "failing setup exit = $code"
echo "$logs" | grep -q 'setup command 2 failed (exit 7): exit 7' && ok "the failed command is named" || bad "logs: $logs"

# 3. alpine (musl, no bash) exits 42 with a hint.
run_runner ao-ep-alpine "$ALPINE"
code=$(wait_exit ao-ep-alpine 60)
logs=$(docker logs ao-ep-alpine 2>&1)
[ "$code" = 42 ] && ok "$ALPINE exits 42" || bad "$ALPINE exit = $code"
echo "$logs" | grep -q 'image lacks: bash.* glibc' && echo "$logs" | grep -q bookworm && ok "the hint names what is missing" || bad "logs: $logs"

# 3b. an image without git: 42 naming git; bootstrap commands can install it.
run_runner ao-ep-nogit "$NOGIT"
code=$(wait_exit ao-ep-nogit 60)
logs=$(docker logs ao-ep-nogit 2>&1)
[ "$code" = 42 ] && ok "$NOGIT without git exits 42" || bad "$NOGIT exit = $code"
echo "$logs" | grep -q 'image lacks: git' && echo "$logs" | grep -q 'bootstrapCommands' && ok "the hint names git and bootstrapCommands" || bad "logs: $logs"
run_runner ao-ep-bootstrap "$NOGIT" \
  -e 'BOOTSTRAP_COMMANDS=["apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq git >/dev/null"]'
if wait_port ao-ep-bootstrap 240; then
  ok "$NOGIT with a bootstrap command that installs git: opencode serves on :4096"
else
  bad "$NOGIT with bootstrap did not start"
  docker logs --tail 30 ao-ep-bootstrap 2>&1 | sed 's/^/     /'
fi
run_runner ao-ep-bootfail "$NOGIT" -e 'BOOTSTRAP_COMMANDS=["exit 5"]'
code=$(wait_exit ao-ep-bootfail 60)
logs=$(docker logs ao-ep-bootfail 2>&1)
[ "$code" = 43 ] && echo "$logs" | grep -q 'bootstrap command 1 failed (exit 5)' && ok "a failing bootstrap command exits 43 and is named" || bad "bootstrap fail exit = $code: $logs"

# 4. the sandbox image still starts on its own (agent user, no toolbox).
names="$names ao-ep-sandbox"
docker rm -f ao-ep-sandbox >/dev/null 2>&1
docker run -d --name ao-ep-sandbox -e OPENCODE_SERVER_PASSWORD=pw "$SANDBOX_IMAGE" >/dev/null
wait_port ao-ep-sandbox 90 && ok "$SANDBOX_IMAGE starts as before" || {
  bad "$SANDBOX_IMAGE did not start"
  docker logs --tail 30 ao-ep-sandbox 2>&1 | sed 's/^/     /'
}

for n in $names; do docker volume rm -f "${n}-ws" >/dev/null 2>&1; done
if [ "$fails" -gt 0 ]; then
  echo "$fails failed"
  exit 1
fi
echo "all passed"
