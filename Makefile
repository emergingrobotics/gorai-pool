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
#   GORAI_POOL_HOST      ssh host (or user@host) that runs the robot (systemd)
#   GORAI_POOL_CPU       that host's CPU: amd64 or arm64
#   GORAI_POOL_DATA_DIR  where NATS, VictoriaMetrics and the Pentair session live there
envrc = $(shell sed -nE 's/^(export )?$(1)=//p' .envrc 2>/dev/null | tail -1 | tr -d "\"'")
GORAI_POOL_HOST     ?= $(call envrc,GORAI_POOL_HOST)
GORAI_POOL_CPU      ?= $(or $(call envrc,GORAI_POOL_CPU),arm64)
GORAI_POOL_DATA_DIR ?= $(or $(call envrc,GORAI_POOL_DATA_DIR),/var/lib/gorai-pool)
ROBOT_DIR           := /opt/gorai-pool
# Extra settings for install-services, e.g. INSTALL_ENV="VM_RETENTION=5y"
INSTALL_ENV     ?=
CROSS_BINARY    := $(BINARY)-linux-$(GORAI_POOL_CPU)
REQUIRE_HOST     = @test -n "$(GORAI_POOL_HOST)" || { echo "set GORAI_POOL_HOST in .envrc (or make $@ GORAI_POOL_HOST=nano1)"; exit 1; }

# Bus for watch / sample-now / swim-today: the local compose stack (NATS_PORT in
# .envrc), or HOST=nano1 for the systemd stack on a deploy host (port 4222).
HOST ?=
TOOL_NATS = $(if $(HOST),nats://$(HOST):4222,nats://localhost:$(or $(call envrc,NATS_PORT),4222))

# .envrc (direnv style, `export KEY=value`) feeds both the robot's environment
# (env_file in compose.yaml) and compose's own ${...} substitutions.
COMPOSE := docker compose --env-file .envrc

# Docker cannot run containers when its storage sits on an overlayfs root
# (FriendlyELEC images and others; docs/docker-storage.md). Fail early with the fix.
DOCKER_PREFLIGHT = @scripts/docker-storage.sh check --quiet || { scripts/docker-storage.sh check; exit 1; }

.DEFAULT_GOAL := help

.PHONY: help build build-cross build-arm64 run test test-race check stack-up stack-down stack-logs stack-status sample-now swim-today watch nats-up nats-down vm-up vm-down vm-logs deploy install-services host-status host-logs docker-check docker-fix clean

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

watch: ## Live view of the bus (pump, heat pump, samples, problems); HOST=nano1 for the deploy host
	@TZ=$$(sed -nE 's/.*"timezone": *"([^"]+)".*/\1/p' $(ROBOT_CONFIG) | head -1) GOWORK=off go run ./cmd/pool-watch -nats $(TOOL_NATS)

sample-now: ## Run a pool sample now and watch it; HOST=nano1 for the deploy host
	@GOWORK=off go run ./cmd/sample-now -nats $(TOOL_NATS)

swim-today: ## Swim window for today only: make swim-today HOST=nano1 W=12:00-14:00 (W=none, W=clear; no W shows it)
	@GOWORK=off go run ./cmd/swim-today -nats $(TOOL_NATS) $(W)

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

deploy: build-cross ## Update the robot on GORAI_POOL_HOST (binary + robot.json; validated, then restarted)
	$(REQUIRE_HOST)
	@ssh $(GORAI_POOL_HOST) 'test -w $(ROBOT_DIR) && systemctl cat gorai-pool.service >/dev/null 2>&1' || { echo "gorai-pool is not installed on $(GORAI_POOL_HOST): make install-services first"; exit 1; }
	scp -q $(CROSS_BINARY) $(GORAI_POOL_HOST):$(ROBOT_DIR)/gorai-pool.new
	scp -q $(ROBOT_CONFIG) $(GORAI_POOL_HOST):$(ROBOT_DIR)/robot.new.json
	ssh $(GORAI_POOL_HOST) 'set -e; cd $(ROBOT_DIR); chmod 0755 gorai-pool.new; \
		./gorai-pool.new validate robot.new.json >/dev/null || { ./gorai-pool.new validate robot.new.json; rm -f gorai-pool.new robot.new.json; exit 1; }; \
		mv -f gorai-pool.new gorai-pool; mv -f robot.new.json robot.json; \
		echo "restarting gorai-pool (a running sample gets up to 3m to finish)"; \
		sudo -n systemctl restart gorai-pool.service; sleep 5; \
		systemctl is-active --quiet gorai-pool.service || { journalctl -u gorai-pool -n 30 --no-pager; exit 1; }; \
		echo "gorai-pool running on $$(hostname)"'

install-services: build-cross ## Install NATS + VictoriaMetrics + robot as systemd services on GORAI_POOL_HOST (sudo there; stops the Docker stack)
	$(REQUIRE_HOST)
	@test -f .envrc || { echo "no .envrc: cp .envrc.example .envrc and fill in the logins"; exit 1; }
	@stage=$$(ssh $(GORAI_POOL_HOST) 'umask 077; mktemp -d /tmp/gorai-pool-install.XXXXXX') && \
	trap "ssh $(GORAI_POOL_HOST) 'rm -rf $$stage'" EXIT && \
	scp -q scripts/install-services.sh $(CROSS_BINARY) $(ROBOT_CONFIG) .envrc $(GORAI_POOL_HOST):$$stage/ && \
	ssh -t $(GORAI_POOL_HOST) "sudo env DATA_DIR=$(GORAI_POOL_DATA_DIR) $(INSTALL_ENV) \
		ROBOT_BIN=$$stage/$(notdir $(CROSS_BINARY)) ROBOT_CONFIG=$$stage/$(notdir $(ROBOT_CONFIG)) ROBOT_ENV=$$stage/.envrc \
		bash $$stage/install-services.sh"

host-status: ## Show the systemd stack on GORAI_POOL_HOST
	$(REQUIRE_HOST)
	@ssh $(GORAI_POOL_HOST) 'systemctl --no-pager status nats-server victoriametrics gorai-pool | grep -E "^[^ ]|Active:"'

host-logs: ## Follow the robot's journal on GORAI_POOL_HOST
	$(REQUIRE_HOST)
	ssh -t $(GORAI_POOL_HOST) 'journalctl -u gorai-pool -f -n 100'

docker-check: ## Check that Docker can run containers on this host's storage (overlayfs root)
	@scripts/docker-storage.sh check

docker-fix: ## Move Docker's storage off an overlayfs root on this host (sudo; stops Docker)
	sudo scripts/docker-storage.sh fix

clean: ## Remove build output
	rm -rf bin/
