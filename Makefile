# Switchboard development commands (local mode). `make help` lists them.

STATE   := $(or $(XDG_STATE_HOME),$(HOME)/.local/state)/switchboard
PIDFILE := $(STATE)/switchboardd.pid
LOGFILE := $(STATE)/switchboardd.log
ADDR    := 127.0.0.1:7777
# The address other devices use (tailscale serve in front, or a mesh listener: see the
# docs, Networks), e.g.
#   make start PUBLIC_URL=https://box.your-tailnet.ts.net
PUBLIC_URL ?=

# Every binary carries this build's version (scripts/version.sh): machines and the app compare it.
# It is worked out in the recipe, not with $(shell), so a checkout without git history stops the
# build with the script's hint instead of stamping an empty version (SB_VERSION=... overrides).
STAMP   = v="$$(scripts/version.sh)" &&
GOBUILD = go build -ldflags "-X switchboard/internal/core.Build=$$v"

.DEFAULT_GOAL := help
.PHONY: help build start stop restart status logs app install test smoke server-bundle version

help: ## List commands
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  make %-12s %s\n", $$1, $$2}'

build: ## Build the daemon, swbctl and the desktop app
	$(STAMP) $(GOBUILD) -o bin/ ./cmd/...
	clients/desktop/bin/build

start: ## Start the daemon in the background (builds it first)
	@$(STAMP) $(GOBUILD) -o bin/ ./cmd/...
	@mkdir -p $(STATE)
	@if [ -f $(PIDFILE) ] && kill -0 $$(cat $(PIDFILE)) 2>/dev/null; then \
		echo "switchboardd is already running (pid $$(cat $(PIDFILE)))"; exit 0; fi; \
	nohup ./bin/switchboardd -addr $(ADDR) $(if $(PUBLIC_URL),-public-url $(PUBLIC_URL)) >>$(LOGFILE) 2>&1 & echo $$! >$(PIDFILE); \
	for i in $$(seq 50); do \
		curl -s -o /dev/null http://$(ADDR)/api/v1/health && break; sleep 0.1; \
		kill -0 $$(cat $(PIDFILE)) 2>/dev/null || { echo "switchboardd failed to start; see $(LOGFILE)"; tail -5 $(LOGFILE); exit 1; }; \
	done; \
	echo "switchboardd running on http://$(ADDR) (pid $$(cat $(PIDFILE)), log $(LOGFILE))"

stop: ## Stop the daemon (chat containers keep running and reconnect on next start)
	@if [ -f $(PIDFILE) ] && kill -0 $$(cat $(PIDFILE)) 2>/dev/null; then \
		kill $$(cat $(PIDFILE)); \
		for i in $$(seq 50); do kill -0 $$(cat $(PIDFILE)) 2>/dev/null || break; sleep 0.1; done; \
		rm -f $(PIDFILE); echo "switchboardd stopped"; \
	else rm -f $(PIDFILE); echo "switchboardd is not running"; fi

restart: stop start ## Stop, rebuild and start the daemon

status: ## Show whether the daemon runs, and its chat containers
	@if [ -f $(PIDFILE) ] && kill -0 $$(cat $(PIDFILE)) 2>/dev/null; then \
		echo "switchboardd running (pid $$(cat $(PIDFILE))) on http://$(ADDR)"; \
	else echo "switchboardd is not running"; fi
	@docker ps --filter label=switchboard.thread --format '  chat {{.Label "switchboard.thread"}}  {{.Status}}' 2>/dev/null || true

logs: ## Follow the daemon log
	@tail -f $(LOGFILE)

app: ## Run the desktop app (builds it first)
	@clients/desktop/bin/build >/dev/null
	@clients/desktop/build/switchboard

install: ## Install the desktop app (and the server it carries) as a package
	clients/desktop/bin/install

version: ## Print this build's version
	@scripts/version.sh

test: ## Unit tests (Go and desktop)
	go vet ./...
	go test ./...
	clients/desktop/bin/test

smoke: ## End-to-end checks against a real model (ENDPOINT=http://localhost:8000/v1)
	scripts/smoke.sh $(ENDPOINT)

ARCH ?= amd64
server-bundle: ## Build the control plane for a server: make server-bundle ARCH=amd64|arm64
	@rm -rf dist/server/linux-$(ARCH)
	$(STAMP) CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) $(GOBUILD) -trimpath -o dist/server/linux-$(ARCH)/ ./cmd/...
	@cp scripts/setup-host.sh dist/server/linux-$(ARCH)/
	@tar -C dist/server -czf dist/switchboard-server-linux-$(ARCH).tar.gz linux-$(ARCH)
	@echo "dist/switchboard-server-linux-$(ARCH).tar.gz (the app sets servers up with it over SSH; by hand: unpack, ./setup-host.sh server)"
