# Run Control as a Go service in the Executors' module

Shutter Control is written in Go. It lives in `apps/go`, the module that
already held the Executors (ADR 0035), as one more command: `cmd/control`
builds a static binary that serves (`control serve`), migrates
(`control migrate`), imports a registry document (`control import-spaces`), and
checks that it can read a registry before it is trusted with one
(`control check`, and `control predeploy` for both before a deploy). The Railway service keeps its name, private endpoint, domain,
health check, and variables; it builds from `apps/go/control.Dockerfile` instead
of Railpack and runs the binary instead of `node`. Every route, status, header,
and body of the Node Control is kept, so the Edge Worker, the admin application,
the Executors, and consuming applications are unchanged. ADRs 0021, 0022, 0027,
0032, and 0033 stand as written. ADR 0037 later moved the schema and its
migrations into the Go module and gave up the rollback to the Node Control
described below.

The Node Control stays in the workspace as `apps/control`, undeployed. It is
still the owner of three things the Go service consumes: the Drizzle schema and
the migrations `drizzle-kit` generates from it, the TypeScript routes that
record the HTTP scenario described below, and the in-memory development server
the admin application is built against (`dev:admin-api`). It can be deleted once
the Go service has run in production long enough that nobody would roll back to
it, and those three have somewhere else to live. ADR 0038 deleted it and says
where each went.

## Why

After ADR 0035 the origin ran two runtimes: Go for the Executors and Node for
Control. Control was the last service on Railway, apart from the admin
application, that carried a Node heap, a Railpack build, and a tree of npm
dependencies in its image. One runtime for the origin services means one
toolchain to update, one way to build an image, and one place where the
protocol's origin-side rules are implemented: the Go Executors already had the
Source Locator allowlist, the claim parser, and the event allowlist, and Control
now uses the same code rather than a second implementation of each.

The memory saving is small. A Go service rests well below a Node one (the
Executors boot at 11 MB where their Node predecessors booted at 38 to 50), but
Control does no media work, so there is no page cache to give back, and at
Railway's memory price the difference is about a dollar a month. The Go
Control rested at 8 MB in a local container after serving requests; its figure
in production has not been measured. The saving alone would not justify a port;
it is recorded here so nobody later takes the cost for the reason.

## The same database, in either direction

ADR 0037 supersedes this section.

Both implementations run against the same Postgres with no conversion step, and
that is a property the port keeps on purpose, because it makes a rollback a
change to one service definition:

- The migrations are the Drizzle migrations, copied byte for byte into
  `apps/go/internal/database/migrations`, and `control migrate` records them in
  `drizzle.__drizzle_migrations` with the hash and timestamp Drizzle's migrator
  writes. A database migrated by either is current for the other. A
  configuration test fails when the copy differs from `apps/control/drizzle`.
- Sealed Capability Keys and resolver credentials use the same envelope, so
  each side opens what the other sealed. API token hashes, display prefixes,
  and the advisory-lock key of a source are the same bytes.
- The SQL is the same statements in the same transactions, so the two never
  disagree about what a row means or which lock protects it.

## How the port is pinned

The TypeScript protocol package remains the source of truth. Nothing in Go is
trusted because it was read carefully; it is trusted because a file generated
by the TypeScript implementation says what the answer is.

- **Generated fixtures.** `@shutter/testkit` and two test files in
  `apps/control` compute vectors with the TypeScript code and write them into the Go module's
  `testdata` directories: policy, resolver, capability, Edge snapshot, job, and
  route parsing (`control-port.json`), the admin wire in both directions
  (`admin-wire.json`), and the registry's envelopes, token hashes, and import
  decisions (`node-vectors.json`). A stale file fails `pnpm test:node`; the Go
  tests assert every vector. This extends the Executor fixtures of ADR 0035.
- **A recorded HTTP scenario.** The Node Control is driven through a scripted
  sequence of requests against a real Postgres, and each response is recorded:
  status, the headers a client can rely on, and the body. The Go service
  replays the same requests against its own database and must answer the same,
  byte for byte. Values generated per run (tokens, key material, request IDs)
  are carried from the response that issued them into the requests that use
  them, and compared by where they appear rather than by value.
- **Ported tests against real Postgres.** The Go tests of the registry and the
  job ledger are the TypeScript suites translated case by case, and they run on
  Postgres 17 inside the test image, never on a fake.

What none of this reaches is the outside world. The Media Store client presigns
URLs that match the AWS SDK's byte for byte, but listing and deleting were only
run against a local server; the log export was checked against a captured
request, not OpenObserve; imgproxy and the Cloudflare purge API were stood in
for. The first deploy is the check for each, as it was for the Executors' R2
writes. `control check` exists for the one risk that can be measured ahead of
time: it reads every Space, opens every Capability Key and resolver credential,
and reports anything this implementation would refuse, without changing a row.
Railway's pre-deploy command is `control predeploy`, which migrates and then
runs that check, so the deploy that replaces the Node Control fails, and leaves
the Node Control serving, if the Go one cannot read the production registry.

## What differs on purpose

- **URL parsing is a strict subset of WHATWG's.** As in the Executors, Go
  refuses what it cannot be sure to read the way the Worker does: hosts that
  need IDNA, IPv6 literals, shorthand IPv4, credentials, invalid percent
  escapes. A locator, an origin rule, or a configured URL of that kind is
  refused where Node accepted it. Go may refuse what TypeScript allows, never
  the reverse. `control check` reports a stored policy this affects. An entry
  of `IMGPROXY_ALLOWED_SOURCES` of that kind, or one with a path outside
  ASCII, is left out of the deployment coverage report, which then lists the
  prefix it would have covered as uncovered.
- **A malformed percent escape in a request path answers 400.** Go's HTTP
  server rejects the request before routing; Node matched the path literally and
  answered 404.
- **JSON bodies outside the admin API are capped at 1 MiB** and answered as an
  invalid body past it. Node had no cap. The admin API keeps its 32 KiB limit
  and its 413. A v1 submission past the cap answers 400 `submission_invalid`,
  not the retryable 503 that route gives a body that is not JSON.
- **JSON nested more than 10,000 levels deep is not valid JSON here.** Go's
  decoder stops there; Node's did not. Each route answers it as it answers any
  body that is not JSON: the admin API with a 400 whose `detail` says so, and
  a v1 submission with the 503 that route gives a syntax error, where Node
  parsed the body and answered 400.
- **A resolver placeholder named `__proto__` is refused.** The TypeScript
  schema dropped the key and accepted the rest. A stored policy cannot contain
  one, because Node never wrote it.
- **A Source ID with an unpaired UTF-16 surrogate escape takes a different
  advisory lock in each implementation.** Both store the same row, with U+FFFD
  in its place, but Node hashes the escape and Go hashes U+FFFD, so a Node
  write and a Go Source Purge of that one Source do not exclude each other
  while both run. Node already gave two such IDs that store alike different
  locks. Every other Source ID locks identically.
- **An idle connection is closed after 6 seconds without a `Keep-Alive`
  header.** Node closed it at the same moment and advertised `timeout=5`.
- **A request still being served when the process is told to stop is given 12
  seconds from the signal**, then the process exits. Node stayed alive on its
  open connections until the platform killed it, 15 seconds after the signal
  on Railway.
- **`errorType` in an event is a Go type name** or one of a few fixed names
  (`TimeoutError`, `NetworkError`, `Panic`), not a JavaScript class name. The
  event names and every other field are unchanged, and the allowlist still
  admits nothing else.

## Consequences

- The module gains its first dependency outside the standard library, `pgx`,
  and with it a `go.sum`. ADR 0035's "nothing to audit but the toolchain" now
  reads "one driver". Everything else Control needs is written against the
  standard library, including SigV4 presigning and the OTLP/HTTP JSON log
  export, each small enough to pin with a known-answer test.
- Control and the Executors share a module, so a change under `apps/go`
  rebuilds all three services, and a protocol rule fixed there is fixed for all
  of them at once.
- A new migration is still generated in `apps/control` and then copied; the
  configuration test names the direction. The same holds for the two favicons
  Control serves, copied from `assets/`.
- `pnpm test:go` starts Postgres inside its image, because the Go tests need
  one. It still needs only a container runtime.
- Rolling back is reverting the Control service in `.railway/railway.ts` to the
  Railpack build and the `node` commands and applying it. No data step is
  involved in either direction.

## Alternatives considered

**Keep Control on Node.** It worked. It also kept the second runtime, the
Railpack build, and a second copy of every origin-side protocol rule.

**Share contracts through protobuf.** A schema language was considered for the
wire between the Worker, Control, the admin application, and the Executors. It
was rejected because the risk in Shutter's contracts is not in message shapes.
It is in the capability envelope, the URL grammar, the allowlist semantics, and
the order in which a request is refused, and none of those can be stated in a
`.proto` file. proto3's JSON mapping also works against strict validation:
unknown fields are accepted, absent fields take defaults, and 64-bit integers
become strings, where Shutter's parsers reject the first unknown or missing
field with a stated reason. The public API is JSON and would stay JSON. The
TypeScript schemas therefore remain the definition, and the generated fixtures
and the recorded scenario carry them across the language boundary as examples
that must hold. If a machine-readable description of the HTTP API is wanted
later, for client generation or documentation, OpenAPI is the fitting tool,
written from the same schemas.
