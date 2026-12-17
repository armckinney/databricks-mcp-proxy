.PHONY: all fmt lint test test-integration test-live clean build install release-snapshot

VERSION ?= dev
LDFLAGS := -s -w -X main.version=$(VERSION)

all: clean fmt lint test build

fmt:
	@echo "Formatting Go code..."
	@go fmt ./...

lint:
	@echo "Linting Go code..."
	@test -z "$$(gofmt -l .)" || (echo "Run gofmt to fix formatting:" && gofmt -l . && exit 1)
	@go vet ./...

test:
	@echo "Running unit tests (integration tests skipped by default)..."
	@go test -race -v ./...

test-integration:
	@echo "Running binary integration tests (mock gateway)..."
	@RUN_INTEGRATION_TESTS=1 go test -race -v ./tests/integration/...

test-live:
	@echo "Running live Databricks workspace integration tests..."
	@RUN_INTEGRATION_TESTS=1 RUN_LIVE_DATABRICKS_TESTS=1 go test -race -v ./tests/integration/...

clean:
	@echo "Cleaning build artifacts..."
	@rm -rf databricks-mcp-proxy bin/ dist/ coverage.out coverage.html

build:
	@echo "Building databricks-mcp-proxy binary..."
	@CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o databricks-mcp-proxy ./cmd/databricks-mcp-proxy

install: build
	@INSTALL_DIR="$${INSTALL_DIR:-/usr/local/bin}"; \
	if [ ! -w "$$INSTALL_DIR" ]; then INSTALL_DIR="$$HOME/.local/bin"; fi; \
	mkdir -p "$$INSTALL_DIR"; \
	install -m 0755 databricks-mcp-proxy "$$INSTALL_DIR/databricks-mcp-proxy"; \
	echo "✓ Installed databricks-mcp-proxy to $$INSTALL_DIR/databricks-mcp-proxy"

release-snapshot:
	@goreleaser release --snapshot --clean
