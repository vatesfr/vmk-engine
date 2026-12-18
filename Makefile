REGISTRY ?= ghcr.io
USERNAME ?= vatesfr
PROJECT ?= vmk-engine
IMAGE ?= $(REGISTRY)/$(USERNAME)/$(PROJECT)
HELMREPO ?= $(REGISTRY)/$(USERNAME)/charts
PLATFORM ?= linux/amd64
PUSH ?= false

VERSION ?= $(shell git describe --dirty --tags --match='v*' 2>/dev/null || echo dev)
TAG ?= $(VERSION)

BUILD_ARGS := --platform=$(PLATFORM)
ifeq ($(PUSH),true)
BUILD_ARGS += --push=$(PUSH)
BUILD_ARGS += --output type=image,annotation-index.org.opencontainers.image.source="https://github.com/$(USERNAME)/$(PROJECT)",annotation-index.org.opencontainers.image.description="VMK Engine Cluster API HTTP service"
else
BUILD_ARGS += --output type=docker
endif

COSIGN_ARGS ?=

.PHONY: lint
lint: ## Lint Code
	golangci-lint run --config .golangci.yml

.PHONY: pre-commit-install
pre-commit-install: ## Install the pre-commit and pre-push Git hooks
	pre-commit install --hook-type pre-commit --hook-type pre-push

.PHONY: pre-commit
pre-commit: ## Run every pre-commit hook on the repository
	pre-commit run --all-files

.PHONY: vuln
vuln: ## Check for known vulnerabilities
	govulncheck ./...

.PHONY: unit
unit: ## Unit Tests
	go test -tags=unit $(shell go list ./...) $(TESTARGS)

.PHONY: run
run: ## Run the application
	go run ./cmd/${PLUGIN_NAME} --v 5 --node-name $(KUBE_NODE_NAME) --endpoint=unix:///csi/csi.sock --vdi-name-prefix=$(VDI_NAME_PREFIX) --cluster-tag=$(CLUSTER_TAGS) --xo-client-timeout=240s

.PHONY: mocks
mocks: ## Generate mocks
	go generate ./...

.PHONY: run-local
run-local: ## Run the application locally
	go run ./cmd/http_server \
		--kube-client=kubeconfig \
		--kubeconfig="$(HOME)/.kube/config" \
		--namespace=default \
		--address=127.0.0.1 \
		--port=8080 \
		--no-tls

.PHONY: images
images: ## Build the image (PUSH=true to push it)
	docker buildx build $(BUILD_ARGS) \
		-t $(IMAGE):$(TAG) \
		-f Dockerfile .

.PHONY: images-cosign
images-cosign: ## Sign the pushed image with Cosign
	@cosign sign --yes $(COSIGN_ARGS) --recursive $(IMAGE):$(TAG)

.PHONY: helm-login
helm-login: ## Log in to the Helm OCI registry
	@echo "$${HELM_TOKEN}" | helm registry login $(REGISTRY) --username $(USERNAME) --password-stdin

.PHONY: helm-release
helm-release: ## Package, push and sign the Helm chart
	@rm -rf dist/
	@helm package charts/vmk-engine -d dist
	@helm push dist/vmk-engine-*.tgz oci://$(HELMREPO) 2>&1 | tee dist/.digest
	@cosign sign --yes $(COSIGN_ARGS) $(HELMREPO)/vmk-engine@$$(awk -F "[, ]+" '/Digest/{print $$NF}' dist/.digest)
