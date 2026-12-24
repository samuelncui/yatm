#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname -- "${BASH_SOURCE[0]}")/.."
# Run the Go tests with every Catalog on PostgreSQL. YATM_TEST_POSTGRES_DSN is the URL of a disposable
# server, naming a database to connect to; each test creates and drops its own database. Without it, a
# temporary local container of YATM_TEST_POSTGRES_IMAGE (postgres:17) serves the run and is removed
# afterwards. The container never waits for its disk, which makes the run faster and its data worthless.
if [[ -z "${YATM_TEST_POSTGRES_DSN:-}" ]]; then
  name="yatm-test-postgres-$$"
  docker run -d --rm --name "$name" -e POSTGRES_PASSWORD=yatmtest -p 127.0.0.1::5432 "${YATM_TEST_POSTGRES_IMAGE:-postgres:17}" \
    -c fsync=off -c synchronous_commit=off -c full_page_writes=off -c max_connections=500 > /dev/null
  trap 'docker rm -f "$name" > /dev/null 2>&1 || true' EXIT
  # The image's initialization server accepts no TCP connections, so a TCP probe waits for the final one.
  until docker exec "$name" pg_isready -h 127.0.0.1 -U postgres --quiet; do
    sleep 1
  done
  port=$(docker port "$name" 5432/tcp | head -n 1 | sed 's/.*://')
  export YATM_TEST_POSTGRES_DSN="postgres://postgres:yatmtest@127.0.0.1:${port}/postgres?sslmode=disable"
fi
# The Library package takes long, since each test creates a database.
go test -count=1 -timeout 30m "${@:-./internal/...}"
