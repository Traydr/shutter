# Remove the Node services and freeze what they recorded

The Node Control, the two Node Executors, and the runtime package the Executors
shared are deleted from the repository: `apps/control`, `apps/executor-video`,
`apps/executor-pdf`, and `packages/executor-runtime`. The Go services in
`apps/go` are the only implementation of the origin. ADR 0037 had already made
the Node services legacy and said `apps/control` would go once what it still
provided had another home. This records where each of those things went.

## Why

Nothing ran the Node code. It was not deployed, and ADR 0037 had given up the
rollback to it. It stayed for three jobs: its tests generated the fixtures the
Go tests read, it recorded the HTTP scenario the Go Control replays, and it
served an in-memory admin API for work on the admin application. Carrying
those cost 28,000 lines, a Postgres container in `pnpm check`, and a second
implementation that every reader had to be told to ignore.

The Go services had been the production origin since ADRs 0035 and 0036. In
the day of traffic reviewed before the removal they answered without a server
error and completed every Preview Job they accepted.

## What moved

- **Protocol fixtures are still generated.** `control-port.json`,
  `executor-port.json`, and `admin-wire.json` depend only on
  `@shutter/protocol`, `@shutter/testkit`, and `@shutter/admin-api`, which
  between them the Worker, the client, the admin application, and the CLI
  still use. One test,
  `test/go-port.test.ts`, writes all three and fails when one is stale. The
  TypeScript protocol stays the source of truth for the Go services.
- **The recorded scenario and the registry vectors are frozen.**
  `internal/parity/testdata/scenario.json` and
  `internal/registry/testdata/node-vectors.json` were produced by the Node
  Control's own code, so nothing can produce them again. They stay as the
  record of how that service answered and what it wrote to Postgres. The Go
  tests still assert every step and every vector.
- **The admin application is developed against the Go Control.**
  `apps/go/dev.compose.yaml` starts Postgres, runs the migrations, and serves
  Control with only the admin API configured. It replaces the Node Control's
  `dev:admin-api` server.

## Consequences

- `pnpm check` needs no container runtime. Only `pnpm test:go` and the local
  Control do.
- A deliberate change to a recorded response is named in
  `deliberateDeviations` in `apps/go/internal/app/parity_test.go` and tested in
  Go, as ADR 0037 already required. A new route has no recording to be held
  to. Its Go tests are its whole specification, and its wire shapes belong in
  the generated fixtures when a TypeScript consumer reads them.
- A database the Node Control wrote must keep opening, so the frozen registry
  vectors stay in the Go tests for as long as such a database exists.
- The local Control starts with an empty Space Registry where the Node
  development server came seeded, and it needs Docker where that needed only
  Node.
- Comments in the Go module that say what "the Node service" did describe
  behaviour that was observed and kept. They stay, though the code they refer
  to is now found only in the history before this change.
- The imgproxy timeout test no longer compares the Go Control's two bounds
  with the Node Control's. It still holds them against imgproxy's own.

## Alternatives considered

**Keep `apps/control` as a fixture generator.** That is what ADR 0037 left in
place. It kept the scenario and the vectors reproducible, at the cost of
maintaining a service nobody runs so that it could keep describing itself. A
recording of a retired service does not need to be taken twice.

**Port the scenario recorder to drive the Go Control.** A recording the Go
Control makes of itself pins nothing. The value of the file is that another
implementation produced it.

**Write an in-memory registry in Go for admin work.** It would have kept the
development server free of Docker. It would also have been a second registry
implementation to hold to the contract, for a job the real one does with one
command.
