BINARY       := bin/gorai-pool
ROBOT_CONFIG ?= robot.json
GOOS         ?= $(shell go env GOOS)
GOARCH       ?= $(shell go env GOARCH)

VM_CONTAINER ?= gorai-pool-vm
VM_IMAGE     ?= victoriametrics/victoria-metrics:v1.110.0
VM_DATA      ?= $(CURDIR)/data/vm
VM_RETENTION ?= 2y

DEPLOY_HOST  ?=

.DEFAULT_GOAL := help

.PHONY: help build build-arm64 run test test-race check vm-up vm-down vm-logs deploy clean

help: ## Show this help
	@grep -E '^[a-zA-Z0-9_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-12s\033[0m %s\n", $$1, $$2}'

build: ## Build bin/gorai-pool for this host
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -o $(BINARY) .

build-arm64: ## Cross-compile for a Raspberry Pi / Orange Pi (linux/arm64)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o $(BINARY)-linux-arm64 .

run: build ## Run the robot with robot.json (needs PENTAIR_* / AQUATEMP_* env, and VictoriaMetrics)
	./$(BINARY) run $(ROBOT_CONFIG)

test: ## Run unit tests
	go test ./...

test-race: ## Run unit tests with the race detector
	go test -race ./...

check: ## gofmt check, go vet, tests with -race
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo "gofmt needed"; exit 1; }
	go vet ./...
	go test -race ./...

vm-up: ## Start VictoriaMetrics in Docker on :8428 (vmui at http://localhost:8428/vmui)
	mkdir -p $(VM_DATA)
	docker run -d --rm --name $(VM_CONTAINER) -p 8428:8428 -v $(VM_DATA):/storage \
		$(VM_IMAGE) -storageDataPath=/storage -retentionPeriod=$(VM_RETENTION)

vm-down: ## Stop the VictoriaMetrics container (data stays in data/vm)
	docker stop $(VM_CONTAINER)

vm-logs: ## Follow VictoriaMetrics logs
	docker logs -f $(VM_CONTAINER)

deploy: build-arm64 ## Copy the arm64 binary and robot.json to DEPLOY_HOST (user@host)
	@test -n "$(DEPLOY_HOST)" || { echo "set DEPLOY_HOST, e.g. make deploy DEPLOY_HOST=pi@poolpi"; exit 1; }
	ssh $(DEPLOY_HOST) 'mkdir -p ~/gorai-pool'
	scp $(BINARY)-linux-arm64 $(DEPLOY_HOST):~/gorai-pool/gorai-pool
	scp $(ROBOT_CONFIG) $(DEPLOY_HOST):~/gorai-pool/robot.json

clean: ## Remove build output
	rm -rf bin/
