.PHONY: build run test web-test clean validate-factory sandbox-image toolbox entrypoint-test up down deploy restart-recover logs seed-credential

build:
	go build -o bin/orchestrator ./cmd/orchestrator

validate:
	go build -o bin/validate-template ./cmd/validate-template

# Validate every built-in factory (or one: make validate-factory FACTORY=factories/research).
FACTORY ?= $(patsubst %/,%,$(dir $(wildcard factories/*/factory.yaml)))
validate-factory:
	@go build -o bin/validate-factory ./cmd/validate-factory
	@for f in $(FACTORY); do printf '%s: ' "$$f"; ./bin/validate-factory "$$f" || exit 1; done

run: build
	./bin/orchestrator

test:
	go test ./... -v

web-test:
	cd web && npm test

clean:
	rm -rf bin/
	rm -rf /data/sessions/* /data/artifacts/*

sandbox-image:
	docker build -t af-sandbox:latest -f images/sandbox/Dockerfile .

# The toolbox volume runner images mount at /opt/agentorbit (built from the
# sandbox image; rerun after make sandbox-image).
TOOLBOX_VOLUME ?= agentorbit_toolbox
toolbox:
	docker build -t af-toolbox:latest -f images/toolbox/Dockerfile .
	docker run --rm -v $(TOOLBOX_VOLUME):/out af-toolbox:latest

entrypoint-test:
	AO_DUMP_SETUP_ENV=$(CURDIR)/bin/setup-env.sh go test ./internal -run '^TestDumpSetupEnvScript$$' -count=1 >/dev/null
	SETUP_ENV_SCRIPT=$(CURDIR)/bin/setup-env.sh sh images/sandbox/entrypoint_test.sh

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
