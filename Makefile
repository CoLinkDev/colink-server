APP=colink-server
TUNNEL_NODE_VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
TUNNEL_NODE_LDFLAGS = -X main.buildVersion=$(TUNNEL_NODE_VERSION)

.PHONY: run run-tunnel-node build-tunnel-node test tidy fmt docker-up docker-down frontend-install frontend-dev frontend-test frontend-build

run:
	go run ./cmd/server

run-tunnel-node:
	go run -ldflags "$(TUNNEL_NODE_LDFLAGS)" ./cmd/tunnel-node

build-tunnel-node:
	go build -ldflags "$(TUNNEL_NODE_LDFLAGS)" -o bin/tunnel-node ./cmd/tunnel-node

test:
	go test ./...

tidy:
	go mod tidy

fmt:
	go fmt ./...

docker-up:
	docker compose -f docker-compose.dev.yml up -d --build

docker-down:
	docker compose -f docker-compose.dev.yml down

frontend-install:
	pnpm --dir web/console install --frozen-lockfile

frontend-dev:
	pnpm --dir web/console run dev

frontend-test:
	pnpm --dir web/console run test

frontend-build:
	pnpm --dir web/console run build
