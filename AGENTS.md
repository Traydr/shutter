# AGENTS.md

Setup, commands, configuration, how to run each service, and the repository conventions are in
**[docs/development.md](./docs/development.md)**; read that first. The domain vocabulary is in
[CONTEXT.md](./CONTEXT.md); the architecture and its decision records are in
[docs/architecture.md](./docs/architecture.md) and [docs/adr/](./docs/adr/).

## Before you finish

No CI runs these on a push or pull request, so run them locally before a change merges:

- `pnpm check` for the TypeScript workspace.
- `pnpm test:go` for `apps/go`, which `pnpm check` does not cover. It needs only a container
  runtime.

A change to a protocol package, to `packages/admin-api`, or to `assets/` can make the Go module
stale, so run both when you touch either side of that line.

## Rules a failing test won't explain

- The TypeScript protocol is the source of truth for the Go services. Never hand-edit
  `apps/go/internal/protocol/testdata`; regenerate it with
  `UPDATE_EXECUTOR_PORT_FIXTURES=1 pnpm test:node`, then make `pnpm test:go` pass.
- Never edit `apps/go/internal/parity/testdata/scenario.json` or
  `apps/go/internal/registry/testdata/node-vectors.json`. They were recorded from the removed Node
  Control and nothing can regenerate them. A deliberate change to a response goes in
  `deliberateDeviations` in `apps/go/internal/app/parity_test.go` with its reason, and gets a Go
  test of its own.
- Never edit a goose migration that has been deployed; add the next numbered file.
- Logging is allowlisted and redacted ([docs/runbooks/logging.md](./docs/runbooks/logging.md)).
  Never add raw paths, queries, headers, bodies, locators, capabilities, Source IDs, or error
  messages to an event.
- Railway values come from the ignored deployment input or `preserve()`. Credentials are never
  committed; this repository is public.
