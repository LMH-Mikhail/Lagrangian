APP_NAME := lagrangian
SERVER_BIN := bin/$(APP_NAME)-server
AGENT_BIN := bin/$(APP_NAME)-agent
MCP_BIN := bin/$(APP_NAME)-mcp
FRONTEND_DIR := frontend
EMBED_DIST := internal/transport/httpapi/webdist/dist

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
BUILD_TIME ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
VERSION_PKG := github.com/lagrangian-dev/lagrangian/internal/version
LDFLAGS := -s -w -X $(VERSION_PKG).Version=$(VERSION) -X $(VERSION_PKG).Commit=$(COMMIT) -X $(VERSION_PKG).BuildTime=$(BUILD_TIME)

.PHONY: help dev-backend dev-frontend build-frontend build build-linux-amd64 build-linux-arm64 build-darwin-amd64 build-darwin-arm64 build-windows test clean

help:
	@echo "Lagrangian Makefile targets:"
	@echo "  make test               - Run Go -race tests and frontend typecheck/build"
	@echo "  make build-frontend     - Build Vue 3 frontend and sync assets for Go embed"
	@echo "  make build              - Build frontend + native lagrangian-server / lagrangian-agent / lagrangian-mcp"
	@echo "  make build-linux-amd64  - Cross-compile Linux amd64 binaries (zero CGO)"
	@echo "  make build-linux-arm64  - Cross-compile Linux arm64 binaries (zero CGO)"
	@echo "  make build-darwin-amd64 - Cross-compile macOS amd64 binaries (zero CGO)"
	@echo "  make build-darwin-arm64 - Cross-compile macOS arm64 binaries (zero CGO)"
	@echo "  make build-windows      - Cross-compile Windows amd64 binaries (zero CGO)"
	@echo "  make dev-backend        - Run Go server locally in dev mode"
	@echo "  make dev-frontend       - Run Vite dev server with API proxy"
	@echo "  make clean              - Remove build artifacts"

build-frontend:
	cd $(FRONTEND_DIR) && pnpm install --frozen-lockfile || pnpm install
	cd $(FRONTEND_DIR) && pnpm build
	rm -rf $(EMBED_DIST)
	mkdir -p $(EMBED_DIST)
	touch $(EMBED_DIST)/.gitkeep
	cp -R $(FRONTEND_DIR)/dist/. $(EMBED_DIST)/

build: build-frontend
	mkdir -p bin
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(SERVER_BIN) ./cmd/lagrangian-server
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(AGENT_BIN) ./cmd/lagrangian-agent
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(MCP_BIN) ./cmd/lagrangian-mcp

build-linux-amd64: build-frontend
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(APP_NAME)-server-linux-amd64 ./cmd/lagrangian-server
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(APP_NAME)-agent-linux-amd64 ./cmd/lagrangian-agent
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(APP_NAME)-mcp-linux-amd64 ./cmd/lagrangian-mcp

build-linux-arm64: build-frontend
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(APP_NAME)-server-linux-arm64 ./cmd/lagrangian-server
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(APP_NAME)-agent-linux-arm64 ./cmd/lagrangian-agent
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(APP_NAME)-mcp-linux-arm64 ./cmd/lagrangian-mcp

build-darwin-amd64: build-frontend
	mkdir -p dist
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(APP_NAME)-server-darwin-amd64 ./cmd/lagrangian-server
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(APP_NAME)-agent-darwin-amd64 ./cmd/lagrangian-agent
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(APP_NAME)-mcp-darwin-amd64 ./cmd/lagrangian-mcp

build-darwin-arm64: build-frontend
	mkdir -p dist
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(APP_NAME)-server-darwin-arm64 ./cmd/lagrangian-server
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(APP_NAME)-agent-darwin-arm64 ./cmd/lagrangian-agent
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(APP_NAME)-mcp-darwin-arm64 ./cmd/lagrangian-mcp

build-windows: build-frontend
	mkdir -p dist
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(APP_NAME)-server-windows-amd64.exe ./cmd/lagrangian-server
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(APP_NAME)-agent-windows-amd64.exe ./cmd/lagrangian-agent
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(APP_NAME)-mcp-windows-amd64.exe ./cmd/lagrangian-mcp

dev-backend:
	go run ./cmd/lagrangian-server --dev

dev-frontend:
	cd $(FRONTEND_DIR) && pnpm dev

test:
	go test -v -race ./...
	cd $(FRONTEND_DIR) && pnpm typecheck && pnpm build

clean:
	rm -rf bin dist $(EMBED_DIST)/* $(FRONTEND_DIR)/dist
	touch $(EMBED_DIST)/.gitkeep
