.PHONY: build run test clean sandbox-image up down deploy restart-recover logs seed-credential seed-context7

build:
	go build -o bin/orchestrator ./cmd/orchestrator

validate:
	go build -o bin/validate-template ./cmd/validate-template

run: build
	./bin/orchestrator

test:
	go test ./... -v

clean:
	rm -rf bin/
	rm -rf /data/sessions/* /data/artifacts/*

sandbox-image:
	docker build -t af-sandbox:latest -f images/sandbox/Dockerfile .

up:
	docker compose up -d

down:
	docker compose down

# Build a new image and recreate the container to deploy code changes.
# Data volumes (DB, sessions, artifacts) are preserved across recreates.
deploy:
	docker compose build orchestrator
	docker compose up -d --force-recreate orchestrator

# Use `start` instead of `up -d` to preserve container filesystem
# (avoids re-creating the container and losing the DB on /data).
restart-recover:
	docker compose stop orchestrator
	docker compose start orchestrator

logs:
	docker compose logs -f orchestrator

# Build seed binary, copy into the running orchestrator container, and run it.
# Usage: make seed-credential ARGS="-service foo -auth-type Bearer -token xxx -base-url http://... -templates bar"
seed-credential:
	GOOS=linux GOARCH=amd64 go build -o /tmp/seed-credential ./cmd/seed-credential
	docker cp /tmp/seed-credential agentorbit-orchestrator-1:/tmp/seed-credential
	docker compose exec orchestrator sh -c "CREDENTIAL_MASTER_KEY=$${CREDENTIAL_MASTER_KEY} DB_PATH=/data/orchestrator.db /tmp/seed-credential $(ARGS)"

# Seed the Context7 MCP credential for the library-docs template.
seed-context7:
	GOOS=linux GOARCH=amd64 go build -o /tmp/seed-credential ./cmd/seed-credential
	docker cp /tmp/seed-credential agentorbit-orchestrator-1:/tmp/seed-credential
	docker compose exec orchestrator sh -c "CREDENTIAL_MASTER_KEY=$${CREDENTIAL_MASTER_KEY} DB_PATH=/data/orchestrator.db /tmp/seed-credential -service context7 -auth-type None -base-url https://mcp.context7.com/mcp -templates library-docs"
