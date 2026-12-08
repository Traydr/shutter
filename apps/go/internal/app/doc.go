// Package app assembles Control: it turns the environment into the runtime
// (which features are on, and every dependency they need), registers the routes
// on one router, and runs the process around them.
//
// # Seams
//
// Build takes the parsed environment and a Dependencies value, and opens no
// connection: the pool, the Media Store client, and the imgproxy pool all
// connect on first use, so a test can build a runtime from a literal
// environment and inspect what would have been wired.
//
// Everything that reaches outside the process is replaceable through
// Dependencies, so a test or a parity replay builds the whole service
// in-process:
//
//   - Pool: an existing pool (dbtest.New) used instead of opening DATABASE_URL.
//     The environment still decides whether the database-backed features are
//     on, so it must name DATABASE_URL and SHUTTER_ENCRYPTION_KEY; the runtime
//     does not close a pool it was given.
//   - Now and Random: the clock every timestamp comes from and the source of
//     tokens, keys, and nonces. ProcessingTokens fixes the claim tokens.
//   - Logger: where events go; a recording logger in tests.
//   - WakeRequest: how an Executor is woken.
//   - ImgproxyFetch: how imgproxy is reached.
//   - HTTP and CloudflareAPI: the client and the API origin of a Source Purge.
//   - StoreHTTP: the client the Media Store is listed and emptied through.
//   - Presign, ProbeLocation, AddressLookup: the resolver service's signer and
//     the resolver test's network access.
//
// The result is a Runtime: Handler is the HTTP surface, StartRecovery starts
// the background sweep and returns its stop, and Close waits for background
// writes and releases what the runtime opened.
//
//	runtime, err := app.Build(env, app.Dependencies{
//		Logger: logger,
//		Now:    clock.Fixed(instant),
//		Pool:   dbtest.New(t),
//	})
//	defer runtime.Close()
//	runtime.Handler().ServeHTTP(recorder, request)
//
// Serve is the process: environment, logger, runtime, listener, signals, and
// the ordered shutdown.
package app
