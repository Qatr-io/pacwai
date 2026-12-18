GO      ?= go
BIN     := bin/pacwai
ENV_EX  := .env
ENV     := $(shell [ -f $(ENV_EX) ] && cat $(ENV_EX) 2>/dev/null || true)

.PHONY: all build test run web run-web docker-smoke

all: build

build:
	$(GO) build -o $(BIN) ./cmd/pacwai

test:
	$(GO) vet ./...
	$(GO) test ./...

# Build the React console into internal/console/dist (embedded by Go).
web:
	cd web && npm install --no-fund --no-audit && npm run build

# Run the backend with the embedded console.
run: build
	$(ENV) $(BIN)

# Vite dev server with API proxy to :8080 (run the backend separately).
run-web:
	cd web && npm install --no-fund --no-audit && npm run dev

# Full stack via compose, then the E2E smoke test against :8080.
docker-smoke:
	docker compose -f deploy/compose/docker-compose.yml up -d --build
	./smoke/smoke.sh
