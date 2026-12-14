SHELL := /bin/bash

VERSION ?= dev
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_DATE ?= unknown
LDFLAGS := -X github.com/OrlojHQ/meridian/internal/buildinfo.Version=$(VERSION) \
	-X github.com/OrlojHQ/meridian/internal/buildinfo.Commit=$(COMMIT) \
	-X github.com/OrlojHQ/meridian/internal/buildinfo.Date=$(BUILD_DATE)
GO_FILES := $(shell git ls-files --cached --others --exclude-standard '*.go')

COMPOSE := docker compose -f deploy/docker/compose.yaml
MERIDIAN_DATA ?= $(CURDIR)/.local/meridian-data
MERIDIAN_TOKEN_FILE ?= $(MERIDIAN_DATA)/api-auth/installation.token
CAPSULE_IMAGE ?= meridian-capsule-integration:dev
# Official harness packs: each images/capsule-<pack>/pack.env builds with the
# shared images/harness-pack/Dockerfile.
PACKS := $(sort $(patsubst images/capsule-%/pack.env,%,$(wildcard images/capsule-*/pack.env)))
PACK_IMAGES := $(PACKS:%=capsule-%-image)

.PHONY: bootstrap build test tui-test ui-test lint ui-build generate check-generated api-lint \
	desktop-sidecar desktop-test desktop-build desktop-dev \
	format-check vet vulncheck frontend-typecheck capsule-image screen-image $(PACK_IMAGES) \
	capsule-integration-image docker-integration helm-tool helm-test \
	agentsandbox-integration agentsandbox-kata-validation clean release-check release-snapshot release-smoke \
	meridiand-image release-docker-validate meridiand-up meridiand-down \
	meridiand-ready tui try list-packs opencode-binary $(PACKS:%=try-%)

bootstrap:
	go mod download
	cd frontend && bun install --frozen-lockfile

build:
	mkdir -p bin
	go build -ldflags "$(LDFLAGS)" -o bin/meridian ./cmd/meridian
	go build -ldflags "$(LDFLAGS)" -o bin/meridiand ./cmd/meridiand
	go build -ldflags "$(LDFLAGS)" -o bin/capsuled ./cmd/capsuled
	go build -ldflags "$(LDFLAGS)" -o bin/meridian-harness-adapter ./cmd/meridian-harness-adapter
	go build -ldflags "$(LDFLAGS)" -o bin/meridian-coord ./cmd/meridian-coord
	go build -ldflags "$(LDFLAGS)" -o bin/meridian-mcp ./cmd/meridian-mcp
	go build -ldflags "$(LDFLAGS)" -o bin/meridian-screend ./cmd/meridian-screend

test:
	bash scripts/check-generated-test.sh
	go test ./... -count=1

# The OpenCode binary pinned by images/capsule-opencode/pack.env. CI caches
# the result and points MERIDIAN_OPENCODE_BINARY at it for the schema test.
opencode-binary:
	sh scripts/fetch-opencode.sh .cache/opencode

tui-test:
	go test ./internal/tui ./internal/ptyattach ./cmd/meridian -count=1

ui-test:
	cd frontend && bun run test

lint: format-check vet frontend-typecheck api-lint check-generated

format-check:
	@unformatted="$$(gofmt -l $(GO_FILES))"; \
	if [[ -n "$$unformatted" ]]; then \
		echo "Go files need gofmt:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

vet:
	go vet ./...

# Fails on known vulnerabilities in code paths Meridian reaches, including the
# Go standard library, so a new Go security release can fail CI on its own.
vulncheck:
	go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...

frontend-typecheck:
	cd frontend && bun run typecheck

ui-build:
	cd frontend && bun run build
	rm -rf internal/webui/dist
	cp -R frontend/dist internal/webui/dist

api-lint:
	cd frontend && bun run redocly --config ../redocly.yaml lint ../api/openapi.yaml

generate:
	go tool ogen --clean --config api/ogen.yaml --target pkg/client --package client api/openapi.yaml
	cd frontend && bun run generate:api

check-generated:
	@set -euo pipefail; \
	tmp="$$(mktemp -d)"; \
	trap 'rm -rf "$$tmp"' EXIT; \
	go tool ogen --clean --config api/ogen.yaml --target "$$tmp/go" --package client api/openapi.yaml; \
	(cd frontend && bun run openapi-ts -i ../api/openapi.yaml -o "$$tmp/ts"); \
	diff -ru pkg/client "$$tmp/go"; \
	diff -ru frontend/src/api/generated "$$tmp/ts"

capsule-image:
	docker build \
		--build-arg VERSION="$(VERSION)" \
		--build-arg COMMIT="$(COMMIT)" \
		--build-arg BUILD_DATE="$(BUILD_DATE)" \
		-t meridian-capsule:dev \
		-f images/capsule/Dockerfile .

screen-image:
	docker build \
		--build-arg VERSION="$(VERSION)" \
		--build-arg COMMIT="$(COMMIT)" \
		--build-arg BUILD_DATE="$(BUILD_DATE)" \
		-t meridian-screen:dev \
		-f images/screen/Dockerfile .

meridiand-image:
	docker build \
		--build-arg VERSION="$(VERSION)" \
		--build-arg COMMIT="$(COMMIT)" \
		--build-arg BUILD_DATE="$(BUILD_DATE)" \
		-t meridiand:dev \
		-f images/meridiand/Dockerfile .

$(PACK_IMAGES): capsule-%-image: capsule-image
	docker build -t meridian-capsule-$*:dev \
		--build-arg CAPSULE_BASE=meridian-capsule:dev \
		--build-arg PACK=$* \
		-f images/harness-pack/Dockerfile .

list-packs:
	@echo $(PACKS)

capsule-integration-image: capsule-image
	docker build -t meridian-capsule-integration:dev \
		-f internal/provider/docker/testdata/Dockerfile .

docker-integration: capsule-integration-image
	MERIDIAN_DOCKER_TEST=1 MERIDIAN_CAPSULE_IMAGE=meridian-capsule-integration:dev \
		go test ./internal/provider/docker -run Integration -count=1 -v

meridiand-up: capsule-integration-image meridiand-ready
	@echo "TUI: make tui"
	@echo "First OpenCode run: make try-opencode"
	@echo "CLI token: export MERIDIAN_TOKEN_FILE=$(MERIDIAN_TOKEN_FILE)"

meridiand-ready: build
	./bin/meridiand init-data-dir --path "$(MERIDIAN_DATA)"
	MERIDIAN_DATA_DIR="$(MERIDIAN_DATA)" \
	MERIDIAN_CAPSULE_IMAGE="$(CAPSULE_IMAGE)" \
		$(COMPOSE) up --build -d
	@ok=0; \
	for _ in $$(seq 1 60); do \
		if ./bin/meridiand healthcheck --address=http://127.0.0.1:8080 \
			&& [[ -f "$(MERIDIAN_TOKEN_FILE)" ]]; then \
			ok=1; \
			break; \
		fi; \
		sleep 1; \
	done; \
	if [[ "$$ok" -ne 1 ]]; then \
		echo "meridiand did not become ready" >&2; \
		$(COMPOSE) logs >&2; \
		exit 1; \
	fi
	@chown -R "$$(id -u):$$(id -g)" "$(MERIDIAN_DATA)/api-auth"
	@chmod 0700 "$(MERIDIAN_DATA)/api-auth"
	@chmod 0600 "$(MERIDIAN_TOKEN_FILE)"
	@echo "meridiand is ready at http://127.0.0.1:8080"

meridiand-down:
	$(COMPOSE) down

tui: build
	@if [[ ! -f "$(MERIDIAN_TOKEN_FILE)" ]]; then \
		echo "No installation token at $(MERIDIAN_TOKEN_FILE)." >&2; \
		echo "Start the daemon with: make try-opencode" >&2; \
		exit 1; \
	fi
	MERIDIAN_TOKEN_FILE="$(MERIDIAN_TOKEN_FILE)" ./bin/meridian tui \
		$(if $(HARNESS),--harness $(HARNESS),)

$(PACKS:%=try-%): try-%:
	$(MAKE) try HARNESS=$*

try: build
	@harness="$(or $(HARNESS),opencode)"; \
	tui_harness="$$harness"; \
	if [[ " $(PACKS) " == *" $$harness "* ]]; then \
		$(MAKE) capsule-$$harness-image; \
	elif [[ "$$harness" == mock ]]; then \
		$(MAKE) capsule-image; \
		tui_harness=""; \
		echo "mock is a test harness and is not in the installation catalog." >&2; \
		echo "Allowlist it on a Project with --harness-image=mock=meridian-capsule:dev" >&2; \
	else \
		echo "unknown HARNESS=$$harness; expected one of: $(PACKS) mock" >&2; exit 1; \
	fi; \
	if ./bin/meridiand healthcheck --address=http://127.0.0.1:8080 >/dev/null 2>&1 && \
		[[ -f "$(MERIDIAN_TOKEN_FILE)" ]]; then \
		echo "meridiand is already ready at http://127.0.0.1:8080"; \
	else \
		$(MAKE) meridiand-ready CAPSULE_IMAGE=meridian-capsule:dev; \
	fi; \
	$(MAKE) tui HARNESS="$$tui_harness"

.tools/helm:
	mkdir -p .tools
	GOBIN="$(CURDIR)/.tools" go install helm.sh/helm/v3/cmd/helm@v3.21.4

helm-tool: .tools/helm

helm-test: .tools/helm
	HELM="$(CURDIR)/.tools/helm" bash deploy/helm/meridian/tests/policy.sh

agentsandbox-integration: .tools/helm
	HELM="$(CURDIR)/.tools/helm" bash testing/agentsandbox-kind.sh

agentsandbox-kata-validation: .tools/helm
	HELM="$(CURDIR)/.tools/helm" bash testing/agentsandbox-kata.sh

release-check:
	go run github.com/goreleaser/goreleaser/v2@v2.17.0 check

release-snapshot:
	go run github.com/goreleaser/goreleaser/v2@v2.17.0 release \
		--snapshot --clean --skip=docker --skip=sbom

release-docker-validate:
	@set -e; tmp="$$(mktemp -d)"; trap 'rm -rf "$$tmp"' EXIT; \
	for arch in amd64 arm64; do \
		mkdir -p "$$tmp/meridiand-$$arch" "$$tmp/capsule-$$arch/images/capsule"; \
		cp images/capsule/install-gh "$$tmp/capsule-$$arch/images/capsule/install-gh"; \
		CGO_ENABLED=0 GOOS=linux GOARCH="$$arch" go build -trimpath \
			-ldflags "$(LDFLAGS)" -o "$$tmp/meridiand-$$arch/meridiand" ./cmd/meridiand; \
		CGO_ENABLED=0 GOOS=linux GOARCH="$$arch" go build -trimpath \
			-ldflags "$(LDFLAGS)" -o "$$tmp/capsule-$$arch/capsuled" ./cmd/capsuled; \
		CGO_ENABLED=0 GOOS=linux GOARCH="$$arch" go build -trimpath \
			-ldflags "$(LDFLAGS)" -o "$$tmp/capsule-$$arch/meridian-harness-adapter" \
			./cmd/meridian-harness-adapter; \
		CGO_ENABLED=0 GOOS=linux GOARCH="$$arch" go build -trimpath \
			-ldflags "$(LDFLAGS)" -o "$$tmp/capsule-$$arch/meridian-coord" \
			./cmd/meridian-coord; \
		CGO_ENABLED=0 GOOS=linux GOARCH="$$arch" go build -trimpath \
			-ldflags "$(LDFLAGS)" -o "$$tmp/capsule-$$arch/meridian-mcp" \
			./cmd/meridian-mcp; \
		docker buildx build --load --platform="linux/$$arch" \
			-t "meridiand:release-validation-$$arch" \
			--build-arg VERSION="$(VERSION)" --build-arg COMMIT="$(COMMIT)" \
			--build-arg BUILD_DATE="$(BUILD_DATE)" \
			-f images/meridiand/Dockerfile.release "$$tmp/meridiand-$$arch"; \
		docker buildx build --load --platform="linux/$$arch" \
			-t "meridian-capsule:release-validation-$$arch" \
			--build-arg VERSION="$(VERSION)" --build-arg COMMIT="$(COMMIT)" \
			--build-arg BUILD_DATE="$(BUILD_DATE)" \
			-f images/capsule/Dockerfile.release "$$tmp/capsule-$$arch"; \
	done; \
	grep -qF 'ARG CAPSULE_BASE=meridian-capsule:dev' images/harness-pack/Dockerfile; \
	grep -qF 'FROM $${CAPSULE_BASE}' images/harness-pack/Dockerfile; \
	for pack in $(PACKS); do \
		sh images/harness-pack/install --check "images/capsule-$$pack"; \
	done

release-smoke:
	go test ./internal/maintenance ./internal/store/sqlite ./internal/artifacts -count=1
	$(MAKE) docker-integration

clean:
	rm -rf bin dist frontend/dist .tools desktop/src-tauri/target desktop/node_modules

# Desktop shell. The window loads the UI meridiand serves; it does not bundle a
# second copy. v1 is macOS (app bundle) and Linux (deb). Windows is a later
# follow-up.
UNAME_S := $(shell uname -s)
ifeq ($(UNAME_S),Darwin)
DESKTOP_BUNDLES := app
else ifeq ($(UNAME_S),Linux)
DESKTOP_BUNDLES := deb
else
DESKTOP_BUNDLES :=
endif

desktop-sidecar:
	@command -v rustc >/dev/null || { echo "rustc is required" >&2; exit 1; }
	@test -x bin/meridiand || { echo "run make build first" >&2; exit 1; }
	@triple="$$(rustc -vV | awk '/^host:/{print $$2}')"; \
	mkdir -p desktop/src-tauri/binaries; \
	cp bin/meridiand "desktop/src-tauri/binaries/meridian-desktop-gateway-$$triple"; \
	chmod 0755 "desktop/src-tauri/binaries/meridian-desktop-gateway-$$triple"

desktop-test:
	$(MAKE) build
	$(MAKE) desktop-sidecar
	cd desktop/src-tauri && cargo test

desktop-build:
	@if [[ -z "$(DESKTOP_BUNDLES)" ]]; then \
		echo "Desktop bundles are defined for macOS and Linux." >&2; \
		exit 1; \
	fi
	cd frontend && bun install --frozen-lockfile
	$(MAKE) ui-build
	$(MAKE) build
	$(MAKE) desktop-sidecar
	cd desktop && bun install --frozen-lockfile
	cd desktop && bun run tauri -- build --bundles $(DESKTOP_BUNDLES)

desktop-dev:
	cd frontend && bun install --frozen-lockfile
	$(MAKE) ui-build
	$(MAKE) build
	$(MAKE) desktop-sidecar
	cd desktop && bun install --frozen-lockfile
	cd desktop && bun run tauri -- dev
