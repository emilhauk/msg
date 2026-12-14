.PHONY: test test-db test-go test-e2e lint db-up install-hooks

# Run all tests: lint, fast Go unit tests, and browser E2E tests.
test: lint test-go test-e2e

test-db:
	docker compose --profile test up -d --wait mariadb-test

# Fast Go HTTP integration tests (excludes browser tests via -short).
# Redis is provided in-process by miniredis; MariaDB by the mariadb-test service.
test-go: test-db
	go test ./... -race -timeout 120s -count=1 -short

# Browser E2E tests using go-rod + headless Chromium.
# Requires Chromium to be installed (rod auto-downloads if not found).
test-e2e: test-db
	go test ./internal/browser/... -v -timeout 120s

# JS lint via oxlint.
lint:
	npm run lint

db-up:
	docker compose up -d --wait mariadb
	docker compose run --rm --user "$$(id -u):$$(id -g)" dbmate up

# Activate git hooks stored in .githooks/
install-hooks:
	git config core.hooksPath .githooks
