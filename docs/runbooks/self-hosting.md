# Self-host Shutter

The committed Railway file (`.railway/railway.ts`) describes the service
topology and reads account-specific names, regions, and domains from the
environment. The committed Wrangler file (`apps/edge/wrangler.jsonc`) is the
Worker as deployed: name, custom domain, and R2 binding. A fork edits that file
for its own account like any other Worker project.

## Requirements

- A public fork or repository that Railway can build.
- A Railway account and workspace.
- A Cloudflare zone for the Control and Edge custom domains, and an R2 bucket
  with the lifecycle rule in `infra/cloudflare/r2-lifecycle.json`.
- Wrangler and Railway CLI sessions for the target accounts.
- Node 26, pnpm 12, and a running container runtime for `pnpm test:go`.

Run `pnpm check` and `pnpm test:go` before deployment.

## Railway

Copy `.railway/deployment.example.env` to `.railway/deployment.env` (Git
ignores it) and fill in the public values: project name, repository, region,
Control and Edge domains, the R2 bucket, endpoint, and region, the Cloudflare
zone, and the imgproxy source allowlist. The parser rejects unknown or
malformed values, and the file never holds a secret.

Plan whenever an input changes, read every resource, domain, region, variable,
and deletion, and apply only after that review:

```sh
set -a; source .railway/deployment.env; set +a
pnpm deployment:plan
pnpm deployment:apply
```

Credentials (`SHUTTER_ENCRYPTION_KEY`, `ADMIN_API_TOKEN`, the admin
application's `ADMIN_BOOTSTRAP_TOKEN`, `ORIGIN_AUTH_TOKEN`, `EDGE_CONFIG_TOKEN`, the executor tokens, imgproxy
key/salt/secret, S3 keys, the Cloudflare purge token, and OTLP settings) are set
directly on the Railway services and never enter this repository. The S3 keys
belong on Control and the two Executors only. imgproxy reads every source over
HTTPS, so it holds none, and a plan deletes any S3 variable left on it. Once they
exist, set `SHUTTER_SECRETS_SEEDED=true` in the input so later plans
`preserve()` them instead of proposing their removal, and record the Postgres
volume name as `SHUTTER_JOBS_VOLUME_NAME` after the first apply so the plan
keeps declaring it.

`.railway/railway.ts` caps Control, the admin application, imgproxy, and both
Executors at 2 vCPU and 2 GB each, so a runaway container cannot use the plan's
maximum. `postgres()` has no option for a cap. One can be set on the Postgres
service in Railway (Settings, Resource Limits), and later applies leave it
alone, but it has two costs: it takes effect only when the database next
deploys, which restarts it, and Railway treats a hand-edited deploy setting as
a change to its database template, which takes the database out of
[Railway's support scope](https://docs.railway.com/databases#database-support-scope).

The admin application builds with Railpack from the root `railpack.json` and
prunes devDependencies from its image (`RAILPACK_PRUNE_DEPS`). imgproxy runs four
workers and jemalloc and gets 50 seconds to
finish in-flight renders when it redeploys. That is longer than its 45-second
request timeout. `MALLOC_CONF` makes jemalloc return freed pages to the kernel
at once, so an idle imgproxy rests near its floor instead of holding its last
burst. If Railway's imgproxy memory graph rises toward the cap under
real traffic, raise the cap or lower the workers in `.railway/railway.ts`
rather than removing either bound.

Control and the two Executors are Go, built from the Dockerfiles in `apps/go`
(ADRs [0036](../adr/0036-run-control-as-a-go-service.md) and
[0035](../adr/0035-run-always-on-go-executors-that-release-page-cache.md)).
The three share a module, so a change under `apps/go` rebuilds all of them.
[Control](#control) below covers its commands. Railway keeps each Executor
running; neither sleeps. An Executor's memory graph should rise by about 200 MB
while it works and fall under 20 MB within half a minute of the queue emptying.
After a deploy that changes them, submit one video and one PDF job and confirm
each reaches `ready`.

## Control

Control is one static binary, `control`, in an image built from the repository
root:

```sh
docker build -f apps/go/control.Dockerfile -t shutter-control .
```

Railway runs `/usr/local/bin/control predeploy` before each deploy and
`/usr/local/bin/control serve` as the service. `predeploy` is `migrate`
followed by `check`, both described below, and Railway treats a failure of
either as a failed deploy: the release that is running keeps serving. Anywhere
else, run the same two commands in that order with the same variables.
`migrate` needs only `DATABASE_URL`, applies the pending goose migrations the
binary embeds, each in its own transaction, and does nothing on a current
database. It prints one line for each migration it applied. `predeploy` skips the
check when `SHUTTER_ENCRYPTION_KEY` is unset, because that release does not
read the registry. To deploy past a failed check on purpose, set the pre-deploy
command to `control migrate` for that deploy.

A database the Node Control's Drizzle migrations built cannot be migrated by
this binary: the baseline fails on the tables that already exist and nothing
changes. Deploy commit `0ae68f0` to it once first. That release adopts such a
database by recording the baseline as applied and dropping the `drizzle`
schema ([ADR 0037](../adr/0037-own-the-schema-in-go-with-goose.md)).

The service
answers `/healthz` as soon as it listens; a feature whose variables are missing
answers 401 or 503 on its own routes, and one `control.service.features` event
at startup names each disabled feature and the variables that would enable it.

Two more commands use the image with `DATABASE_URL` and
`SHUTTER_ENCRYPTION_KEY` set, and neither prints a secret:

```sh
control import-spaces ./private-space-import.json    # one-shot, into an empty migrated database
control check                                        # read-only
```

`import-spaces` takes the document described in
[foundation-phase-2.md](./foundation-phase-2.md#registry-cutover), which must
be readable inside the container. `check` reads every Space, opens every
Capability Key and resolver credential, and prints counts and one line for each
thing it could not read: a Space ID and a reason, never a value. It writes
nothing and exits non-zero if anything failed.

The first deploy that replaces the Node Control runs `check` as part of
`predeploy`, against the production database and with the service's own
variables. The Go URL parser accepts a strict subset of what the Node service
accepted (ADR 0036), so a stored origin or endpoint that depended on the
difference would stop loading; the check finds it and fails the deploy while
the old service is still the one answering. Fix what it reports through the
admin application, then deploy again. To run `check` by hand, a one-off
container of the built image is enough wherever the database is reachable with
Control's `DATABASE_URL` and `SHUTTER_ENCRYPTION_KEY`: name the binary and the
command, as in `docker run --rm --env-file <file> shutter-control control
check`. Keep both values out of shell history and out of this repository.

Merge the change that moves a service's Dockerfile and apply the Railway
configuration together, merge first. Railway builds from the default branch,
so applying first points a service at a file that is not there yet. Between the
merge and the apply, a service still watches its old paths: the merge that
renamed `apps/executor-go` to `apps/go` triggers one build for each Executor,
which fails on the missing Dockerfile and leaves the running deployment in
place. Those failed builds are expected and the apply replaces them.

## Edge

Edit `apps/edge/wrangler.jsonc` for your account: `name`, the `routes` custom
domain, and the `MEDIA_STORE` bucket. `MEDIA_STORE` and the Railway input
`SHUTTER_R2_BUCKET` (Control's `S3_BUCKET`) must name the same bucket: the
Worker writes optimized objects there and Control's Source Purge deletes them
from there. Set the three required secrets with
`wrangler secret put` (`ORIGIN_BASE_URL` is Control's public HTTPS origin), then
deploy the Worker only after Control reports healthy:

```sh
curl --fail --silent --show-error https://CONTROL_DOMAIN/healthz
pnpm deploy:edge
curl --fail --silent --show-error https://EDGE_DOMAIN/healthz
```

The Worker and Control share the internal wire (`/internal/v2/optimize` and
`/internal/v2/resolve`), so a change to either side of that wire deploys both
in the same release, and the Worker goes first: an older Worker rejects a
snapshot with resolver kinds it does not know and calls internal routes this
Control no longer serves, whereas a newer Worker only answers 503 on cache
misses until Control follows. Keep the gap between the two deploys short (see
`docs/plans/11-api-v2.md`).

Cloudflare Workers Builds needs no build variables: its non-production command
is `pnpm --filter @shutter/edge deploy:preview` (`wrangler versions upload`)
and its production command is `pnpm --filter @shutter/edge deploy`.

## Registry and route acceptance

Open `https://ADMIN_DOMAIN` and sign in. Create one public Space and one private
Space. Give each Space an API token and Capability Key. Use distinct test
sources whose origins are in the configured imgproxy allowlist.

For the public Space, request a valid public resolver, located-source, or
Master Preview URL. Confirm a successful response and then confirm a repeated
request uses an Edge or R2 hit. For the private Space, mint a short-lived Source
Capability and request the private source or Master Preview route. Confirm:

- the valid capability returns the expected bytes with `Cache-Control:
  private, no-store`;
- a changed, expired, or wrong-Space capability returns no bytes;
- a request without the Control origin token cannot read the private origin;
- a public request cannot use the private Space identifier; and
- the admin Edge status shows a recent successful refresh.

Use a disposable Source ID to test purge twice. Confirm both calls succeed and
that a later invalid capability cannot recover bytes from Edge or R2; the full
procedure, including the second-region check that proves the zone purge cleared
every data center, is
[Source Purge verification](./v1-launch-verification.md#source-purge-verification). Keep all
URLs, tokens, locators, account identifiers, and captured evidence in the
private operational record, not in this repository.

## Rollback

Keep the previous Worker version and previous application delivery path until
the observation period ends. Roll back Edge alone only when the release did not
change the internal optimize wire; when it did, roll Control and the Worker back
together, in the same order they were deployed, because an old Worker sends a
query the new Control rejects and vice versa. Do not weaken capability checks.
Do not delete Postgres data or R2 objects while they are needed for diagnosis.

Control rolls back to an earlier Go release only as far as the schema allows.
There are no down migrations, and an older release starts against a newer
schema without complaint, so roll back only across migrations the older
release can run with. Otherwise fix a bad release with a new one. The last
release from before goose cannot be redeployed at all: its migration step
fails and the running release keeps serving.

There is no Node Control to roll back to. It was removed from the repository
([ADR 0038](../adr/0038-remove-the-node-services.md)), and a release old enough
to have it cannot use a database goose migrates
([ADR 0037](../adr/0037-own-the-schema-in-go-with-goose.md)).
