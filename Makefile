BINARY       := bin/gorai-pool
ROBOT_CONFIG ?= robot.json
GOOS         ?= $(shell go env GOOS)
GOARCH       ?= $(shell go env GOARCH)

NATS_URL       ?= nats://localhost:4222
NATS_CONTAINER ?= gorai-pool-nats
NATS_IMAGE     ?= nats:2.12
NATS_DATA      ?= $(CURDIR)/data/nats

VM_CONTAINER ?= gorai-pool-vm
VM_IMAGE     ?= victoriametrics/victoria-metrics:v1.110.0
VM_DATA      ?= $(CURDIR)/data/vm
VM_RETENTION ?= 2y

# Deploy target, from .envrc unless set on the command line or in the environment:
#   GORAI_POOL_HOST  ssh host (or user@host) to copy the robot to
#   GORAI_POOL_CPU   that host's CPU: amd64 or arm64
envrc = $(shell sed -nE 's/^(export )?$(1)=//p' .envrc 2>/dev/null | tail -1 | tr -d "\"'")
GORAI_POOL_HOST ?= $(call envrc,GORAI_POOL_HOST)
GORAI_POOL_CPU  ?= $(or $(call envrc,GORAI_POOL_CPU),arm64)
DEPLOY_DIR      ?= gorai-pool
# Extra settings for install-services, e.g. INSTALL_ENV="DATA_DIR=/mnt/nvme/gorai-pool"
INSTALL_ENV     ?=
CROSS_BINARY    := $(BINARY)-linux-$(GORAI_POOL_CPU)

# .envrc (direnv style, `export KEY=value`) feeds both the robot's environment
# (env_file in compose.yaml) and compose's own ${...} substitutions.
COMPOSE := docker compose --env-file .envrc

# Docker cannot run containers when its storage sits on an overlayfs root
# (FriendlyELEC images and others; docs/docker-storage.md). Fail early with the fix.
DOCKER_PREFLIGHT = @scripts/docker-storage.sh check --quiet || { scripts/docker-storage.sh check; exit 1; }

.DEFAULT_GOAL := help

.PHONY: help build build-cross build-arm64 run test test-race check stack-up stack-down stack-logs stack-status sample-now swim-today watch nats-up nats-down vm-up vm-down vm-logs deploy install-services docker-check docker-fix clean

help: ## Show this help
	@grep -E '^[a-zA-Z0-9_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-12s\033[0m %s\n", $$1, $$2}'

build: ## Build bin/gorai-pool for this host
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -o $(BINARY) .

build-cross: ## Cross-compile for the deploy host (linux/GORAI_POOL_CPU)
	@case "$(GORAI_POOL_CPU)" in amd64|arm64) ;; *) echo "GORAI_POOL_CPU must be amd64 or arm64, not '$(GORAI_POOL_CPU)'"; exit 1;; esac
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GORAI_POOL_CPU) go build -o $(CROSS_BINARY) .

build-arm64: ## Cross-compile for linux/arm64 (Raspberry Pi, Jetson Nano, ...)
	$(MAKE) build-cross GORAI_POOL_CPU=arm64

run: build ## Run the robot on this host against NATS_URL (reads .envrc if present)
	@[ -f .envrc ] && . ./.envrc; NATS_URL=$${NATS_URL:-$(NATS_URL)} ./$(BINARY) run $(ROBOT_CONFIG)

test: ## Run unit tests
	go test ./...

test-race: ## Run unit tests with the race detector
	go test -race ./...

check: ## gofmt check, go vet, tests with -race
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo "gofmt needed"; exit 1; }
	go vet ./...
	go test -race ./...

stack-up: ## Build and start NATS + VictoriaMetrics + robot in Docker (needs .envrc)
	@test -f .envrc || { echo "no .envrc: cp .envrc.example .envrc and fill in the logins"; exit 1; }
	$(DOCKER_PREFLIGHT)
	@d=$$(sed -nE 's/^(export )?POOL_DATA_DIR=//p' .envrc | grep . || echo ./data); mkdir -p $$d/nats $$d/vm
	$(COMPOSE) up -d --build

stack-down: ## Stop the stack (data stays in ./data)
	$(COMPOSE) down

stack-logs: ## Follow the robot's logs
	$(COMPOSE) logs -f --tail=100 robot

watch: ## Live view of the running stack's bus (pump, heat pump, samples, problems)
	@. ./.envrc 2>/dev/null; TZ=$$(sed -nE 's/.*"timezone": *"([^"]+)".*/\1/p' $(ROBOT_CONFIG) | head -1) GOWORK=off go run ./cmd/pool-watch -nats nats://localhost:$${NATS_PORT:-4222}

sample-now: ## Run a pool sample now on the running stack and watch it
	@GOWORK=off go run ./cmd/sample-now -nats nats://localhost:$$(sed -nE 's/^(export )?NATS_PORT=//p' .envrc 2>/dev/null | grep . || echo 4222)

swim-today: ## Swim window for today only: make swim-today W=12:00-14:00 (W=none, W=clear; no W shows it)
	@GOWORK=off go run ./cmd/swim-today -nats nats://localhost:$$(sed -nE 's/^(export )?NATS_PORT=//p' .envrc 2>/dev/null | grep . || echo 4222) $(W)

stack-status: ## Show containers and what is being recorded
	@$(COMPOSE) ps --format '  {{.Service}}: {{.State}} ({{.Status}})'
	@python3 scripts/stack_status.py http://localhost:$$(sed -nE 's/^(export )?VM_PORT=//p' .envrc 2>/dev/null | grep . || echo 8428)

nats-up: ## Start the external NATS bus (JetStream) in Docker on :4222, monitor :8222
	$(DOCKER_PREFLIGHT)
	mkdir -p $(NATS_DATA)
	docker run -d --rm --name $(NATS_CONTAINER) -p 4222:4222 -p 8222:8222 -v $(NATS_DATA):/data \
		$(NATS_IMAGE) -js -sd /data -m 8222

nats-down: ## Stop the NATS container (JetStream data stays in data/nats)
	docker stop $(NATS_CONTAINER)

vm-up: ## Start VictoriaMetrics in Docker on :8428 (vmui at http://localhost:8428/vmui)
	$(DOCKER_PREFLIGHT)
	mkdir -p $(VM_DATA)
	docker run -d --rm --name $(VM_CONTAINER) -p 8428:8428 -v $(VM_DATA):/storage \
		$(VM_IMAGE) -storageDataPath=/storage -retentionPeriod=$(VM_RETENTION)

vm-down: ## Stop the VictoriaMetrics container (data stays in data/vm)
	docker stop $(VM_CONTAINER)

vm-logs: ## Follow VictoriaMetrics logs
	docker logs -f $(VM_CONTAINER)

deploy: build-cross ## Copy the binary and robot.json to GORAI_POOL_HOST:~/gorai-pool/
	@test -n "$(GORAI_POOL_HOST)" || { echo "set GORAI_POOL_HOST in .envrc (or make deploy GORAI_POOL_HOST=nano1)"; exit 1; }
	ssh $(GORAI_POOL_HOST) 'mkdir -p ~/$(DEPLOY_DIR)'
	scp $(CROSS_BINARY) $(GORAI_POOL_HOST):~/$(DEPLOY_DIR)/gorai-pool
	scp $(ROBOT_CONFIG) $(GORAI_POOL_HOST):~/$(DEPLOY_DIR)/robot.json

install-services: ## Install NATS + VictoriaMetrics as systemd services on GORAI_POOL_HOST (sudo there)
	@test -n "$(GORAI_POOL_HOST)" || { echo "set GORAI_POOL_HOST in .envrc (or make install-services GORAI_POOL_HOST=nano1)"; exit 1; }
	scp scripts/install-services.sh $(GORAI_POOL_HOST):/tmp/gorai-pool-install-services.sh
	ssh -t $(GORAI_POOL_HOST) 'sudo $(INSTALL_ENV) bash /tmp/gorai-pool-install-services.sh; rc=$$?; rm -f /tmp/gorai-pool-install-services.sh; exit $$rc'

docker-check: ## Check that Docker can run containers on this host's storage (overlayfs root)
	@scripts/docker-storage.sh check

docker-fix: ## Move Docker's storage off an overlayfs root on this host (sudo; stops Docker)
	sudo scripts/docker-storage.sh fix

clean: ## Remove build output
	rm -rf bin/
