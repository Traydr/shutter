# Run always-on Go Executors that release their page cache

The video and PDF Executors are written in Go (`apps/go`), built as one
static binary per kind beside ffmpeg and poppler. They run all the time instead
of sleeping, and rest at 11 to 19 MB. They replaced the Node Executors in place:
the same two Railway services, with the same names, private endpoints, and
variables, now build from a Dockerfile and no longer sleep. They answer the same
wake route with the same role token and make the same claim, heartbeat,
complete, and fail calls, so ADR 0004 and ADR 0032 stand unchanged and Control
cannot tell the difference. The Node Executors remain in the workspace,
undeployed; reverting the two service definitions in `.railway/railway.ts`
restores them. ADR 0038 later removed them.

Sleeping was how an Executor avoided paying for idle memory, and it cost a cold
start on the first job of every drain: Railway answers a sleeping service with a
refused connection or a `502` until it has booted, which is what the wake
retries in ADR 0032 exist for. An Executor that stays up answers the first wake.
That only pays off if staying up is cheap, and a Node Executor is not cheap to
keep up: in production it held 38 to 50 MB at boot and 500 to 545 MB after its
first job, for as long as it stayed awake.

Almost none of that is the Node process. Locally, an Executor that had processed
one video sat at 199 MB, of which 182 MB was page cache and 15 MB was anonymous
memory. ffmpeg and poppler load a few hundred shared libraries; once the tool
exits, the kernel keeps those file pages and charges them to the container, and
nothing inside an idle container ever pushes them out. Railway bills them like
any other memory. The container cannot ask for them back the usual way, because
`drop_caches` and `memory.reclaim` are read-only there, but any process may
advise the kernel about a file it can open. `posix_fadvise(POSIX_FADV_DONTNEED)`
on the library files releases the pages no running process still maps.

The Go Executor does that itself. Fifteen seconds after it has last been busy,
and only if an invocation since the last release processed a job or failed, it
walks `/usr`, `/etc`, and `/var/cache`, advises `DONTNEED` on every regular
file, and returns its own freed heap to the kernel. The delay keeps a drain from
paying to reload the libraries between its jobs: Control wakes again as soon as
a reply says `processed`, so the timer only fires once the queue is empty. Measured on the
built images, against a private S3-compatible store and a TLS origin:

| | Video | PDF |
| --- | ---: | ---: |
| At boot, nothing claimed | 11 MB | |
| After three jobs | 195 MB (183 MB page cache) | 230 MB (220 MB page cache) |
| 25 s after the drain | 13 MB | 19 MB |
| 55 s after the drain | 17 MB | 17 MB |
| Peak during a 1080p capture or an A4 render | 281 MB | 264 MB |

Calling `posix_fadvise` from Node needs a native addon or a helper process, and
would still leave the Node runtime's own 40 to 50 MB. The port was small enough
to prefer: the Executors are a claim loop, an HTTP download, a Range proxy, and
two command lines. The Go module has no dependencies outside the standard
library, so there is no `go.sum` and nothing to audit or update but the
toolchain. That includes the Media Store client: it signs `PutObject` and a
conditional `DeleteObject` with SigV4 by hand, checked against the signature in
AWS's documentation and against RustFS. R2 is not available to the tests; the
first deploy is its check.

Three things differ from the Node Executors on purpose. The Go parser for Source
Locators, redirects, and origin rules accepts a strict subset of what the WHATWG
URL parser accepts, because Go's `net/url` and WHATWG disagree at the edges and
an Executor that reads a URL differently from Control is an allowlist bypass.
It refuses a locator with an empty userinfo, a scheme without `//`, an invalid
percent escape, a `|` in the path, or a host that needs IDNA, IPv6 brackets, or
IPv4 shorthand, and a redirect `Location` with a raw space, a non-ASCII byte, a
backslash, or three leading slashes; each fails the job as `source_missing`. An
allowed origin it cannot read is left out of the claim's rules rather than
failing the claim, so that origin allows nothing. Go may refuse what TypeScript
allows, never the reverse. It serves no favicon routes. And the `errorType` it
logs for a failed Control call is `TimeoutError` or `RequestError`, not a Node
error class name.

The protocol is pinned across the two languages by fixtures. `@shutter/testkit`
computes the expected fingerprints, normalized path prefixes, locator decisions,
parsed claims, and sanitized events with the TypeScript protocol functions and
writes them to `apps/go/internal/protocol/testdata/executor-port.json`,
which the Go tests read. A vitest test fails when that file is stale, so a
protocol change that reaches an Executor fails the TypeScript gate until the
fixtures are regenerated, and then fails the Go tests until the port follows.

The Go images are built from Dockerfiles rather than Railpack, without
recommended apt packages, and name what that drops and the Executors need:
`ca-certificates` in both, and `poppler-data` for CJK text in the PDF image.
