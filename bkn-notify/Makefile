.DEFAULT_GOAL := help

.PHONY: help build lint test test-integration

help:
	@echo "bkn-notify - available commands:"
	@echo "  make build            - build the server"
	@echo "  make lint             - run golangci-lint"
	@echo "  make test             - run unit tests (no external services)"
	@echo "  make test-integration - run the MariaDB store tests (BKN_NOTIFY_TEST_MYSQL_DSN required)"

build:
	cd server && go build ./...

lint:
	cd server && golangci-lint run ./...

test:
	cd server && go test -count=1 ./...

test-integration:
	@test -n "$$BKN_NOTIFY_TEST_MYSQL_DSN" || { echo "BKN_NOTIFY_TEST_MYSQL_DSN must reference a disposable MariaDB test schema"; exit 1; }
	cd server && go test -tags=integration -count=1 ./drivenadapter/mariadb/...
