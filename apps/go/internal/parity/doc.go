// Package parity replays the recorded HTTP scenario that states, request by
// request, what it means for the Go Control to be the same service as the
// Node Control it replaced.
//
// The scenario (testdata/scenario.json) was recorded by running the real Node
// Control over real Postgres: a test sent every step of a script and wrote
// down the status, the headers, and the body bytes that came back. The Node
// Control and its recorder have since been removed (ADR 0038), so the file is
// fixed: nothing regenerates it and it is never edited. An answer this
// service changes on purpose is named in deliberateDeviations in
// internal/app/parity_test.go.
//
// A test builds the Go Control the way the file's config says, hands its
// handler to [Scenario.Replay], and every step whose answer differs is
// reported with the step's name and where the answer differs.
//
// # The file
//
// The file is one JSON object:
//
//	{ "format": 1, "config": { ... }, "steps": [ ... ] }
//
// config holds everything both implementations must be built with:
//
//   - startsAt: the instant the scenario clock starts at.
//   - host: the Host header every request carries.
//   - ignoredResponseHeaders: response headers no step compares (framing
//     and the wall-clock Date). Every other header is compared.
//   - apps: the Control instances the scenario talks to, by name, each with
//     the environment it is configured from. "full" has every feature
//     configured; "bare" has only its tokens, so every feature answers as
//     unconfigured. A step names the app it is sent to.
//   - databaseVariable and databasePlaceholder: the environment variable
//     that holds the database URL, and the placeholder the file carries in
//     its place. The replaying test supplies a freshly migrated, empty
//     database ([Config.Environment] puts its URL in).
//   - stubs: in words, what stands in for the services Control would call.
//     The Go harness must do the same: Executor wakes are answered as idle
//     without a network call, requests to Cloudflare and the Edge fail to
//     connect, no recovery sweep or retry timer runs, and one clock is set
//     to each step's instant. The Media Store and imgproxy are not stubbed;
//     the environment points them at a closed loopback port, so they refuse
//     the connection on both sides.
//   - captures: captures applied to every step, before the step's own.
//
// A step is one request and the answer the Node Control gave:
//
//	{
//	  "name": "admin: issue an API token",
//	  "app": "full",
//	  "at": "2026-08-15T12:03:27.000Z",
//	  "mint": [ ... ],
//	  "request": { "method": "POST", "target": "/v1/...", "headers": [["name", "value"]], "body": "...", "bodyPadding": 0 },
//	  "response": { "status": 201, "headers": { "content-type": "application/json" }, "body": { "encoding": "json", "text": "..." } },
//	  "captures": [ ... ]
//	}
//
// The clock is set to at before the step is sent. Steps are a second or more
// apart, so no two writes share an instant.
//
// # The request
//
// A request is sent on its own connection, byte for byte: the request line
// with target exactly as written, the Host header, "connection: close", the
// step's headers in order, and, when body is not null, a content-length and
// the body. bodyPadding appends that many spaces to the body, which is how a
// request over a size limit is written without a large file.
//
// target, header values, and body are templates: {{name}} is replaced by the
// variable of that name before the request is sent. A variable is bound by a
// capture in an earlier step or by a mint in this one, so the replay sends
// the token its own Control issued, not the one the recording saw.
//
// # Minting
//
// mint issues Source Capabilities before the step is sent, each bound to a
// variable:
//
//	{ "variable": "clipCapability", "keyId": "k1", "key": "{{key1}}", "claims": { "space_id": "...", ... }, "tamper": true }
//
// key is a template for the base64url key material, normally a variable an
// earlier step captured from the answer that issued the key. claims uses the
// capability's own field names. tamper replaces the first character of the
// issued capability's ciphertext segment ("A", or "B" when it already is
// "A"), which leaves a well-formed envelope that fails authentication.
//
// # The response
//
// status must match. headers lists every header the answer carried, apart
// from the ignored ones, with names in lower case: each must be present with
// that value, and no other header may be present, so the absence of a header
// is checked as well as its value. A header that appears more than once is
// compared as its values joined with ", ".
//
// body is null for an empty body. Otherwise encoding says how text is read:
//
//   - "json": the body is JSON, compared as text, byte for byte, after the
//     step's captures are applied. Key order, escaping, and number
//     formatting are all part of the comparison.
//   - "text": any other UTF-8 body, compared byte for byte.
//   - "base64": a binary body, compared byte for byte after decoding.
//
// # Captures
//
// A capture names a value that differs from run to run (a request ID, an
// issued token, a processing token) and gives it a variable:
//
//	{ "from": "header", "name": "x-request-id", "variable": "requestId", "pattern": "^...$", "local": true }
//	{ "from": "body", "pointer": "/apiToken/displayPrefix", "variable": "tokenPrefix", "pattern": "^...$" }
//
// A body capture points at one string or number of a JSON body with a JSON
// pointer (RFC 6901). The first time a variable is captured, the value the
// replay saw is checked against pattern, when there is one, and bound. Every
// later capture of the same variable must see exactly the bound value: a
// token's display prefix is the same wherever it is listed. A local capture
// binds its variable for that step only.
//
// The recorded header value or body text carries {{name}} where the captured
// value stood (with its quotes, for a string). Before comparing, the replay
// writes the same placeholder over the captured value in its own answer, so
// everything around the volatile value is still compared exactly.
package parity
