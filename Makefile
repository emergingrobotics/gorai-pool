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
envrc = $(shell sed -nE 's/^(export )?$(1)=//p' .envrc 2>/dev/null | tail -1 | sed -E 's/[[:space:]]+\#.*$$//' | tr -d "\"'")
GORAI_POOL_HOST     ?= $(call envrc,GORAI_POOL_HOST)
GORAI_POOL_CPU      ?= $(or $(call envrc,GORAI_POOL_CPU),arm64)
GORAI_POOL_DATA_DIR ?= $(or $(call envrc,GORAI_POOL_DATA_DIR),/var/lib/gorai-pool)
ROBOT_DIR           := /opt/gorai-pool
# Extra settings for install-services, e.g. INSTALL_ENV="VM_RETENTION=5y"
INSTALL_ENV     ?=
CROSS_BINARY    := $(BINARY)-linux-$(GORAI_POOL_CPU)
REQUIRE_HOST     = @test -n "$(GORAI_POOL_HOST)" || { echo "set GORAI_POOL_HOST in .envrc (or make $@ GORAI_POOL_HOST=nano1)"; exit 1; }

# AWS host (er-pool, built by er/aws/servers/terraform pool.tf). Every step is
# explicit: aws-publish copies a release to S3, aws-install has the instance
# install it (never changing whether the robot runs), aws-start / aws-stop decide
# whether the robot drives the pump. Nothing starts the robot on its own.
POOL_AWS_PROFILE    ?= $(or $(call envrc,POOL_AWS_PROFILE),herlein-main-2025)
POOL_AWS_REGION     ?= $(or $(call envrc,POOL_AWS_REGION),us-west-2)
POOL_RELEASE_BUCKET ?= $(call envrc,POOL_RELEASE_BUCKET)
POOL_ENV_PARAMETER  ?= $(or $(call envrc,POOL_ENV_PARAMETER),/er/pool/gorai-pool-env)
POOL_INSTANCE_NAME  ?= er-pool
AWS_POOL = aws $(AWS_PROFILE_ARG) --region $(POOL_AWS_REGION)

# The AWS key is sops-encrypted and unlocked by the YubiKey (~/.secrets/aws.env).
# The aws-* goals re-run themselves under withaws, so one PIN + touch covers every
# aws call of the command instead of one per call (credential_process). Under
# withaws --profile is dropped: with it the CLI ignores the key in the
# environment and asks the YubiKey again. _WITHAWS stops the re-run from looping
# on a host without aws.env (it then falls back to the profile).
WITHAWS         := $(if $(AWS_ACCESS_KEY_ID)$(_WITHAWS),,$(shell command -v withaws 2>/dev/null))
AWS_GOALS       := $(filter aws-%,$(MAKECMDGOALS))
# ssh goals, wrapped too when their host is an AWS one (er-*, ssh over SSM).
SSH_GOALS       := $(filter deploy install-services host-status host-logs uninstall-services,$(MAKECMDGOALS))
WRAP_GOALS      := $(AWS_GOALS) $(if $(filter er-%,$(GORAI_POOL_HOST) $(UNINSTALL_HOST)),$(SSH_GOALS))
WRAP_GOALS      := $(strip $(WRAP_GOALS))
AWS_PROFILE_ARG  = $(if $(AWS_ACCESS_KEY_ID),,--profile $(POOL_AWS_PROFILE))

# GitHub: the token is sops-encrypted too (~/.secrets/gh.env). Targets that talk
# to GitHub re-run under withgh: gh gets the token and git reaches github.com
# over HTTPS with it, so the whole target costs one PIN + touch instead of an
# SSH touch per git connection.
WITHGH := $(if $(_WITHGH),,$(shell command -v withgh 2>/dev/null))
# er-gorai-pool-<account> unless POOL_RELEASE_BUCKET is set (terraform output pool_release_bucket).
POOL_BUCKET = $(or $(POOL_RELEASE_BUCKET),er-gorai-pool-$$($(AWS_POOL) sts get-caller-identity --query Account --output text))
AWS_SSM = POOL_AWS_PROFILE=$(POOL_AWS_PROFILE) POOL_AWS_REGION=$(POOL_AWS_REGION) POOL_INSTANCE_NAME=$(POOL_INSTANCE_NAME) scripts/aws-ssm.sh

# Bus for watch / sample-now / swim-today / web-run: HOST=<pool host> (ssh name,
# e.g. er-pool over SSM), or without HOST the local Docker test stack (NATS_PORT in
# .envrc). The pool host's NATS and VictoriaMetrics listen on its 127.0.0.1 only,
# so with HOST the tools go through an ssh tunnel (scripts/via-tunnel.sh).
HOST ?=

# No shared ssh connection: ControlPersist hangs behind the SSM ProxyCommand
# (ssm-ssh) that er-* hosts use. Instead, goals that ssh to an er-* host re-run
# under withaws (below), so ssm-ssh finds the AWS key in the environment and the
# whole command costs one YubiKey PIN + touch. SSH_MUX=... still adds options
# for other hosts. `make ssh-close` closes a shared connection if one was set up.
SSH_MUX ?=
export SSH_MUX
SSH := ssh $(SSH_MUX)
SCP := scp $(SSH_MUX)

TUNNEL_NATS_PORT ?= 14222
TUNNEL_VM_PORT   ?= 18428
comma := ,
TOOL_NATS = $(if $(HOST),nats://127.0.0.1:$(TUNNEL_NATS_PORT),nats://localhost:$(or $(call envrc,NATS_PORT),4222))
TOOL_VM   = $(if $(HOST),http://127.0.0.1:$(TUNNEL_VM_PORT),http://localhost:$(or $(call envrc,VM_PORT),8428))
VIA       = TUNNEL_NATS_PORT=$(TUNNEL_NATS_PORT) TUNNEL_VM_PORT=$(TUNNEL_VM_PORT) scripts/via-tunnel.sh "$(HOST)"

# Docker is for local testing only; the pool host runs systemd services
# (install-services, deploy). .envrc (direnv style, `export KEY=value`) feeds both
# the robot's environment (env_file in compose.yaml) and compose's ${...}.
COMPOSE := docker compose --env-file .envrc

.DEFAULT_GOAL := help

.PHONY: help build build-cross build-arm64 run test test-race check stack-up stack-down stack-logs stack-status sample-now swim-today watch nats-up nats-down vm-up vm-down vm-logs deploy install-services host-status host-logs ssh-close uninstall-services alerts-check aws-env aws-publish aws-install aws-start aws-stop aws-status aws-alerts aws-test-alert aws-web-cognito aws-ports web-test web-run tunnel release _withaws clean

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

# vmalert's own parser (Docker, local testing only): the same check the installer runs.
alerts-check: ## Validate alerts.yml with vmalert -dryRun
	docker run --rm -v $(CURDIR)/alerts.yml:/alerts.yml:ro victoriametrics/vmalert:v1.110.0 -dryRun -rule=/alerts.yml

check: web-test
check: ## gofmt check, go vet, tests with -race (robot and web site)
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

tunnel: ## Bring a pool host's NATS (localhost:14222) and vmui (http://localhost:18428/vmui) here until Ctrl-C: make tunnel HOST=<pool-host>
	@test -n "$(HOST)" || { echo "make tunnel HOST=<pool host>"; exit 1; }
	@echo "NATS: $(TOOL_NATS)   vmui: $(TOOL_VM)/vmui   (Ctrl-C to close)"
	@$(VIA) sleep infinity

watch: ## Live view of the bus (pump, heat pump, samples, problems); HOST=nano1 for the deploy host
	@TZ=$$(sed -nE 's/.*"timezone": *"([^"]+)".*/\1/p' $(ROBOT_CONFIG) | head -1) GOWORK=off $(VIA) go run ./cmd/pool-watch -nats $(TOOL_NATS)

sample-now: ## Run a pool sample now and watch it; HOST=nano1 for the deploy host
	@GOWORK=off $(VIA) go run ./cmd/sample-now -nats $(TOOL_NATS)

swim-today: ## Swim window for today only: make swim-today HOST=nano1 W=12:00-14:00 (W=none, W=clear; no W shows it)
	@GOWORK=off $(VIA) go run ./cmd/swim-today -nats $(TOOL_NATS) $(W)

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

ifneq ($(and $(WITHAWS),$(WRAP_GOALS)),)
# Outer make: hand the aws-* goals (and ssh goals for an er-* host) to one make
# under withaws: one PIN + touch for all of them.
$(WRAP_GOALS): _withaws ; @:
_withaws:
	@_WITHAWS=1 $(WITHAWS) $(MAKE) --no-print-directory $(WRAP_GOALS)
else
deploy: build-cross ## Update the robot on GORAI_POOL_HOST (binary + robot.json, merged with the web site's settings; validated, then restarted)
	$(REQUIRE_HOST)
	@$(SSH) $(GORAI_POOL_HOST) 'test -w $(ROBOT_DIR) && systemctl cat gorai-pool.service >/dev/null 2>&1' || { echo "gorai-pool is not installed on $(GORAI_POOL_HOST): make install-services first"; exit 1; }
	$(SCP) -q $(CROSS_BINARY) $(GORAI_POOL_HOST):$(ROBOT_DIR)/gorai-pool.new
	$(SCP) -q $(ROBOT_CONFIG) $(GORAI_POOL_HOST):$(ROBOT_DIR)/robot.new.json
	$(SSH) $(GORAI_POOL_HOST) 'set -e; cd $(ROBOT_DIR); chmod 0755 gorai-pool.new; \
		fail() { rm -f gorai-pool.new robot.new.json; exit 1; }; \
		./gorai-pool.new validate robot.new.json >/dev/null || { ./gorai-pool.new validate robot.new.json; fail; }; \
		./gorai-pool.new check-config robot.new.json >/dev/null || { ./gorai-pool.new check-config robot.new.json; fail; }; \
		if [ -d conf ] && command -v pool-web >/dev/null; then \
			POOL_WEB_ROBOT_DIR=$(ROBOT_DIR)/conf POOL_WEB_ROBOT_BIN=$(ROBOT_DIR)/gorai-pool.new \
				pool-web render robot.new.json "make deploy $(shell git describe --always --dirty)" || fail; \
			rm -f robot.new.json; \
		else mv -f robot.new.json robot.json; fi; \
		mv -f gorai-pool.new gorai-pool; \
		echo "restarting gorai-pool (a running sample gets up to 3m to finish)"; \
		sudo -n systemctl restart gorai-pool.service; sleep 5; \
		systemctl is-active --quiet gorai-pool.service || { journalctl -u gorai-pool -n 30 --no-pager; exit 1; }; \
		echo "gorai-pool running on $$(hostname)"'

install-services: build-cross ## Install NATS + VictoriaMetrics + robot as systemd services on GORAI_POOL_HOST (sudo there)
	$(REQUIRE_HOST)
	@test -f .envrc || { echo "no .envrc: cp .envrc.example .envrc and fill in the logins"; exit 1; }
	@stage=$$($(SSH) $(GORAI_POOL_HOST) 'umask 077; mktemp -d /tmp/gorai-pool-install.XXXXXX') && \
	trap "$(SSH) $(GORAI_POOL_HOST) 'rm -rf $$stage'" EXIT && \
	$(SCP) -q scripts/install-services.sh $(CROSS_BINARY) $(ROBOT_CONFIG) alerts.yml .envrc $(GORAI_POOL_HOST):$$stage/ && \
	$(SSH) -t $(GORAI_POOL_HOST) "sudo env DATA_DIR=$(GORAI_POOL_DATA_DIR) $(INSTALL_ENV) \
		ROBOT_BIN=$$stage/$(notdir $(CROSS_BINARY)) ROBOT_CONFIG=$$stage/$(notdir $(ROBOT_CONFIG)) ROBOT_ENV=$$stage/.envrc \
		bash $$stage/install-services.sh"

host-status: ## Show the systemd stack on GORAI_POOL_HOST
	$(REQUIRE_HOST)
	@$(SSH) $(GORAI_POOL_HOST) 'for u in gorai-pool nats-server victoriametrics node_exporter vmalert alertmanager; do printf "%-16s %s, %s\n" $$u "$$(systemctl is-enabled $$u 2>/dev/null)" "$$(systemctl is-active $$u)"; done'

ssh-close: ## Close the shared ssh connection to HOST (or GORAI_POOL_HOST)
	-$(SSH) -O exit $(or $(HOST),$(GORAI_POOL_HOST))

host-logs: ## Follow the robot's journal on GORAI_POOL_HOST
	$(REQUIRE_HOST)
	$(SSH) -t $(GORAI_POOL_HOST) 'journalctl -u gorai-pool -f -n 100'

# Never defaults to GORAI_POOL_HOST (the live robot): name the host explicitly.
# The data archive is copied to ~ here and also left in ~ on that host.
UNINSTALL_HOST     ?=
UNINSTALL_DATA_DIR ?= $(GORAI_POOL_DATA_DIR)
uninstall-services: ## Remove the whole stack + data from UNINSTALL_HOST=<host> (sudo there; data archived to ~ first)
	@test -n "$(UNINSTALL_HOST)" || { echo "name the host: make uninstall-services UNINSTALL_HOST=nano1"; exit 1; }
	@a=gorai-pool-data-$(UNINSTALL_HOST)-$$(date +%Y%m%d-%H%M).tar.gz; \
	$(SCP) -q scripts/uninstall-services.sh $(UNINSTALL_HOST):/tmp/gorai-pool-uninstall.sh && \
	$(SSH) -t $(UNINSTALL_HOST) "sudo env DATA_DIR=$(UNINSTALL_DATA_DIR) ARCHIVE=\$$HOME/$$a bash /tmp/gorai-pool-uninstall.sh" && \
	if $(SSH) $(UNINSTALL_HOST) "test -f $$a"; then \
		$(SCP) -q $(UNINSTALL_HOST):$$a "$$HOME/$$a" && echo "data archive: $$HOME/$$a (also ~/$$a on $(UNINSTALL_HOST))"; \
	fi

aws-env: ## AWS: store the PENTAIR_*/AQUATEMP_* logins and ALERT_* delivery settings from .envrc in SSM (POOL_ENV_PARAMETER; keeps the web site's POOL_WEB_* lines)
	@test -f .envrc || { echo "no .envrc: cp .envrc.example .envrc and fill in the logins"; exit 1; }
	@f=$$(mktemp); trap 'rm -f "$$f"' EXIT; chmod 600 "$$f"; \
	sed -nE 's/^[[:space:]]*(export[[:space:]]+)?((PENTAIR|AQUATEMP|ALERT|POOL_WEB)_[A-Z0-9_]+=.*)$$/\2/p' .envrc | \
		grep -vE '^(PENTAIR_TOKEN_FILE|POOL_WEB_HOST|POOL_WEB_USERS)=' > "$$f"; \
	cur=$$($(AWS_POOL) ssm get-parameter --name $(POOL_ENV_PARAMETER) --with-decryption \
		--query Parameter.Value --output text 2>/dev/null || true); \
	printf '%s\n' "$$cur" | grep '^POOL_WEB_' | while IFS= read -r line; do \
		grep -q "^$${line%%=*}=" "$$f" || printf '%s\n' "$$line" >> "$$f"; \
	done; \
	grep -q '^PENTAIR_USERNAME=.' "$$f" && grep -q '^AQUATEMP_USERNAME=.' "$$f" || { echo ".envrc needs PENTAIR_USERNAME and AQUATEMP_USERNAME"; exit 1; }; \
	$(AWS_POOL) ssm put-parameter --name $(POOL_ENV_PARAMETER) --type SecureString --overwrite \
		--value "file://$$f" --query Version --output text >/dev/null && \
	echo "stored in SSM $(POOL_ENV_PARAMETER): $$(cut -d= -f1 "$$f" | tr '\n' ' ')(make aws-install applies them)"

# Releases are built from the committed HEAD only: a clean export per commit in
# bin/aws-release/<sha>/ (GOWORK=off: tagged dependencies, never the workspace's
# local checkouts), so uncommitted work in this checkout is never published.
aws-publish: ## AWS: build the committed HEAD and copy it (robot, web site, robot.json, alerts.yml, installer, VERSION) to S3; installs nothing
	@sha=$$(git rev-parse HEAD); v=$$(git describe --always); d=bin/aws-release/$$sha; \
	if [ ! -f "$$d/gorai-pool" ]; then \
		mkdir -p "$$d" && git archive "$$sha" | tar -x -C "$$d" && \
		(cd "$$d" && GOWORK=off CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o gorai-pool .) || exit 1; \
	fi; \
	if [ -d "$$d/web" ] && [ ! -f "$$d/pool-web" ]; then \
		(cd "$$d/web" && GOWORK=off CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o ../pool-web .) || exit 1; \
	fi; \
	echo "$$v" > "$$d/VERSION"; \
	b=$(POOL_BUCKET); \
	for f in gorai-pool pool-web robot.json alerts.yml scripts/install-services.sh VERSION; do \
		[ -f "$$d/$$f" ] || continue; \
		$(AWS_POOL) s3 cp --quiet "$$d/$$f" "s3://$$b/release/$$(basename $$f)" || exit 1; \
	done; \
	echo "published $$v (committed HEAD) to s3://$$b/release/ (make aws-install to install it)"; \
	[ -z "$$(git status --porcelain)" ] || echo "note: uncommitted changes in this checkout are NOT in the release"

aws-install: ## AWS: er-pool installs the release from S3 + logins from SSM (never starts/stops the robot)
	@$(AWS_SSM) /opt/bootstrap/install-gorai-pool.sh

aws-start: ## AWS: enable and start the robot on er-pool (it will drive the pump; nothing else may)
	@echo "starting gorai-pool on $(POOL_INSTANCE_NAME): make sure no other robot (nano1) runs against the pump"
	@$(AWS_SSM) 'test -x /opt/gorai-pool/gorai-pool || { echo "robot not installed: make aws-publish aws-install"; exit 1; }' \
		'systemctl enable --now gorai-pool' 'sleep 5' 'systemctl is-active gorai-pool'

aws-stop: ## AWS: stop and disable the robot on er-pool (stays off across reboots and installs)
	@SSM_TIMEOUT=300 $(AWS_SSM) 'systemctl disable --now gorai-pool' 'echo "gorai-pool: $$(systemctl is-enabled gorai-pool), $$(systemctl is-active gorai-pool)"'

aws-status: ## AWS: robot, web site, NATS, VictoriaMetrics, monitoring and the dev bootstrap on er-pool (via SSM)
	@$(AWS_SSM) 'for u in gorai-pool gorai-pool-web caddy nats-server victoriametrics node_exporter vmalert alertmanager er-dev-bootstrap; do printf "%-17s %s, %s\n" $$u "$$(systemctl is-enabled $$u 2>/dev/null)" "$$(systemctl is-active $$u)"; done'
	@b=$(POOL_BUCKET); echo "published release: $$($(AWS_POOL) s3 cp --quiet s3://$$b/release/VERSION - 2>/dev/null || echo none)"; \
	$(AWS_POOL) s3 ls s3://$$b/release/ | sed 's/^/  /'

# The web site's login: Cognito group + app client, and the site's settings
# (POOL_WEB_*) into the robot's SSM parameter. Then make aws-install.
COGNITO_PROFILE ?= $(or $(call envrc,COGNITO_PROFILE),$(POOL_AWS_PROFILE))
COGNITO_POOL_ID ?= $(or $(call envrc,COGNITO_POOL_ID),us-east-1_lgo6BIh5I)
POOL_WEB_HOST   ?= $(or $(call envrc,POOL_WEB_HOST),pool.emergingrobotics.ai)
POOL_WEB_USERS  ?= $(call envrc,POOL_WEB_USERS)
aws-web-cognito: ## AWS: Cognito group + app client for the web site; its settings into SSM (POOL_WEB_USERS="a@b c@d" joins them to the group)
	@COGNITO_PROFILE=$(COGNITO_PROFILE) COGNITO_POOL_ID=$(COGNITO_POOL_ID) POOL_WEB_HOST=$(POOL_WEB_HOST) \
		POOL_WEB_USERS="$(POOL_WEB_USERS)" POOL_AWS_PROFILE=$(POOL_AWS_PROFILE) POOL_AWS_REGION=$(POOL_AWS_REGION) \
		POOL_ENV_PARAMETER=$(POOL_ENV_PARAMETER) scripts/aws-web-cognito.sh

# Every listening socket on er-pool: only Caddy (80/443) may face the network;
# sshd is on 127.0.0.1 (reached over SSM). The security group admits only 80, 443.
aws-ports: ## AWS: listening sockets on er-pool (only 80/443 Caddy should face out; sshd on 127.0.0.1), and what the security group lets in
	@$(AWS_SSM) "ss -Hltnu | awk '{print \$$1, \$$5}' | sort -u"
	@$(AWS_POOL) ec2 describe-security-groups --filters Name=group-name,Values=er-pool-sg \
		--query 'SecurityGroups[].IpPermissions[].[IpProtocol,FromPort,ToPort]' --output text | sed 's/^/  sg allows: /'

# Alertmanager's view on er-pool: what is firing now (Watchdog always is) and any silences.
aws-alerts: ## AWS: list firing alerts and silences on er-pool (via SSM)
	@$(AWS_SSM) 'amtool --alertmanager.url=http://127.0.0.1:9093 alert query --active' \
		'echo; echo silences:; amtool --alertmanager.url=http://127.0.0.1:9093 silence query'

# A fake warning that resolves after 5 minutes: proves Pushover / ntfy delivery.
aws-test-alert: ## AWS: send a test alert through er-pool's Alertmanager (resolves in 5m)
	@$(AWS_SSM) 'amtool --alertmanager.url=http://127.0.0.1:9093 alert add TestAlert severity=warning host=$$(hostname) --annotation=summary="test alert from make aws-test-alert: delivery works" --end=$$(date -u -d +5min +%Y-%m-%dT%H:%M:%SZ)' \
		'echo "sent; check your phone"'
endif

# Tags the committed HEAD of main and pushes branch + tag in one atomic push;
# .github/workflows/release.yml then builds the .debs and the GitHub release.
RELEASE_RE := ^v[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z.-]+)?$$
release: ## GitHub: tag HEAD of main as V=vX.Y.Z, push branch + tag, watch the release build (one YubiKey PIN + touch)
ifneq ($(WITHGH),)
	@$(WITHGH) $(MAKE) --no-print-directory release
else
	@echo "$(V)" | grep -qE '$(RELEASE_RE)' || { echo "make release V=vX.Y.Z"; exit 1; }
	@test "$$(git branch --show-current)" = main || { echo "release from main"; exit 1; }
	@test -z "$$(git status --porcelain)" || { echo "uncommitted changes: commit first"; exit 1; }
	@! git rev-parse -q --verify "refs/tags/$(V)" >/dev/null || { echo "tag $(V) already exists"; exit 1; }
	git fetch -q origin main
	@git merge-base --is-ancestor origin/main HEAD || { echo "HEAD is behind origin/main: pull first"; exit 1; }
	git tag -a $(V) -m "gorai-pool $(V)"
	git push --atomic origin HEAD:main $(V)
	@command -v gh >/dev/null || { echo "pushed $(V); no gh here to watch the release build"; exit 0; }; \
	sha=$$(git rev-parse HEAD); id=; \
	for _ in $$(seq 30); do \
		id=$$(gh run list --workflow release.yml --commit $$sha --limit 1 --json databaseId -q '.[0].databaseId'); \
		[ -n "$$id" ] && break; sleep 2; \
	done; \
	[ -n "$$id" ] || { echo "pushed $(V); the release run has not appeared yet (gh run list --workflow release.yml)"; exit 0; }; \
	gh run watch --exit-status "$$id"
endif

web-test: ## Web site: gofmt, vet and tests (its own module, ./web)
	@test -z "$$(gofmt -l web)" || { gofmt -l web; echo "gofmt needed"; exit 1; }
	cd web && GOWORK=off go vet ./... && GOWORK=off go test -race ./...

# Local preview without Cognito, against a robot's bus (HOST=er-pool for
# er-pool, read-only by default: changes are not sent unless WEB_LIVE=1).
web-run: ## Web site: run it locally on http://localhost:8099 as a dev user (HOST=<robot host>)
	@d=$$(mktemp -d); cp $(ROBOT_CONFIG) "$$d/robot.json"; echo "robot.json copy in $$d"; \
	$(VIA) env -C web GOWORK=off POOL_WEB_BASE_URL=http://localhost:8099 POOL_WEB_LISTEN=127.0.0.1:8099 POOL_WEB_DEV_USER=dev@localhost \
		NATS_URL=$(TOOL_NATS) VM_URL=$(TOOL_VM) VMALERT_URL=none \
		POOL_WEB_READONLY=$(if $(WEB_LIVE),,1) POOL_WEB_ROBOT_DIR="$$d" POOL_WEB_ROBOT_BIN=none POOL_WEB_RESTART_CMD=true \
		POOL_WEB_LOG_CMD="$(if $(HOST),$(SSH) $(HOST) journalctl -u gorai-pool.service -o json --no-pager,none)" \
		POOL_WEB_SERVICE_CMD="$(if $(HOST),$(SSH) $(HOST) systemctl show gorai-pool.service --timestamp=unix -p ActiveState$(comma)SubState$(comma)NRestarts$(comma)MainPID$(comma)ActiveEnterTimestamp,none)" go run .

clean: ## Remove build output
	rm -rf bin/
