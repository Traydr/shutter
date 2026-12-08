# Checks the Go module (Control and the Executors) beside what its images ship
# and depend on: `pnpm test:go`, from the repository root. The checks run as
# build steps, so an unchanged tree is a cache hit.
FROM golang:1.27-trixie
# postgresql-17 is the major version Control runs against and the one the
# TypeScript suite starts.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ffmpeg poppler-data poppler-utils postgresql-17 \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY apps/go/ ./
# Without these, a test that needs ffmpeg, poppler, or Postgres skips when it is missing.
ENV SHUTTER_REQUIRE_MEDIA_TOOLS=1 \
    SHUTTER_REQUIRE_DATABASE=1 \
    SHUTTER_TEST_DATABASE_URL=postgres://postgres@127.0.0.1:5432/postgres
RUN unformatted="$(gofmt -l .)"; test -z "$unformatted" || { echo "gofmt would change: $unformatted"; exit 1; }
RUN go vet ./...
# The tests that need Postgres create one database each on a server that lives
# for this step only. Postgres refuses to run as root, so the server runs as
# `postgres` while the tests stay root. It trusts local connections, listens on
# loopback, and takes more connections than the default 100 because packages
# test in parallel and each test database has its own pool. The cluster uses
# C.UTF-8, which orders text by code point as the TypeScript suite's Postgres does.
RUN set -eu; \
    postgres=/usr/lib/postgresql/17/bin; \
    install --directory --owner=postgres --group=postgres /tmp/shutter-postgres; \
    runuser -u postgres -- "$postgres/initdb" --auth=trust --username=postgres \
      --encoding=UTF8 --locale=C.UTF-8 --pgdata=/tmp/shutter-postgres >/dev/null; \
    runuser -u postgres -- "$postgres/pg_ctl" --pgdata=/tmp/shutter-postgres --log=/tmp/shutter-postgres.log --wait \
      --options="-c listen_addresses=127.0.0.1 -c max_connections=500 -c fsync=off" start >/dev/null; \
    go test -race ./...; \
    runuser -u postgres -- "$postgres/pg_ctl" --pgdata=/tmp/shutter-postgres --mode=fast --wait stop >/dev/null; \
    rm -rf /tmp/shutter-postgres /tmp/shutter-postgres.log
