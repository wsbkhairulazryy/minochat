# MinoChat developer commands. Run `make help` to list them.

-include .env
export

BIN          := bin
GOBIN        := $(shell go env GOPATH)/bin
VERSION      ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS      := -s -w -X main.version=$(VERSION)
COMPOSE      := docker compose -f deploy/docker-compose.yml --env-file .env

TEMPL_VERSION    := v0.3.1118
SQLC_VERSION     := v1.31.1
TAILWIND_VERSION := v4.1.18
TAILWIND_OS      := $(shell uname -s | tr '[:upper:]' '[:lower:]' | sed 's/darwin/macos/')
TAILWIND_ARCH    := $(shell uname -m | sed 's/x86_64/x64/;s/aarch64/arm64/')
TAILWIND         := $(BIN)/tailwindcss-$(TAILWIND_VERSION)

.DEFAULT_GOAL := help

.PHONY: help
help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-12s\033[0m %s\n", $$1, $$2}'

.env:
	cp .env.example .env

## ---- setup -------------------------------------------------------------

.PHONY: tools
tools: $(TAILWIND) ## Install code generators (templ, sqlc) and Tailwind
	go install github.com/a-h/templ/cmd/templ@$(TEMPL_VERSION)
	go install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)

# Downloaded under a temporary name first, so an interrupted download never
# leaves a broken binary behind. On macOS the binary is re-signed (ad hoc):
# without a valid signature macOS stops it with "Killed: 9".
$(TAILWIND):
	mkdir -p $(BIN)
	curl -sSfL -o $@.download https://github.com/tailwindlabs/tailwindcss/releases/download/$(TAILWIND_VERSION)/tailwindcss-$(TAILWIND_OS)-$(TAILWIND_ARCH)
	chmod +x $@.download
	@if [ "$$(uname -s)" = "Darwin" ]; then codesign --force --sign - $@.download; fi
	mv $@.download $@
	$@ --help >/dev/null

## ---- development -------------------------------------------------------

.PHONY: up
up: .env ## Start PostgreSQL, Redis, S3 storage and Mailpit
	$(COMPOSE) up -d --wait

.PHONY: down
down: ## Stop the dev services (data is kept)
	$(COMPOSE) down

.PHONY: reset
reset: ## Stop the dev services and DELETE their data
	$(COMPOSE) down -v

.PHONY: generate
generate: ## Regenerate templ and sqlc code, and the CSS
	$(GOBIN)/templ generate
	$(GOBIN)/sqlc generate
	$(MAKE) css

.PHONY: css
css: $(TAILWIND) ## Build the CSS
	$(TAILWIND) -i web/styles/input.css -o web/static/css/app.css --minify

.PHONY: migrate
migrate: .env ## Apply database migrations
	go run ./cmd/app migrate up

.PHONY: migrate-down
migrate-down: .env ## Roll back the last migration
	go run ./cmd/app migrate down

.PHONY: migration
migration: ## Create a migration: make migration name=add_tickets
	@test -n "$(name)" || (echo "usage: make migration name=add_tickets" && exit 1)
	@n=$$(ls db/migrations/*.sql 2>/dev/null | wc -l | tr -d ' '); \
	f=db/migrations/$$(printf '%05d' $$((n+1)))_$(name).sql; \
	printf -- '-- +goose Up\n\n-- +goose Down\n' > $$f; echo "created $$f"

.PHONY: admin
admin: .env ## Create an admin: make admin org="Company" name="Full Name" email=you@company.com
	@test -n "$(org)" -a -n "$(name)" -a -n "$(email)" || (echo 'usage: make admin org="Company" name="Full Name" email=you@company.com' && exit 1)
	go run ./cmd/app create-admin -org "$(org)" -name "$(name)" -email "$(email)"

.PHONY: run
run: .env ## Run the web server
	go run ./cmd/app serve

.PHONY: worker
worker: .env ## Run the background worker
	go run ./cmd/app worker

.PHONY: dev
dev: .env ## Run the web server, reloading templates and CSS on change
	$(MAKE) -j3 dev-templ dev-css dev-server

.PHONY: dev-templ dev-css dev-server
dev-templ:
	$(GOBIN)/templ generate --watch
dev-css: $(TAILWIND)
	$(TAILWIND) -i web/styles/input.css -o web/static/css/app.css --watch
dev-server:
	go run github.com/air-verse/air@v1.62.0 \
		--build.cmd "go build -o $(BIN)/app ./cmd/app" \
		--build.bin "$(BIN)/app" --build.args_bin "serve" \
		--build.include_ext "go,css,js" --build.exclude_dir "bin,deploy,docs,node_modules" \
		--build.exclude_regex "_test\\.go"

## ---- quality -----------------------------------------------------------

.PHONY: test
test: ## Run the tests
	go test -race ./...

.PHONY: lint
lint: ## Check formatting and run go vet
	@out=$$(gofmt -l cmd db internal web); test -z "$$out" || (echo "$$out" && echo "run: gofmt -w ." && exit 1)
	go vet ./...

.PHONY: check
check: lint test ## Run lint and tests

## ---- build -------------------------------------------------------------

.PHONY: build
build: ## Build the binary into bin/app
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)/app ./cmd/app

.PHONY: docker
docker: ## Build the Docker image
	docker build -f deploy/Dockerfile --build-arg VERSION=$(VERSION) -t minochat:$(VERSION) .
