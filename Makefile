# Single entry point. Pinned versions live in deploy/versions.env.
include deploy/versions.env

SHELL := /usr/bin/env bash
OS := $(shell uname -s | tr A-Z a-z)
ARCH := $(shell uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
BIN := $(CURDIR)/bin
export PATH := $(BIN):$(PATH)
export CELL_NAME ?= cell
export KUBECONFIG := $(CURDIR)/.cell/kubeconfig

K3D := $(BIN)/k3d-$(K3D_VERSION)
KUBECTL := $(BIN)/kubectl-$(KUBECTL_VERSION)
FLUX := $(BIN)/flux-$(FLUX_VERSION)

.PHONY: help tools cell-up cell-down status lint check test test-pkg e2e demo lima vm-test generate model-prices dr-test db-test console console-mock console-browser release mail-image platform-image

help:
	@grep -hE '^[a-z0-9-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-12s %s\n", $$1, $$2}'

$(K3D):
	@mkdir -p $(BIN)
	curl -fsSL -o $@ https://github.com/k3d-io/k3d/releases/download/$(K3D_VERSION)/k3d-$(OS)-$(ARCH)
	chmod +x $@

$(KUBECTL):
	@mkdir -p $(BIN)
	curl -fsSL -o $@ https://dl.k8s.io/release/$(KUBECTL_VERSION)/bin/$(OS)/$(ARCH)/kubectl
	chmod +x $@

$(FLUX):
	@mkdir -p $(BIN)
	curl -fsSL https://github.com/fluxcd/flux2/releases/download/v$(FLUX_VERSION)/flux_$(FLUX_VERSION)_$(OS)_$(ARCH).tar.gz | tar xz -C $(BIN) flux
	mv $(BIN)/flux $@

tools: $(K3D) $(KUBECTL) $(FLUX) ## Download pinned CLI tools into bin/
	@ln -sf $(notdir $(K3D)) $(BIN)/k3d
	@ln -sf $(notdir $(KUBECTL)) $(BIN)/kubectl
	@ln -sf $(notdir $(FLUX)) $(BIN)/flux

cell-up: tools ## Start the local cell (k3d) with all base services
	deploy/local-up.sh

cell-down: tools ## Delete the local cell (the backup S3 next to it stays)
	@if docker inspect -f '{{json .NetworkSettings.Networks}}' cell-backup-s3 2>/dev/null | grep -q '"k3d-$(CELL_NAME)"'; then \
		docker network disconnect k3d-$(CELL_NAME) cell-backup-s3; fi
	k3d cluster delete $(CELL_NAME)
	rm -f $(KUBECONFIG)

status: ## Show the state of the cell base services
	go run ./cmd/cellctl status

console: ## Install the console's pinned packages and type-check it
	cd console && npm ci --no-audit --no-fund && npm run check

console-mock: ## Show the console without a cell, on made-up data (http://localhost:5210)
	cd console && npm ci --no-audit --no-fund && npm run mock

console-browser: console
	cd console && npx playwright install chromium

lint: ## Static analysis (golangci-lint, default linters)
	golangci-lint run ./...

ENVTEST_ASSETS = KUBEBUILDER_ASSETS="$$(go tool setup-envtest use $(ENVTEST_K8S_VERSION) --bin-dir $(BIN)/envtest -p path)"

check: ## Fast check of what changed: format, vet, lint, unit tests, build (seconds, no cell)
	test/check.sh

test: console lint ## Full suite for a finished feature: lint, unit and envtest suites, console check (10-20 min)
	deploy/lib_test.sh
	go vet ./...
# ponytail: the envtest suite runs about 10m serially; run tests in parallel if it grows
	$(ENVTEST_ASSETS) go test -timeout 20m ./...

test-pkg: ## One package with envtest: make test-pkg PKG=./internal/controller [RUN=TestName]
	@[ -n "$(PKG)" ] || { echo "usage: make test-pkg PKG=./internal/controller [RUN=TestName]" >&2; exit 1; }
	$(ENVTEST_ASSETS) go test -count=1 -timeout 20m -run '$(RUN)' $(PKG)

e2e: console-browser ## End-to-end tests against the local cell; RUN=TestName runs one
	go test -tags e2e -count=1 -timeout 90m -run '$(RUN)' ./test/e2e/...

demo: cell-up ## Target demo on the local cell, step by step (docs/status.md)
	test/demo.sh

release: ## Sign and publish the tagged release VERSION=vX.Y.Z (key: CELL_RELEASE_KEY)
	@[ -n "$(VERSION)" ] || { echo "usage: make release VERSION=vX.Y.Z" >&2; exit 1; }
	deploy/release.sh publish $(VERSION)

MAIL_BUILD = docker buildx build --builder cell-build --build-arg STALWART_COMMIT=$(STALWART_COMMIT) -f deploy/mail.Dockerfile -t $(MAIL_IMAGE):$(STALWART_VERSION)

# One platform at a time, since two release builds at once do not fit in a
# laptop's Docker; the push then takes both from the build cache.
mail-image: ## Build the mail server image (Stalwart without its enterprise code, amd64 and arm64), push it and print its digest for images.lock (E-208)
	docker buildx inspect cell-build >/dev/null 2>&1 || docker buildx create --name cell-build --driver docker-container >/dev/null
	$(MAIL_BUILD) --platform linux/arm64 deploy
	$(MAIL_BUILD) --platform linux/amd64 deploy
	$(MAIL_BUILD) --platform linux/amd64,linux/arm64 --push deploy
	@echo "$(MAIL_IMAGE):$(STALWART_VERSION)@$$(docker buildx imagetools inspect $(MAIL_IMAGE):$(STALWART_VERSION) | awk '/^Digest:/ {print $$2; exit}')"

# Tags of the push; the workflow adds main or the release tag.
PLATFORM_TAGS ?= $(shell git rev-parse HEAD)

platform-image: ## Build the platform image for amd64 and arm64 and push it as PLATFORM_IMAGE:<commit> (E-216); the workflow runs it on main and release tags
	docker buildx inspect cell-build >/dev/null 2>&1 || docker buildx create --name cell-build --driver docker-container >/dev/null
	docker buildx build --builder cell-build --platform linux/amd64,linux/arm64 --target operator $(foreach t,$(PLATFORM_TAGS),-t $(PLATFORM_IMAGE):$(t)) --push .

db-test: ## Platform database queries against a throwaway Postgres (Docker)
	@docker rm -f cell-db-test >/dev/null 2>&1 || true
	docker run -d --rm --name cell-db-test -e POSTGRES_PASSWORD=throwaway -p 127.0.0.1:55432:5432 postgres:$(word 1,$(subst -, ,$(POSTGRES_VERSION))) >/dev/null
	@trap 'docker rm -f cell-db-test >/dev/null' EXIT; \
	until docker exec cell-db-test pg_isready -U postgres -h 127.0.0.1 >/dev/null 2>&1; do sleep 1; done; \
	CELL_TEST_DATABASE='postgres://postgres:throwaway@127.0.0.1:55432/postgres?sslmode=disable' go test -count=1 -run TestDB ./internal/store/

dr-test: ## Restore an app into a freshly recreated local cell (destroys the cell)
	go test -tags 'e2e dr' -count=1 -timeout 60m -run TestRestoreIntoFreshCell -v ./test/e2e/...

LIMACTL := $(BIN)/lima/bin/limactl

$(LIMACTL):
	@mkdir -p $(BIN)/lima
	curl -fsSL https://github.com/lima-vm/lima/releases/download/v$(LIMA_VERSION)/lima-$(LIMA_VERSION)-$(shell uname -s)-$(shell uname -m).tar.gz | tar xz -C $(BIN)/lima

lima: $(LIMACTL)

vm-test: $(LIMACTL) ## Cell check on a fresh Ubuntu VM (Lima, local)
	test/vm/run.sh

model-prices: ## Refresh the model price list from LiteLLM at a commit: make model-prices COMMIT=<sha> (E-177)
	go run ./internal/modelprices/gen $(COMMIT)

generate: ## Regenerate deepcopy code and CRDs from api/
	go tool controller-gen object paths=./api/... crd paths=./api/... output:crd:artifacts:config=deploy/crd
