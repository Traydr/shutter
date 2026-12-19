# Development

## Requirements

- Node 26 (`>=26.0.0 <27`, pinned to an exact release in `.node-version`)
- pnpm 12 (pinned via `packageManager`)
- A container runtime — Docker, OrbStack, or Podman — for `pnpm test:go` and
  for the [local Control](#the-admin-application) the admin application is
  developed against

```sh
pnpm install --frozen-lockfile
pnpm check
```

`pnpm check` is the full gate: `lint` + `typecheck` + `test` + `build`. It
needs no container runtime.

Cloudflare Workers Builds sets `WORKERS_CI=1`, and
`scripts/run-workspace-tests.mjs` skips `test:node` there: it runs the worker
tests plus the rest of the gate.

The Go module in `apps/go`, which holds Control and the Executors, is outside
the workspace and outside `pnpm check`. `pnpm test:go` checks it (`gofmt`,
`go vet`, and `go test -race`) in a container that carries Go, ffmpeg, poppler,
and Postgres 17. The image starts its own Postgres for the step that runs the
tests, so the command needs the container runtime and nothing else: no local Go
toolchain and no database.

Nothing runs these gates for you. The GitHub Actions workflow in
`.github/workflows/ci.yml` starts only by hand, so run `pnpm check` and
`pnpm test:go` locally before a change merges.

## Configuration

Copy `.env.example` to `.env` at the repository root and fill in what you need;
`apps/edge/.dev.vars.example` covers the Worker separately, and Wrangler loads
`.dev.vars`. The Go binaries read their process environment and nothing else,
so export the file before running one (`set -a; source .env; set +a`).

Services are **fail-closed**: a missing variable does not crash startup, but the
affected route returns 401 or 503 until it is configured. You can bring the
stack up one capability at a time. Control reports what it could not enable in
one `control.service.features` event at startup, naming each disabled feature
and the variables that would enable it; a variable that is set but malformed
(such as a bad `SHUTTER_ENCRYPTION_KEY` or a non-Postgres `DATABASE_URL`) fails
the boot instead.

Control parses its configuration once at boot, in
`apps/go/internal/control/env.go`, from the one environment lookup
`cmd/control` hands in; no package of the service asks the process for a
variable itself, and `test/go-module.test.ts` fails when one starts to. A
variable that is unset and one that is empty mean the same thing.

## Running the services

Every service has a `/healthz` endpoint and takes its port from `PORT`. The
Control and Executors are Go ([below](#the-go-services)). The Edge Worker runs
with:

```sh
pnpm --filter @shutter/edge dev
```

To exercise the Preview Job API end to end you need Postgres plus
`DATABASE_URL` and `SHUTTER_ENCRYPTION_KEY`. Run migrations first:

```sh
cd apps/go && go run ./cmd/control migrate
```

Create a Space, API token, and Capability Key in the Space Registry before you
submit a job — either through one-shot import
(`go run ./cmd/control import-spaces <input.json>` with `DATABASE_URL` and
`SHUTTER_ENCRYPTION_KEY` set; input format in
`docs/runbooks/foundation-phase-2.md`) or through the admin application (see
below). Mint Source Capabilities with `issueSourceCapability` from
`@shutter/protocol`. A capability's `locator` origin must be allowed by the
target Space record.

The registry operations are JSON under `/v1/admin` when `ADMIN_API_TOKEN` (at
least 32 characters) is set alongside `DATABASE_URL` and
`SHUTTER_ENCRYPTION_KEY`; the contract is in `docs/contracts/v1/admin-api.md`
and `@shutter/admin-api` has a typed client. Set `IMGPROXY_ALLOWED_SOURCES` on
Control to let the overview compare the deployed imgproxy guard with active
Space origins. From a shell:

```sh
curl -sS -H "Authorization: Bearer $ADMIN_API_TOKEN" \
  http://localhost:3000/v1/admin/overview
```

### The admin application

`apps/admin` is the operator interface, a TanStack Start app that calls
Control's `/v1/admin` routes from its server. It needs no database of its own.
For UI work, start a local Control and point the app at it:

```sh
docker compose -f apps/go/dev.compose.yaml up --build   # http://localhost:3200
cp apps/admin/.env.example apps/admin/.env               # matches the local Control's token
pnpm --filter @shutter/admin dev                         # http://localhost:3100
```

`apps/go/dev.compose.yaml` runs Postgres, the migrations, and Control with only
the admin API configured. Its Space Registry starts empty, so create a Space in
the app first, and it lasts until `docker compose -f apps/go/dev.compose.yaml
down`. The `shutter` CLI works against it too.

Sign in with the `ADMIN_BOOTSTRAP_TOKEN` from `.env`. The same app pointed at
a deployed Control (`CONTROL_BASE_URL=https://<control-domain>` and its real
`ADMIN_API_TOKEN`) works against production data; the session cookie is
Secure, which browsers accept on `localhost`.

### The `shutter` CLI

`apps/cli` is the same admin API from a terminal, meant for agents and scripts:
Spaces, resolvers, API tokens, Capability Keys, and the derived imgproxy
allowlist. It is the one part of the workspace that uses [Bun](https://bun.sh),
and only to run and compile; its code sticks to `node:` modules so it
typechecks and tests with everything else.

```sh
pnpm --filter @shutter/cli dev -- overview         # run from source
pnpm --filter @shutter/cli build:cli               # apps/cli/dist/shutter, a standalone binary
ln -s "$PWD/apps/cli/dist/shutter" ~/.local/bin/shutter
shutter auth login                                 # Control's URL and its ADMIN_API_TOKEN
```

Credentials resolve from `--url`/`--token`, then `SHUTTER_URL`/`SHUTTER_TOKEN`,
then `~/.config/shutter/credentials` (mode 0600). `skills/shutter/SKILL.md` is
the agent skill that goes with it.

The video Executor needs `ffmpeg` on `PATH`; the PDF Executor also needs
`poppler-utils`.

### The Go services

`apps/go` holds the services Railway runs at the origin: Control
([ADR 0036](./adr/0036-run-control-as-a-go-service.md)) and the two Executors
([ADR 0035](./adr/0035-run-always-on-go-executors-that-release-page-cache.md)).
It is one Go 1.27 module with two dependencies outside the standard library,
both Control's: `pgx`, the Postgres driver, and `goose`, which applies the
migrations. Each service reads the same variables and answers the same routes
as the Node service it replaced, which is why some of its comments say what
"the Node service" did
([ADR 0038](./adr/0038-remove-the-node-services.md)).

```sh
pnpm test:go                                    # the full check, in a container
docker build -f apps/go/control.Dockerfile .    # the images Railway builds
docker build -f apps/go/video.Dockerfile .
```

Control is one binary with five commands. Each reads its configuration from the
environment, and none prints a value it read:

| Command | What it does | Needs |
| --- | --- | --- |
| `control serve` | Runs the service. The default when no command is given. | Whatever the features in use need; see [Configuration](#configuration). |
| `control migrate` | Applies pending migrations and exits. Safe on every deploy. | `DATABASE_URL` |
| `control import-spaces <file>` | Imports a registry document into an empty migrated database. One-shot. | `DATABASE_URL`, `SHUTTER_ENCRYPTION_KEY` |
| `control check` | Reads every Space, Capability Key, and resolver credential the way the service would, writes nothing, and reports what it could not read. Exits non-zero on a failure. | `DATABASE_URL`, `SHUTTER_ENCRYPTION_KEY` |
| `control predeploy` | Runs `migrate`, then `check`. Railway runs it before each deploy, so a release that cannot read the registry does not replace the running one. Skips the check when `SHUTTER_ENCRYPTION_KEY` is unset. | `DATABASE_URL` |

With a local Go toolchain:

```sh
cd apps/go
set -a; source ../../.env; set +a
go run ./cmd/control migrate
go run ./cmd/control                 # serve, on PORT or 3000
go test ./...
```

Run that way, a test skips when what it needs is missing: one that needs ffmpeg
or poppler unless `SHUTTER_REQUIRE_MEDIA_TOOLS` is set, and one that needs
Postgres unless `SHUTTER_REQUIRE_DATABASE` is set. Give the database tests a
server they may create databases on with `SHUTTER_TEST_DATABASE_URL` (for
example `postgres://postgres:postgres@localhost:5432/postgres`); each test
creates its own database, migrates it, and drops it. `pnpm test:go` sets all
three, so nothing skips there. The object store test also runs against a real
S3-compatible store when `SHUTTER_TEST_S3_ENDPOINT`, `SHUTTER_TEST_S3_BUCKET`,
`SHUTTER_TEST_S3_ACCESS_KEY_ID`, and `SHUTTER_TEST_S3_SECRET_ACCESS_KEY` are
set.

The Go code is held to the TypeScript protocol by generated files, not by
review. `test/go-port.test.ts` computes the expected results with
`@shutter/testkit` and `@shutter/admin-api` and writes them to
`apps/go/internal/protocol/testdata`: `executor-port.json`,
`control-port.json`, and `admin-wire.json`. `pnpm test:node` fails when one is
stale; regenerate them and then make the Go tests pass:

```sh
UPDATE_EXECUTOR_PORT_FIXTURES=1 pnpm test:node
pnpm test:go
```

Two more files were recorded from the Node Control before it was removed, and
nothing regenerates them: `internal/parity/testdata/scenario.json`, the HTTP
conversation the Go Control must answer the same way, and
`internal/registry/testdata/node-vectors.json`, the envelopes, token hashes,
and rows the Go registry must read and write the same way. Leave both as they
are. A response the Go Control changes on purpose is named in
`deliberateDeviations` in `internal/app/parity_test.go`
([ADR 0038](./adr/0038-remove-the-node-services.md)).

The schema is the [goose](https://github.com/pressly/goose) migrations in
`apps/go/internal/database/migrations`, which the `control` binary embeds and
`control migrate` applies in order, recording each in `goose_db_version`
([ADR 0037](./adr/0037-own-the-schema-in-go-with-goose.md)). To change the
schema, add the next numbered file there:

```sql
-- 00002_add_example_column.sql
-- +goose Up
ALTER TABLE spaces ADD COLUMN example text;
```

Wrap a statement that contains semicolons, such as a function body, in
`-- +goose StatementBegin` and `-- +goose StatementEnd`. There are no down
migrations, so a mistake that has been deployed is fixed by the next file, not
by editing one. Every database test builds its database from these files.

The favicons in `apps/go/internal/control/assets` are copies of the ones in
`assets/`, because a Go module cannot embed a file outside itself.
`test/go-module.test.ts` fails when a copy differs from its source.

## Repository conventions

- **Edge runtime boundary.** `scripts/check-edge-boundary.mjs` fails the build
  if Worker code imports Node APIs. The Worker runs on Web standards only and
  must not enable `nodejs_compat`.
- **Reviewed infrastructure.** Normal configuration tests guard the R2
  lifecycle rule, the seeded and unseeded Railway graphs, the Worker's R2
  binding, the pinned imgproxy image, the imgproxy SSRF guards and resource
  bounds, the services' build, start, and pre-deploy commands, the variables
  Control is given against the ones it reads, the Go images, and
  `railpack.json`. The [self-hosting runbook](./runbooks/self-hosting.md)
  covers deployment values.
- **Railway builds.** Control and the Executors each build from a Dockerfile in
  `apps/go` and start the binary it installs; Control's pre-deploy command is
  the same binary with `predeploy`, which migrates and then checks that it can
  read the registry. The admin application is the one service
  Railway builds with Railpack, which reads the root `railpack.json`. Its pnpm
  version must equal `packageManager`: Railpack cannot read pnpm 12's lockfile,
  and without the pin a fresh service falls back to pnpm 9 and fails its
  install. `.node-version` names an exact release because, given a range such
  as `26`, Railpack installs the newest release that is at least 14 days old.
  The admin application starts its built entrypoint with `node` from the
  repository root, never `pnpm … start`, so Node is PID 1 and receives SIGTERM
  itself. The `start` scripts remain for local use. The reasoning and
  measurements are in
  [research/railpack-images.md](./research/railpack-images.md).
- **Versioned protocol.** URLs and capabilities carry an explicit `v1`, so
  incompatible drift fails closed rather than degrading. Cross-consumer
  behavior is pinned by fixtures in `@shutter/testkit`, including the ones
  generated for the Go Control and Executors.
- **Formatting and linting** are Biome (`pnpm format`) plus Oxlint running the
  local anti-slop plugin (`tools/oxlint/anti-slop/`, configured in
  `.oxlintrc.json`). The plugin rejects unparsed `unknown` inputs, `typeof`
  narrowing, undocumented type assertions, and conditional `{}` spreads: decode
  external values with a zod schema at the boundary, build optional properties
  in statements, and give any unavoidable assertion a `SAFETY:` comment stating
  the invariant.
