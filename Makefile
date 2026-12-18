.PHONY: help run build test test-race test-integration fmt vet tidy docker-up docker-down

DATABASE_URL ?= postgres://postgres:postgres@localhost:5432/tax?sslmode=disable

help: ## Show available targets
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-18s %s\n", $$1, $$2}'

run: ## Run the API locally (applies migrations on start-up)
	DATABASE_URL="$(DATABASE_URL)" go run ./cmd/api

build: ## Build the API binary into ./bin
	go build -trimpath -o bin/api ./cmd/api

test: ## Unit tests (domain + HTTP with in-memory store)
	go test ./...

test-race: ## Unit tests with the race detector
	go test -race ./...

test-integration: ## Store tests against PostgreSQL (needs the db container)
	DATABASE_URL="$(DATABASE_URL)" TEST_DATABASE_URL="$(DATABASE_URL)" go test -tags=integration ./internal/store/... -v

fmt: ## Format code
	gofmt -w .

vet: ## Run go vet
	go vet ./...

tidy: ## Tidy go.mod / go.sum
	go mod tidy

docker-up: ## Start PostgreSQL + API with docker compose
	docker compose up --build -d

docker-down: ## Stop and remove containers
	docker compose down -v
