.DEFAULT_GOAL := help
SHELL := bash

IMAGE   ?= runner-router:dev
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
CHART   := deploy/helm/runner-router

.PHONY: help
help: ## List the targets
	@awk 'BEGIN {FS = ":.*##"} /^[a-zA-Z_-]+:.*##/ {printf "  %-12s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: fmt
fmt: ## Format the Go code
	gofmt -w .

.PHONY: lint
lint: ## gofmt check and go vet
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo "run: make fmt"; exit 1; }
	go vet ./...

.PHONY: test
test: ## Unit tests with the race detector
	go test -count=1 -race ./...

.PHONY: build
build: ## Build ./bin/runner-router for this machine
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/runner-router .

.PHONY: image
image: ## Build the container image for this machine's platform
	docker buildx build --load --build-arg VERSION=$(VERSION) -t $(IMAGE) .

.PHONY: image-multiarch
image-multiarch: ## Build (not load) linux/amd64 and linux/arm64
	docker buildx build --platform linux/amd64,linux/arm64 --build-arg VERSION=$(VERSION) -t $(IMAGE) .

.PHONY: helm-lint
helm-lint: ## Lint and render the Helm chart with the CI values
	helm lint $(CHART) -f $(CHART)/ci/test-values.yaml
	helm template runner-router $(CHART) -f $(CHART)/ci/test-values.yaml > /dev/null

.PHONY: ci
ci: lint test helm-lint ## What CI runs, minus the image smoke test
