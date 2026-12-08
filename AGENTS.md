# AGENTS.md

Shutter is a TypeScript pnpm workspace (Node 26, pnpm 12) with one Go module,
`apps/go`, beside it. The Edge Worker, the admin application, the CLI, and the
protocol package are TypeScript; Shutter Control and the Executors are Go.
Setup, commands, configuration, how to run each service, and the repository
conventions are in
**[docs/development.md](./docs/development.md)** — read that first. The domain
vocabulary is in [CONTEXT.md](./CONTEXT.md); the architecture and its decision
records are in [docs/architecture.md](./docs/architecture.md) and
[docs/adr/](./docs/adr/).

## Before you finish

Run `pnpm check` (`lint` + `typecheck` + `test` + `build`). It needs a running
container runtime for the TypeScript Control tests; see docs/development.md.

`apps/go` is outside the workspace and outside `pnpm check`. After changing it,
run `pnpm test:go`, which needs only the container runtime: the test image
carries Go, the media tools, and its own Postgres. A change to a protocol
package, to `apps/control`, or to `assets/` can make the Go module stale, so run
both gates when you touch either side of that line.

`apps/control` is the Node Control the Go one replaced. It is not deployed. It
still owns the Drizzle schema and migrations and generates fixtures the Go
tests read, so its tests stay in the gate.

## Invariants worth restating

These are enforced by lint rules or tests, so breaking them fails the build
rather than showing up in review.

- The edge Worker runs on Web standards only. No Node imports, no
  `nodejs_compat` (`scripts/check-edge-boundary.mjs`).
- Reviewed infrastructure in `.railway/railway.ts`, `apps/edge/wrangler.jsonc`,
  and the R2 lifecycle rule is guarded by normal configuration tests. Railway
  values come from the ignored deployment input or `preserve()`; the Worker
  config is committed as deployed. Credentials are never committed.
- Control reads configuration only through `apps/go/internal/control/env.go`
  (the Node Control through `apps/control/src/env/server.ts`). No other Go
  package of the service reads the process environment.
- Protocol changes are fixture changes. Cross-consumer behavior is pinned in
  `@shutter/testkit`, and URLs and capabilities carry an explicit `v1`. The
  TypeScript protocol is the source of truth for the Go services: the files
  under `apps/go/**/testdata` are generated from it, never edited by hand.
  Regenerate them with `UPDATE_EXECUTOR_PORT_FIXTURES=1 pnpm test:node`, then
  make `pnpm test:go` pass.
- The Go Control answers a recorded HTTP scenario exactly as the Node Control
  did: same statuses, headers, and bodies. A deliberate change to a response is
  made in both and re-recorded, not patched in the recording.
- The Go module carries copies of `apps/control/drizzle` (migrations) and of
  the favicons in `assets/`. Change the source and copy it;
  `test/go-module.test.ts` says which side is stale.
- Both Controls run against the same database. Do not add a migration, a
  column meaning, or a sealed-envelope change that only one of them
  understands.
- Logging is allowlisted and redacted. Never add raw paths, queries, headers,
  bodies, locators, capabilities, Source IDs, or error messages to an event.

## Environment-specific notes

If a sandbox ships an older Node than `.node-version` requires, `vite` and
`@cloudflare/vite-plugin` fail with `does not provide an export named
'registerHooks'`. Put a Node that satisfies `>=26.0.0 <27` on `PATH` first.

Where the Docker daemon is not auto-started, start it before `pnpm test:node`
and make the socket usable by the test process, for example:

```sh
sudo dockerd >/tmp/dockerd.log 2>&1 &   # wait until `docker info` succeeds
sudo chmod 666 /var/run/docker.sock
```
