# AgentOrbit

AgentOrbit is a production-grade orchestration engine for running isolated AI agents in Docker sandboxes, powered by [OpenCode](https://opencode.ai) and Claude.

Each agent invocation gets a dedicated, ephemeral container. The orchestrator manages the full lifecycle: provisioning, execution, real-time SSE streaming, artifact collection, and automatic crash recovery — with no shared state between runs.

---

## How it works

```
User / API
    │
    ▼
POST /api/invoke  ─────► Orchestrator (state machine)
                               │
                    ┌──────────▼──────────┐
                    │  Docker sandbox     │
                    │  af-sandbox:latest  │
                    │  ┌───────────────┐  │
                    │  │  OpenCode     │  │
                    │  │  (port 4096)  │  │
                    │  └───────────────┘  │
                    └─────────────────────┘
                               │
                    SSE stream ◄──── live events
                    Artifacts  ◄──── output files
                    SQLite     ◄──── state + audit log
```

1. A request hits `POST /api/invoke` with a template ID and prompt parameters.
2. The orchestrator queues the execution and spins up a fresh Docker container.
3. OpenCode boots inside the sandbox, receives the prompt, and runs the agent.
4. Events stream back in real time via SSE. Outputs are collected on completion.
5. The container is stopped and removed. State persists in SQLite.

---

## Prerequisites

- Docker (with `/var/run/docker.sock` accessible)
- Go 1.25+ (for local development)
- [OpenRouter](https://openrouter.ai) API key
- `lvh.me` or a wildcard DNS domain for sandbox subdomains

---

## Quick start

```bash
# 1. Build the sandbox image
make sandbox-image

# 2. Create .env with your keys
cat > .env <<EOF
OPENROUTER_API_KEY=<your-openrouter-key>
CREDENTIAL_MASTER_KEY=$(openssl rand -hex 32)
EOF

# 3. Start
make up

# 4. Open the dashboard
open http://localhost:9091
```

Default login: `admin` / `dev-password` (set by `ADMIN_USERNAME` and `ADMIN_PASSWORD` in `docker-compose.yml`). The admin account is created on first start; an admin adds other users with `POST /api/users` (`{"username", "password", "is_admin"}`).

---

## Configuration

All configuration is via environment variables. The `docker-compose.yml` covers most defaults.

| Variable | Default | Description |
|---|---|---|
| `OPENROUTER_API_KEY` | — | **Required.** OpenRouter API key. |
| `CREDENTIAL_MASTER_KEY` | — | 64-char hex key for encrypting stored credentials. |
| `ADMIN_USERNAME` | `admin` | Username of the first (admin) account, created on first start. |
| `ADMIN_PASSWORD` | — | **Required.** Password for the first account (min 8 characters). `SHARED_PASSWORD` is accepted as a fallback. |
| `BASE_DOMAIN` | `lvh.me` | Wildcard domain for sandbox reverse proxy subdomains. |
| `SCHEME` | `http` | `http` or `https`. |
| `EXTERNAL_PORT` | `9091` | External port (used in proxy URLs). |
| `LISTEN_ADDR` | `:8080` | Internal listen address. |
| `DB_PATH` | `/data/orchestrator.db` | SQLite database path. |
| `SANDBOX_IMAGE` | `af-sandbox:latest` | Docker image used for sandboxes. |
| `DOCKER_NETWORK` | `af-network` | Docker bridge network for sandbox communication. |
| `OPENROUTER_BASE_URL` | `https://openrouter.ai/api/v1` | LLM provider base URL. |
| `HOST_BIND_MOUNTS` | `false` | Host-run mode: when running the orchestrator outside compose, set `true` so sandboxes bind-mount `$DATA_ROOT/artifacts/<exec>` and `$DATA_ROOT/workstreams/<ws>` instead of named-volume subpaths (which only exist inside the compose stack). Leave unset under compose. |
| `GITHUB_REPO_ALLOWLIST` | — | Comma-separated `owner/repo` or `owner/*` entries: the repositories users who are not admins may start workstreams on. Workstream git pushes and PR calls use the orchestrator's GitHub token, so with no entry only admins can use a repository. Admins may use any. |
| `NOTIFY_ALLOW_PRIVATE_WEBHOOKS` | `false` | Workstream notification webhooks refuse loopback, private (RFC1918, fc00::/7), link-local (169.254.0.0/16 incl. the cloud metadata address, fe80::/10) and unspecified targets, checked at validation and again when connecting. Set `true` only if your receiver is on an internal address. Does not affect template delivery webhooks. |
| `SHARED_TEMPLATES_VOLUME` | — | Docker volume name for shared template files. |
| `SHARED_TEMPLATES_DIR` | — | Mount path for shared templates inside the container. |

**Hardcoded limits:**

| Limit | Value |
|---|---|
| Execution timeout | 15 minutes |
| Idle sandbox TTL | 30 minutes |
| Max concurrent provisions | 5 |
| Max retry attempts | 3 |

---

## Templates

Templates are JSON files in `templates/` that define an agent's model, data sources, parameters, and behaviour.

| Template | Model | Description |
|---|---|---|
| `explorer` | Claude Sonnet 4 | Explores the knowledge base and surfaces relevant documents. |
| `kb-assistant` | Claude Sonnet 4 | Q&A assistant over the knowledge base. |
| `data-analyzer` | Claude Sonnet 4 | Researches and analyzes live data, trends, and benchmarks. |
| `shell-tutor` | Claude Sonnet 4 | Teaches bash/shell commands interactively. |
| `ipl-standings` | Claude Sonnet 4 | Cricket data analysis. |
| `quick-test` | Claude Sonnet 4 | Minimal smoke-test template. |

**Template schema (`template.json`):**

```json
{
  "id": "explorer",
  "name": "Knowledge Explorer",
  "version": "1.0.0",
  "description": "...",
  "model": "openrouter/anthropic/claude-sonnet-4",
  "data_sources": ["/home/agent/knowledge-base"],
  "credentials": [],
  "sandbox_strategy": "per-execution",
  "params": {
    "query": { "type": "string", "description": "What to look for" }
  },
  "examples": ["Find articles about API design patterns"]
}
```

---

## API

All endpoints except `/login` require a session cookie obtained by posting to `/login`.

### Invoke an agent

```
POST /api/invoke
Content-Type: application/json

{
  "template_id": "explorer",
  "params": { "query": "API design patterns" },
  "trigger_source": "api"
}
```

Pass `Idempotency-Key: <uuid>` to deduplicate retried requests.

**Response (202):**

```json
{
  "ok": true,
  "data": {
    "execution_id": "3b3c1e2a-...",
    "state": "queued",
    "poll": "/api/executions/3b3c1e2a-..."
  }
}
```

### Poll an execution

```
GET /api/executions/{id}
```

Returns execution state, output, chat log, artifact paths, and state transition history.

### List templates

```
GET /api/templates
```

### Execution states

```
received → queued → provisioning → executing → collecting → delivering → completed
                         │
                      (error) → retrying → dead_letter (after 3 attempts)

executing → timed_out → retrying
          → failed (non-retryable)
```

---

## Sandbox access

While an execution is running, the sandbox OpenCode UI is accessible directly via subdomain:

```
http://sb-{execution-id}.lvh.me:9091
```

The orchestrator reverse-proxies subdomain requests to the correct container over the Docker bridge network.

---

## Development

```bash
# Build binary
make build

# Run tests
make test

# Run locally (requires env vars set)
make run

# Validate a template file
make validate
./bin/validate-template templates/explorer/template.json

# Rebuild and redeploy (preserves data volumes)
make deploy

# Restart without recreating container (preserves container filesystem)
make restart-recover

# Tail logs
make logs

# Add an MCP server to the connectors catalog with a shared connection
make seed-credential ARGS="-service foo -auth-type Bearer -token xxx -base-url https://mcp.example.com/mcp"
# Set the shared GitHub token (git pushes, PRs and the built-in github MCP server)
make seed-credential ARGS="-service github -token xxx"
# Users connect their own tokens in the web app under Connectors (/app/connectors);
# their workstreams then act as them, and fall back to the shared connection.
```

### Project structure

```
agentorbit/
├── cmd/
│   ├── orchestrator/       # Main binary entry point
│   ├── seed-credential/    # CLI to inject credentials into the running DB
│   └── validate-template/  # CLI to validate template JSON files
├── internal/
│   ├── orchestrator.go     # Core state machine
│   ├── executor.go         # Background execution loop
│   ├── manager.go          # Docker container lifecycle
│   ├── opencode.go         # OpenCode HTTP client
│   ├── server.go           # HTTP routes, auth, reverse proxy
│   ├── store*.go           # SQLite persistence layer
│   ├── templates.go        # Template registry
│   ├── credential_store.go # Encrypted credential storage
│   ├── chat*.go            # Chat UI relay and session bridge
│   └── *.html              # Embedded dashboard and sandbox UI
├── images/sandbox/         # Dockerfile for the af-sandbox image
├── templates/              # Agent template definitions
└── docker-compose.yml
```

---

## Tech stack

- **Go** — Orchestrator, API server, reverse proxy
- **SQLite** — Execution state, audit log, credential store (WAL mode)
- **Docker** — Sandbox container lifecycle
- **OpenCode** — Agent runtime inside each sandbox
- **OpenRouter** — LLM provider (Claude, Minimax, etc.)
- **Docker Compose** — Local and production deployment
