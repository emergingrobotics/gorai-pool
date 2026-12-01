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

# AWS host (er-pool, built by er/aws/servers/terraform pool.tf). S3 release bucket
# and SSM logins parameter are the source of truth there; the instance installs
# from them at first boot and whenever aws-release asks it to.
POOL_AWS_PROFILE    ?= $(or $(call envrc,POOL_AWS_PROFILE),herlein-main-2025)
POOL_AWS_REGION     ?= $(or $(call envrc,POOL_AWS_REGION),us-west-2)
POOL_RELEASE_BUCKET ?= $(call envrc,POOL_RELEASE_BUCKET)
POOL_ENV_PARAMETER  ?= $(or $(call envrc,POOL_ENV_PARAMETER),/er/pool/gorai-pool-env)
POOL_INSTANCE_NAME  ?= er-pool
AWS_POOL = aws --profile $(POOL_AWS_PROFILE) --region $(POOL_AWS_REGION)
# er-gorai-pool-<account> unless POOL_RELEASE_BUCKET is set (terraform output pool_release_bucket).
POOL_BUCKET = $(or $(POOL_RELEASE_BUCKET),er-gorai-pool-$$($(AWS_POOL) sts get-caller-identity --query Account --output text))
POOL_INSTANCE = $$($(AWS_POOL) ec2 describe-instances --filters Name=tag:Name,Values=$(POOL_INSTANCE_NAME) Name=instance-state-name,Values=running --query 'Reservations[].Instances[].InstanceId' --output text)

# Bus for watch / sample-now / swim-today: HOST=nano1 for the pool host (port 4222),
# or without HOST the local Docker test stack (NATS_PORT in .envrc).
HOST ?=
TOOL_NATS = $(if $(HOST),nats://$(HOST):4222,nats://localhost:$(or $(call envrc,NATS_PORT),4222))

# Docker is for local testing only; the pool host runs systemd services
# (install-services, deploy). .envrc (direnv style, `export KEY=value`) feeds both
# the robot's environment (env_file in compose.yaml) and compose's ${...}.
COMPOSE := docker compose --env-file .envrc

.DEFAULT_GOAL := help

.PHONY: help build build-cross build-arm64 run test test-race check stack-up stack-down stack-logs stack-status sample-now swim-today watch nats-up nats-down vm-up vm-down vm-logs deploy install-services host-status host-logs aws-env aws-release aws-status clean

help: ## Show this help
	@grep -E '^[a-zA-Z0-9_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-12s\033[0m %s\n", $$1, $$2}'

build: ## Build bin/gorai-pool for this host
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -o $(BINARY) .

build-cross: ## Cross-compile for the deploy host (linux/GORAI_POOL_CPU)
	@case "$(GORAI_POOL_CPU)" in amd64|arm64) ;; *) echo "GORAI_POOL_CPU must be amd64 or arm64, not '$(GORAI_POOL_CPU)'"; exit 1;; esac
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GORAI_POOL_CPU) go build -o $(CROSS_BINARY) .

build-arm64: ## Cross-compile for linux/arm64 (Raspberry Pi, Jetson Nano, ...)
	$(MAKE) build-cross GORAI_POOL_CPU=arm64

run: build ## Local test: run the robot here against NATS_URL (reads .envrc; drives the real pump!)
	@[ -f .envrc ] && . ./.envrc; NATS_URL=$${NATS_URL:-$(NATS_URL)} ./$(BINARY) run $(ROBOT_CONFIG)

test: ## Run unit tests
	go test ./...

test-race: ## Run unit tests with the race detector
	go test -race ./...

check: ## gofmt check, go vet, tests with -race
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo "gofmt needed"; exit 1; }
	go vet ./...
	go test -race ./...

stack-up: ## Local test: build and start NATS + VictoriaMetrics + robot in Docker (drives the real pump!)
	@test -f .envrc || { echo "no .envrc: cp .envrc.example .envrc and fill in the logins"; exit 1; }
	@d=$$(sed -nE 's/^(export )?POOL_DATA_DIR=//p' .envrc | grep . || echo ./data); mkdir -p $$d/nats $$d/vm
	$(COMPOSE) up -d --build

stack-down: ## Local test: stop the Docker stack (data stays in ./data)
	$(COMPOSE) down

stack-logs: ## Local test: follow the Docker robot's logs
	$(COMPOSE) logs -f --tail=100 robot

watch: ## Live view of the bus (pump, heat pump, samples, problems); HOST=nano1 for the deploy host
	@TZ=$$(sed -nE 's/.*"timezone": *"([^"]+)".*/\1/p' $(ROBOT_CONFIG) | head -1) GOWORK=off go run ./cmd/pool-watch -nats $(TOOL_NATS)

sample-now: ## Run a pool sample now and watch it; HOST=nano1 for the deploy host
	@GOWORK=off go run ./cmd/sample-now -nats $(TOOL_NATS)

swim-today: ## Swim window for today only: make swim-today HOST=nano1 W=12:00-14:00 (W=none, W=clear; no W shows it)
	@GOWORK=off go run ./cmd/swim-today -nats $(TOOL_NATS) $(W)

stack-status: ## Local test: containers and what is being recorded
	@$(COMPOSE) ps --format '  {{.Service}}: {{.State}} ({{.Status}})'
	@python3 scripts/stack_status.py http://localhost:$$(sed -nE 's/^(export )?VM_PORT=//p' .envrc 2>/dev/null | grep . || echo 8428)

nats-up: ## Local test: NATS (JetStream) in Docker on :4222, monitor :8222
	mkdir -p $(NATS_DATA)
	docker run -d --rm --name $(NATS_CONTAINER) -p 4222:4222 -p 8222:8222 -v $(NATS_DATA):/data \
		$(NATS_IMAGE) -js -sd /data -m 8222

nats-down: ## Local test: stop the NATS container (JetStream data stays in data/nats)
	docker stop $(NATS_CONTAINER)

vm-up: ## Local test: VictoriaMetrics in Docker on :8428 (vmui at http://localhost:8428/vmui)
	mkdir -p $(VM_DATA)
	docker run -d --rm --name $(VM_CONTAINER) -p 8428:8428 -v $(VM_DATA):/storage \
		$(VM_IMAGE) -storageDataPath=/storage -retentionPeriod=$(VM_RETENTION)

vm-down: ## Local test: stop the VictoriaMetrics container (data stays in data/vm)
	docker stop $(VM_CONTAINER)

vm-logs: ## Local test: follow the VictoriaMetrics container logs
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

install-services: build-cross ## Install NATS + VictoriaMetrics + robot as systemd services on GORAI_POOL_HOST (sudo there)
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

aws-env: ## AWS: store the PENTAIR_*/AQUATEMP_* logins from .envrc in SSM (POOL_ENV_PARAMETER)
	@test -f .envrc || { echo "no .envrc: cp .envrc.example .envrc and fill in the logins"; exit 1; }
	@f=$$(mktemp); trap 'rm -f "$$f"' EXIT; chmod 600 "$$f"; \
	sed -nE 's/^[[:space:]]*(export[[:space:]]+)?((PENTAIR|AQUATEMP)_[A-Z0-9_]+=.*)$$/\2/p' .envrc | grep -v '^PENTAIR_TOKEN_FILE=' > "$$f"; \
	grep -q '^PENTAIR_USERNAME=.' "$$f" && grep -q '^AQUATEMP_USERNAME=.' "$$f" || { echo ".envrc needs PENTAIR_USERNAME and AQUATEMP_USERNAME"; exit 1; }; \
	$(AWS_POOL) ssm put-parameter --name $(POOL_ENV_PARAMETER) --type SecureString --overwrite \
		--value "file://$$f" --query Version --output text >/dev/null && \
	echo "logins stored in SSM $(POOL_ENV_PARAMETER) ($$(cut -d= -f1 "$$f" | tr '\n' ' '))"

aws-release: build-arm64 ## AWS: publish robot (binary, robot.json, installer) to S3 and reinstall it on er-pool
	@b=$(POOL_BUCKET); \
	$(AWS_POOL) s3 cp --quiet $(BINARY)-linux-arm64 s3://$$b/release/gorai-pool && \
	$(AWS_POOL) s3 cp --quiet $(ROBOT_CONFIG) s3://$$b/release/robot.json && \
	$(AWS_POOL) s3 cp --quiet scripts/install-services.sh s3://$$b/release/install-services.sh && \
	echo "published to s3://$$b/release/ ($$(git describe --always --dirty))"; \
	iid=$(POOL_INSTANCE); \
	if [ -z "$$iid" ] || [ "$$iid" = None ]; then echo "no running $(POOL_INSTANCE_NAME): it installs this release at first boot"; exit 0; fi; \
	cid=$$($(AWS_POOL) ssm send-command --instance-ids $$iid --document-name AWS-RunShellScript \
		--comment "gorai-pool release" --parameters commands=/opt/bootstrap/install-gorai-pool.sh \
		--query Command.CommandId --output text) && \
	echo "installing on $$iid (SSM command $$cid; a running sample gets up to 3m)..." && \
	$(AWS_POOL) ssm wait command-executed --command-id $$cid --instance-id $$iid 2>/dev/null; \
	$(AWS_POOL) ssm get-command-invocation --command-id $$cid --instance-id $$iid \
		--query '[Status,StandardOutputContent,StandardErrorContent]' --output text | tail -25

aws-status: ## AWS: er-pool instance and the three services on it (via SSM)
	@iid=$(POOL_INSTANCE); [ -n "$$iid" ] && [ "$$iid" != None ] || { echo "no running $(POOL_INSTANCE_NAME)"; exit 1; }; \
	cid=$$($(AWS_POOL) ssm send-command --instance-ids $$iid --document-name AWS-RunShellScript \
		--parameters 'commands=["systemctl is-active nats-server victoriametrics gorai-pool zerotier-one er-dev-bootstrap || true","zerotier-cli listnetworks | tail -n +2"]' \
		--query Command.CommandId --output text) && \
	$(AWS_POOL) ssm wait command-executed --command-id $$cid --instance-id $$iid 2>/dev/null; \
	echo "$(POOL_INSTANCE_NAME) $$iid"; \
	$(AWS_POOL) ssm get-command-invocation --command-id $$cid --instance-id $$iid --query StandardOutputContent --output text

clean: ## Remove build output
	rm -rf bin/
