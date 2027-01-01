.DEFAULT_GOAL := help

.PHONY: help lock lint test test-cover test-integration test-refresh-race test-chart ci

PYTHON ?= python3
COUNT ?= 5

help:
	@echo "bkn-connect - available commands:"
	@echo "  make lock             - resolve requirements*.txt into the lock files (uv required)"
	@echo "  make lint             - run ruff"
	@echo "  make test             - run unit tests (no external services)"
	@echo "  make test-cover       - run unit tests and write test-result/junit.xml"
	@echo "  make test-integration - run all tests on MariaDB (BKN_CONNECT_TEST_DSN required)"
	@echo "  make test-refresh-race COUNT=100 - only the one with two processes and one token, 100 times"
	@echo "  make test-chart       - check the rendered chart (helm required)"

lock:
	uv pip compile requirements.txt --python-version 3.12 --universal --generate-hashes --output-file requirements.lock
	uv pip compile test-requirements.txt --python-version 3.12 --universal --generate-hashes --constraint requirements.lock --output-file test-requirements.lock

lint:
	$(PYTHON) -m ruff check .
	$(PYTHON) -m ruff format --check .

test test-cover: export BKN_CONNECT_TEST_DSN =
test:
	$(PYTHON) -m pytest -q

test-cover:
	@mkdir -p test-result
	$(PYTHON) -m pytest -q --junitxml=test-result/junit.xml

test-integration:
	@test -n "$$BKN_CONNECT_TEST_DSN" || { echo "BKN_CONNECT_TEST_DSN must name a disposable MariaDB schema"; exit 1; }
	$(PYTHON) -m pytest -q -m ''

test-refresh-race: export BKN_CONNECT_RACE_COUNT = $(COUNT)
test-refresh-race:
	@test -n "$$BKN_CONNECT_TEST_DSN" || { echo "BKN_CONNECT_TEST_DSN must name a disposable MariaDB schema"; exit 1; }
	$(PYTHON) -m pytest -q -m '' tests/test_refresh_race.py

test-chart:
	bash scripts/test_chart.sh

ci: lint test-cover
