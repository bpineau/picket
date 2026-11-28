# Makefile for picket. Run `make help` for the list of targets.
#
# The linters and govulncheck are tools, never dependencies: `make tools`
# installs them into GOBIN at the pinned versions below, and go.mod never
# mentions them.

BINARY  := picket
GO      ?= go
TIMEOUT ?= 120s

GOLANGCI_LINT_VERSION := v2.15.0
GOVULNCHECK_VERSION   := v1.10.0

.DEFAULT_GOAL := check

.PHONY: build
build: ## Build the picket binary for this machine
	CGO_ENABLED=0 $(GO) build -trimpath -o $(BINARY) .

.PHONY: test
test: ## Run the unit tests with the race detector
	$(GO) test -race -timeout $(TIMEOUT) ./...

.PHONY: cover
cover: ## Report test coverage per package and in total
	$(GO) test -timeout $(TIMEOUT) -cover ./...
	@$(GO) test -timeout $(TIMEOUT) -coverpkg=./... -coverprofile=cover.out ./... > /dev/null
	@$(GO) tool cover -func=cover.out | tail -1

.PHONY: integration
integration: ## Run the Docker integration test (Linux with Docker, Compose and strace)
	$(GO) test -tags integration -count=1 -v -timeout 12m -run '^TestDockerIntegration$$' .

.PHONY: fmt
fmt: ## Reformat the sources with gofmt
	gofmt -w .

.PHONY: fmt-check
fmt-check: ## Fail if a source file is not gofmt-formatted
	@out=$$(gofmt -l .) || exit 1; \
	if [ -n "$$out" ]; then echo "gofmt needed on:"; echo "$$out"; exit 1; fi

.PHONY: vet
vet: ## Run go vet, the integration test included
	$(GO) vet ./...
	GOOS=linux $(GO) vet -tags integration .

.PHONY: nodeps
nodeps: ## Fail if go.mod requires any module
	@mod=$$($(GO) mod edit -json) || exit 1; \
	case "$$mod" in *'"Require"'*) echo "go.mod must not require any module"; exit 1;; esac

.PHONY: lint
lint: ## Run golangci-lint (staticcheck, revive, gocritic, errcheck, ...)
	@command -v golangci-lint > /dev/null || { echo "golangci-lint not found: run make tools"; exit 1; }
	golangci-lint run ./...
	GOOS=linux golangci-lint run --build-tags integration .

.PHONY: vuln
vuln: ## Check the code and its Go version against the Go vulnerability database
	@command -v govulncheck > /dev/null || { echo "govulncheck not found: run make tools"; exit 1; }
	govulncheck ./...

.PHONY: tools
tools: ## Install the pinned golangci-lint and govulncheck into GOBIN
	$(GO) install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	$(GO) install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)

.PHONY: check
check: fmt-check vet nodeps lint vuln test ## Run every gate, as CI does

.PHONY: clean
clean: ## Remove the built binary
	rm -f $(BINARY) cover.out

.PHONY: help
help: ## List the targets
	@grep -hE '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{ printf "%-12s %s\n", $$1, $$2 }'
