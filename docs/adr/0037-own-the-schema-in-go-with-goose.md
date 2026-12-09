# Own the schema in Go with goose migrations

Shutter Control's schema is the SQL migrations in
`apps/go/internal/database/migrations`. The `control` binary embeds them and
applies them with [goose](https://github.com/pressly/goose), which records each
in `goose_db_version`. This amends ADR 0036, which kept the Drizzle migrations
of `apps/control` as the source, copied them into the Go module, and recorded
them in Drizzle's table so that the Node Control could take the database back.
That rollback is given up, and with it the Node services become legacy: kept in
the workspace, not deployed, not maintained in step with the Go ones.

## Why

ADR 0036 paid for a rollback to Node with a hand-written runner that imitated
Drizzle's bookkeeping, a byte-for-byte copy of every migration, a test to keep
the copy equal, and a rule that no schema change could be one only Go
understood. A new migration started in the Node toolchain and was copied
across. The Go Control has since served production and reads the registry in
full before every deploy, and Shutter has one operator, so nobody will make
that rollback. What remained was the cost.

A migration library replaces the runner instead of a second hand-written one
because ordering, recording, locking, and partial failure are the parts worth
not owning. Three were compared by what each adds to a static build beside
`pgx`:

| Library | Modules it adds | Notes |
| --- | --- | --- |
| goose v3.30 | 3 | Plain SQL files from an `embed.FS`, one advisory lock option, runs over `database/sql` with the `pgx` adapter |
| golang-migrate v4.20 | 2 | Marks the database "dirty" after a failed migration, to be cleared by hand |
| tern v2.4 | 12 | Brings a template engine and its dependencies |

goose is the choice. It needs no second driver, a migration is one SQL file,
and it can record a version by running a Go function instead of a file, which
is what the cutover below uses. It adds about 0.7 MB to the Control binary
(11.9 MB to 12.6 MB) and nothing to the Executors, which do not link it.

## The cutover

`00001_baseline.sql` is the schema the six Drizzle migrations produced, written
as one file. The data steps inside those six, such as turning UploadThing
resolvers into templates, are not carried: every database has been through
them.

A database that Drizzle migrated already has everything the baseline creates,
so the release that introduced goose (commit `0ae68f0`) adopted it instead of
building it. When `drizzle.__drizzle_migrations` existed, its `migrate` checked
that the table held exactly the six migrations, recorded the baseline as
applied, and dropped the `drizzle` schema, all in one transaction. It refused
any other Drizzle record, which on Railway fails the pre-deploy command and
leaves the running release serving. A test built a database from the six
Drizzle files, adopted it, and compared it with a newly built one: columns in
order, constraints, indexes, triggers, functions, sequences, and seeded rows
had to be identical.

The adoption existed for that one release. Production went through it, and the
code, its test, and the Drizzle files it was tested against were then deleted,
which leaves goose and plain SQL. A database still on Drizzle's record has to
be deployed with that release once before any later one.

## Consequences

- A schema change is a new numbered SQL file in the Go module. No Node step and
  no copy.
- There are no down migrations. goose lets an older release start against a
  newer schema: it finds nothing to apply and its pre-deploy command passes. So
  a migration must leave the release before it able to run, or the rollback of
  that release is lost and the fix is a new release.
- The Node Control cannot run against a database the Go Control migrates, and
  the last release before this one cannot be redeployed over an adopted
  database. Both fail on their own migration step before they serve.
- `apps/control`, `apps/executor-video`, `apps/executor-pdf`, and
  `packages/executor-runtime` are legacy. `apps/control` keeps its Drizzle
  schema, frozen at the baseline, to run its own tests, and it stays in the
  gate because those tests generate the fixtures and the recorded scenario the
  Go tests read. It is removed when those have another home, which ADR 0038
  did.
- The recorded HTTP scenario stays as the Node Control answered it. A response
  the Go Control changes on purpose is named in `deliberateDeviations` in
  `apps/go/internal/app/parity_test.go` and tested in Go. ADR 0036 required
  the change in both services and a new recording.
- The module has two dependencies outside the standard library: `pgx` and
  `goose`.

## Alternatives considered

**Keep the Drizzle-compatible runner.** It worked and was 145 lines. It kept
the copy, the equality test, the Node step for every schema change, and a
promise about a rollback that will not happen.

**Run the cutover by hand against production.** One SQL session could have
created goose's table and dropped Drizzle's. It would have been unreviewed,
untested, and unrepeatable for any other database, where the adoption in the
binary was covered by a test and failed closed.

**Keep the six Drizzle files as goose migrations 1 to 6.** It preserves
history that no database needs to replay and carries Drizzle's statement
markers and three data migrations forward for good. One baseline is what a new
database actually needs.
