.DEFAULT_GOAL := help

.PHONY: help build backend backend-linux frontend release release-check preview generate demo demo-dev check test-race test-pure-go test-million test-postgres test-decoders test-e2e test-package-tools test-performance-tools performance-collect performance-check

PERF_TIER ?= fast

help:
	@printf '%s\n' 'YATM development commands:' \
	  '  build         Build backend and frontend into output/' \
	  '  backend       Build backend programs' \
	  '  backend-linux Build static Linux backend programs' \
	  '  frontend      Build frontend assets' \
	  '  release       Package a main release (RELEASE_VERSION, TARGET_NAME required)' \
	  '  release-check Check clean candidate source, public history and all source gates' \
	  '  preview       Build the optional native Preview release (RELEASE_VERSION required)' \
	  '  generate      Generate Go, TypeScript and legacy protobuf code' \
	  '  demo          Start the local Demo (YATM_DEMO_RESET=1 resets its fixture)' \
	  '  demo-dev      Start the Demo backend and Vite hot reload' \
	  '  check         Run full integration checks (use affected runners during review)' \
	  '  test-race     Run Go race checks' \
	  '  test-pure-go  Run the Go tests that use SQLite with its driver without cgo' \
	  '  test-million  List and Scan a million files' \
	  '  test-postgres Run Go tests on PostgreSQL Catalogs (YATM_TEST_POSTGRES_DSN, or a local Docker postgres:17)' \
	  '  test-decoders Decode compressed frames with released zstd and lz4 versions' \
	  '  test-e2e      Run CLI E2E against explicitly selected candidate binaries' \
	  '  test-package-tools Check the local/SSH package-acceptance controller' \
	  '  test-performance-tools Check performance collection and comparison tools' \
	  '  performance-collect Collect paired benchmarks in an idle environment' \
	  '  performance-check Check the evidence in PERF_OUTPUT'

build: backend frontend

backend:
	./build/backend/build.sh

backend-linux:
	./build/backend/cross-linux.sh

frontend:
	./frontend/scripts/build.sh

release:
	./build/release/build.sh

preview:
	./previewworker/build/build.sh

generate:
	./dev/generate.sh

demo:
	./dev/demo.sh

demo-dev:
	./dev/demo.sh --dev

# Development/review uses affected native runners; this is the explicit full integration gate.
check:
	node dev/check-documents.mjs
	go run ./dev/check-idl.go
	go test ./...
	go vet ./...
	go vet -tags=e2e ./e2e
	pnpm --dir frontend check
	node --test dev/demo.test.mjs build/backend/*.test.mjs build/release/*.test.mjs previewworker/build/*.test.mjs e2e/ltfs-file-backend/*.test.mjs
	$(MAKE) test-performance-tools
	$(MAKE) test-package-tools
	./dev/check-shell.sh

# Candidate CI runs this once before the platform matrix, with the race tests in a job of their own; no
# duplicate local preflight is required.
RELEASE_CHECKS ?= check test-race test-pure-go
release-check:
	node build/release/check-source.mjs
	node build/release/check-content.mjs source . HEAD
	node build/release/check-preview-fixtures.mjs
	$(MAKE) GOWORK=off $(RELEASE_CHECKS)
	$(MAKE) GOWORK=off generate
	node build/release/check-source.mjs
	$(MAKE) GOWORK=off generate
	node build/release/check-source.mjs

test-race:
	go test -race ./...

test-pure-go:
	CGO_ENABLED=0 go test ./internal/library ./entity ./internal/executor/... ./internal/files ./internal/apis ./internal/migrate/legacy ./internal/demo ./internal/preview/... ./internal/media/... ./internal/resource

test-million:
	YATM_PERF_MILLION=1 YATM_SCAN_PERF_MILLION=1 go test -count=1 -v -timeout 60m -run 'MillionStructural$$' ./internal/apis ./internal/executor/scan

test-postgres:
	./dev/test-postgres.sh

test-decoders:
	./dev/test-decoders.sh

test-performance-tools:
	node --test dev/check-performance.test.mjs dev/performance/*.test.mjs frontend/scripts/compare-performance.test.mjs

# Run separately from other builds and tests; the collector rejects incomplete inputs.
performance-collect:
	node dev/performance/collect.mjs --baseline "$(PERF_BASELINE)" --candidate "$(PERF_CANDIDATE)" --harness "$(PERF_HARNESS)" --out "$(PERF_OUTPUT)" --tier "$(PERF_TIER)" --environment "$(PERF_ENVIRONMENT)" --idle

performance-check:
	node dev/check-performance.mjs "$(PERF_OUTPUT)"

test-e2e:
	@test -n "$(YATM_E2E_BIN_DIR)" || { echo 'Set YATM_E2E_BIN_DIR to the extracted candidate binaries' >&2; exit 1; }
	@if test -n "$(YATM_TEST_PREVIEW_HELPER)"; then node build/release/check-preview-fixtures.mjs; fi
	YATM_E2E_BIN_DIR="$(abspath $(YATM_E2E_BIN_DIR))" go test -tags=e2e -count=1 -v ./e2e

test-package-tools:
	PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s e2e -p 'test_*.py'
