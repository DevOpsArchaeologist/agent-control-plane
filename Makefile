GOLANGCI_LINT ?= golangci-lint
GOVULNCHECK   ?= $(shell go env GOPATH)/bin/govulncheck
VERSION       ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.DEFAULT_GOAL := help

.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*##"} /^[a-zA-Z_-]+:.*##/ {printf "  %-16s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: build
build: ## Build bin/agentgw
	go build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/agentgw ./cmd/agentgw

.PHONY: test
test: ## Run tests with the race detector
	go test -race ./...

.PHONY: cover
cover: ## Run tests and open a coverage report
	go test -race -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1

.PHONY: lint
lint: ## Run golangci-lint
	$(GOLANGCI_LINT) run ./...

.PHONY: fmt
fmt: ## Format code
	$(GOLANGCI_LINT) fmt ./...

.PHONY: vuln
vuln: ## Scan dependencies for known vulnerabilities
	$(GOVULNCHECK) ./...

.PHONY: tidy
tidy: ## Verify go.mod and go.sum are tidy
	go mod tidy
	git diff --exit-code go.mod go.sum

.PHONY: check
check: lint test vuln ## Everything CI checks

.PHONY: docker
docker: ## Build the container image
	docker build --build-arg VERSION=$(VERSION) -t agentgw:$(VERSION) .

.PHONY: snapshot
snapshot: ## Build release archives locally without publishing
	goreleaser release --snapshot --clean --skip=sign,sbom

.PHONY: run
run: build ## Run with the example config
	./bin/agentgw -config examples/agentgw.yaml
