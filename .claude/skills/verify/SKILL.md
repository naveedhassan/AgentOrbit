---
name: verify
description: Build, launch and drive AgentOrbit in an isolated compose project to verify a change at runtime.
---

# Verify AgentOrbit at runtime

Run an **isolated** copy so the developer's `agentorbit` stack (port 9091) and its volumes are untouched.

```bash
make sandbox-image toolbox            # sandbox + toolbox images (toolbox volume fills lazily)
cat > /tmp/aoverify.yml <<'EOF'
services:
  orchestrator:
    ports: !override ["9092:8080"]
    environment:
      EXTERNAL_PORT: "9092"
      DOCKER_NETWORK: aoverify_af-internal
      SHARED_TEMPLATES_VOLUME: aoverify_templates
      WORKSPACES_VOLUME: aoverify_workspaces
      TOOLBOX_VOLUME: aoverify_toolbox
      ARTIFACTS_VOLUME: aoverify_artifacts
      WORKSTREAMS_VOLUME: aoverify_workstreams
EOF
docker compose -p aoverify --env-file .env -f docker-compose.yml -f /tmp/aoverify.yml up -d --build
curl -s -c cj.txt -X POST -d 'username=admin&password=dev-password' http://localhost:9092/login
```

- UI is under `/app/` (e.g. `http://localhost:9092/app/factories`), not `/`.
- API returns `{ok,data}`; e.g. `GET /api/factories`, `GET /api/workstreams/<id>/tasks`.
- Sandboxes are `sb-<execID>` / `sc-<execID>` containers; inspect with `docker exec`.
- `/data/workspaces/<execID>` inside the orchestrator container holds each run's `/workspace`.
- Non-repo workstreams avoid GitHub; git flows need a `github` credential (see the scratch-repo memory).
- Stop afterwards: `docker compose -p aoverify ... stop` and `docker stop` any leftover `sb-*` from it.
- Goroutine dump for hangs: `docker kill -s QUIT aoverify-orchestrator-1; docker logs aoverify-orchestrator-1`.
