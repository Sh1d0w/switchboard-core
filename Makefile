# switchboard-core development commands (local mode). `make help` lists them.

STATE   := $(or $(XDG_STATE_HOME),$(HOME)/.local/state)/switchboard
PIDFILE := $(STATE)/switchboard.pid
LOGFILE := $(STATE)/switchboard.log
ADDR    := 127.0.0.1:7777
# The address other devices use (tailscale serve in front, or a mesh listener: see the
# docs, Networks), e.g.
#   make start PUBLIC_URL=https://box.your-tailnet.ts.net
PUBLIC_URL ?=

# swbctl carries this build's version, SemVer from the tags (scripts/version.sh: 1.0.0 at a
# release tag, 1.0.1-dev.<n>+g<sha> after it): machines compare it by equality, setup-host.sh and
# `swbctl version --compare` order it. It is worked out in the recipe, not with $(shell), so a
# checkout without git history or a vX.Y.Z tag stops the build with the script's hint instead of
# stamping an empty version (SB_VERSION=<SemVer> overrides). The -X path comes from go.mod, so a
# module rename can't leave it stamping nothing (an unstamped "dev" build equals every build).
# A server's binary (dist, as release.yml builds it) leaves out the DWARF debug info (-w); never
# -s: the symbol table holds <module>/internal/core.Build.str, which the stamp checks (ci.yml,
# release.yml) and setup's stampOf (internal/setup/sig.go) read.
STAMP   = v="$$(scripts/version.sh)" && m="$$(go list -m)" &&
GOBUILD = go build -ldflags "$(LDFLAGS) -X $$m/internal/core.Build=$$v"

.DEFAULT_GOAL := help
.PHONY: help build start stop restart status logs test test-fast smoke dist version

help: ## List commands
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  make %-12s %s\n", $$1, $$2}'

build: ## Build bin/swbctl (the server, a pool machine and the CLI in one)
	$(STAMP) $(GOBUILD) -o bin/swbctl ./cmd/swbctl

start: ## Start the server (swbctl serve) in the background (builds it first)
	@$(STAMP) $(GOBUILD) -o bin/swbctl ./cmd/swbctl
	@mkdir -p $(STATE)
	@if [ -f $(PIDFILE) ] && kill -0 $$(cat $(PIDFILE)) 2>/dev/null; then \
		echo "the server is already running (pid $$(cat $(PIDFILE)))"; exit 0; fi; \
	nohup ./bin/swbctl serve -addr $(ADDR) -allow-unsigned-updates $(if $(PUBLIC_URL),-public-url $(PUBLIC_URL)) >>$(LOGFILE) 2>&1 & echo $$! >$(PIDFILE); \
	for i in $$(seq 50); do \
		curl -s -o /dev/null http://$(ADDR)/api/v1/health && break; sleep 0.1; \
		kill -0 $$(cat $(PIDFILE)) 2>/dev/null || { echo "the server failed to start; see $(LOGFILE)"; tail -5 $(LOGFILE); exit 1; }; \
	done; \
	echo "the server is running on http://$(ADDR) (pid $$(cat $(PIDFILE)), log $(LOGFILE))"

stop: ## Stop the server (chat containers keep running and reconnect on next start)
	@# (also one started before the single binary, whose pid file was switchboardd.pid;
	@# kept for the migration from pre-1.0 builds)
	@stopped=; for f in $(PIDFILE) $(STATE)/switchboardd.pid; do \
		if [ -f "$$f" ] && kill -0 "$$(cat "$$f")" 2>/dev/null; then \
			kill "$$(cat "$$f")"; \
			for i in $$(seq 50); do kill -0 "$$(cat "$$f")" 2>/dev/null || break; sleep 0.1; done; \
			stopped=1; \
		fi; rm -f -- "$$f"; \
	done; \
	if [ -n "$$stopped" ]; then echo "the server stopped"; else echo "the server is not running"; fi

restart: stop start ## Stop, rebuild and start the server

status: ## Show whether the server runs, and its chat containers
	@if [ -f $(PIDFILE) ] && kill -0 $$(cat $(PIDFILE)) 2>/dev/null; then \
		echo "the server is running (pid $$(cat $(PIDFILE))) on http://$(ADDR)"; \
	else echo "the server is not running"; fi
	@docker ps --filter label=switchboard.thread --format '  chat {{.Label "switchboard.thread"}}  {{.Status}}' 2>/dev/null || true

logs: ## Follow the server log
	@tail -f $(LOGFILE)

version: ## Print this build's version
	@scripts/version.sh

test-fast: ## The Go tests under a second, without Docker (before a push to a draft)
	go run ./scripts/shardtest -fast

test: ## go vet (also -tags notui), every Go test, and the scripts' tests
	go vet ./...
	go vet -tags notui ./...
	go run ./scripts/shardtest
	for t in scripts/*_test.sh; do sh "$$t" || exit 1; done

smoke: ## End-to-end checks against a real model (ENDPOINT=http://localhost:8000/v1)
	scripts/smoke.sh $(ENDPOINT)

ARCH ?= amd64
OS ?= linux
dist: LDFLAGS = -w
dist: ## Build a static swbctl, as a release does: make dist ARCH=amd64|arm64 [OS=linux|darwin]
	@mkdir -p dist
	$(STAMP) CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH) $(GOBUILD) -trimpath -o dist/swbctl-$(OS)-$(ARCH) ./cmd/swbctl
	@echo "dist/swbctl-$(OS)-$(ARCH) (for another CPU: swbctl setup server <ssh-target> --binary dist/swbctl-linux-$(ARCH))"
