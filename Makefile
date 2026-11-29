# Copyright 2026 Asis Sethi
# SPDX-License-Identifier: Apache-2.0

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
lint: headers ## Run golangci-lint and check license headers
	$(GOLANGCI_LINT) run ./...

.PHONY: headers
headers: ## Check scripts, Makefile and Dockerfile carry the license header (Go files are checked by goheader)
	@missing=$$(git ls-files '*.sh' '*.py' Makefile Dockerfile | xargs grep -L 'SPDX-License-Identifier: Apache-2.0'); \
	if [ -n "$$missing" ]; then echo "missing license header:"; echo "$$missing"; exit 1; fi
	@leaked=$$(git grep -l 'Licensed under the agentgw Enterprise License' -- ':!LICENSING.md' ':!Makefile' || true); \
	if [ -n "$$leaked" ]; then echo "enterprise code must not be in this repository:"; echo "$$leaked"; exit 1; fi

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

.PHONY: bench
bench: ## Measure the latency agentgw adds to a model call (see docs/BENCHMARKS.md)
	go test -run='^$$' -bench='^BenchmarkOverhead' -benchtime=5000x -count=10 ./internal/gateway/

.PHONY: fuzz
fuzz: ## Fuzz the token verifier and tool hashing
	go test -run='^$$' -fuzz=FuzzVerify -fuzztime=30s ./internal/authn/
	go test -run='^$$' -fuzz=FuzzHash -fuzztime=15s ./internal/toolpin/

CHART        := charts/agentgw
CHART_VALUES := $(CHART)/tests/values/base.yaml
CRD_SCHEMAS  := https://raw.githubusercontent.com/datreeio/CRDs-catalog/main/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json

.PHONY: chart
chart: ## Lint, unit-test and schema-validate the Helm chart (needs helm, helm-unittest, kubeconform)
	helm lint $(CHART) --strict -f $(CHART_VALUES)
	helm lint $(CHART) --strict -f examples/eks-values.yaml
	helm lint $(CHART) --strict -f examples/nvidia-nim-values.yaml
	kubeconform -strict -summary -kubernetes-version 1.31.0 examples/agents-networkpolicy.yaml
	helm unittest $(CHART)
	helm template agentgw $(CHART) -f $(CHART_VALUES) \
		--set metrics.serviceMonitor.enabled=true --set networkPolicy.enabled=true \
		--set admin.existingSecret=agentgw-admin \
		| kubeconform -strict -summary -kubernetes-version 1.31.0 \
			-schema-location default -schema-location '$(CRD_SCHEMAS)'

.PHONY: check
check: lint test vuln ## Everything CI checks for Go code (run `make chart` for the chart)

.PHONY: docker
docker: ## Build the container image
	docker build --build-arg VERSION=$(VERSION) -t agentgw:$(VERSION) .

.PHONY: snapshot
snapshot: ## Build release archives locally without publishing
	goreleaser release --snapshot --clean --skip=sign,sbom

.PHONY: run
run: build ## Run with the example config
	./bin/agentgw -config examples/agentgw.yaml

.PHONY: demo-video
demo-video: build ## Record the demo video (needs vhs, ffmpeg, Google Chrome)
	vhs demo/demo.tape
	demo/compose.sh
