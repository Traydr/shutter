package registry

import (
	"bytes"
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"shutter/internal/clock"
	"shutter/internal/protocol"
	"shutter/internal/schema"
)

// The Postgres adapter's own behaviour, ported from
// apps/control/src/spaces/postgres-registry.test.ts.

var publicPolicy = protocol.SpacePolicy{
	ID:                   "example-public",
	RouteClass:           protocol.RoutePublic,
	Qualities:            []int{30, 50, 75},
	DefaultQuality:       75,
	AllowedSourceOrigins: []protocol.SourceOriginRule{rule("https://sources.example.com", "/media")},
	Resolvers: []protocol.Resolver{
		template("media", "https://sources.example.com/media/{key}", protocol.Placeholder{Name: "key"}),
	},
}

var privatePolicy = protocol.SpacePolicy{
	ID:                   "example-private",
	RouteClass:           protocol.RoutePrivate,
	Qualities:            []int{30, 75, 80},
	DefaultQuality:       75,
	AllowedSourceOrigins: []protocol.SourceOriginRule{rule("https://private.example.com", "")},
}

const suppliedToken = "test_api_token_abcdefghijklmnopqrstuvwxyz0123456789"

func bucketedPolicy(resolvers ...protocol.Resolver) protocol.SpacePolicy {
	policy := publicPolicy
	policy.AllowedSourceOrigins = append(append([]protocol.SourceOriginRule{}, publicPolicy.AllowedSourceOrigins...),
		rule("https://objects.example.test", "/example-bucket"))
	policy.Resolvers = append(append([]protocol.Resolver{}, publicPolicy.Resolvers...), resolvers...)

	return policy
}

func TestPostgresStoresPolicyThroughImmutableIdentitiesAndIncrementsOneGenerationPerWrite(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	if created := must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, publicPolicy, nil)); created.Generation != 1 {
		t.Fatalf("created at generation %d", created.Generation)
	}

	moved := []protocol.Resolver{template("media", "https://new-sources.example.com/{key}", protocol.Placeholder{Name: "key"})}
	edited := must[Mutation[SpaceRecord]](t)(test.registry.EditSpace(ctx, publicPolicy.ID, PolicyUpdate{
		Qualities:            []int{50, 75},
		DefaultQuality:       50,
		AllowedSourceOrigins: []protocol.SourceOriginRule{rule("https://new-sources.example.com", "")},
		Resolvers:            &moved,
	}))
	if edited.Generation != 2 || !edited.Value.UpdatedAt.Equal(fixedNow) {
		t.Fatalf("edited %+v", edited.Generation)
	}
	expected := publicPolicy
	expected.Qualities = []int{50, 75}
	expected.DefaultQuality = 50
	expected.AllowedSourceOrigins = []protocol.SourceOriginRule{rule("https://new-sources.example.com", "")}
	expected.Resolvers = moved
	expectSame(t, must[*protocol.SpacePolicy](t)(test.registry.ActiveSpacePolicy(ctx, publicPolicy.ID)), expected)

	// A policy edit that names no resolvers keeps the stored list, so a save from a
	// stale page cannot undo a resolver another operator added meanwhile.
	kept := must[Mutation[SpaceRecord]](t)(test.registry.EditSpace(ctx, publicPolicy.ID, PolicyUpdate{
		Qualities:            []int{75},
		DefaultQuality:       75,
		AllowedSourceOrigins: []protocol.SourceOriginRule{rule("https://new-sources.example.com", "")},
	}))
	if kept.Generation != 3 {
		t.Fatalf("second edit at generation %d", kept.Generation)
	}
	expectSame(t, must[*protocol.SpacePolicy](t)(test.registry.ActiveSpacePolicy(ctx, publicPolicy.ID)).Resolvers, moved)

	decommissioned := must[Mutation[SpaceRecord]](t)(test.registry.DecommissionSpace(ctx, publicPolicy.ID))
	if decommissioned.Generation != 4 || decommissioned.Value.Status != StatusDecommissioned || !decommissioned.Value.DecommissionedAt.Equal(fixedNow) {
		t.Fatalf("decommissioned %+v", decommissioned.Value)
	}
	if policy := must[*protocol.SpacePolicy](t)(test.registry.ActiveSpacePolicy(ctx, publicPolicy.ID)); policy != nil {
		t.Fatal("a decommissioned Space still has an active policy")
	}
	_, err := test.registry.CreateSpace(ctx, publicPolicy, nil)
	expectCode(t, err, CodeConflict)

	err = test.exec(`delete from spaces where space_id = $1`, publicPolicy.ID)
	if err == nil || !strings.Contains(err.Error(), "must be decommissioned") {
		t.Fatalf("deleting a Space row: %v", err)
	}
}

func TestPostgresEnforcesUniqueConstraintsAndForeignKeys(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, publicPolicy, nil))

	var recordID int64
	if err := test.pool.QueryRow(ctx, `select id from spaces where space_id = $1`, publicPolicy.ID).Scan(&recordID); err != nil {
		t.Fatal(err)
	}

	expectSQLState(t, test.exec(
		`insert into space_source_origins (space_id, origin, path_prefix) values ($1, $2, $3)`,
		recordID, "https://sources.example.com", "/media"), "23505")
	expectSQLState(t, test.exec(
		`insert into space_resolvers (space_id, resolver_id, resolver_type, config)
         values ($1, 'media', 'template', '{}'::jsonb)`, recordID), "23505")
	expectSQLState(t, test.exec(
		`insert into space_resolvers (space_id, resolver_id, resolver_type, config)
         values ($1, 'bucket', 's3', '{}'::jsonb)`, recordID), "23514")
	expectSQLState(t, test.exec(
		`insert into space_resolvers (space_id, resolver_id, resolver_type, config)
         values ($1, 'legacy', 'uploadthing', '{}'::jsonb)`, recordID), "23514")
	expectSQLState(t, test.exec(
		`insert into space_source_origins (space_id, origin, path_prefix)
         values (2147483647, 'https://sources.example.com', '/')`), "23503")
}

func TestPostgresKeepsAnUnreadableCredentialFromBlockingTheRestOfTheSpace(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	one, two := bucket("one", "one/{key}"), bucket("two", "two/{key}")
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, bucketedPolicy(one, two), []ResolverCredentialInput{
		credential("one", "AKIA1", "first"), credential("two", "AKIA2", "second"),
	}))
	if err := test.exec(
		`update space_resolvers set sealed_credential = 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA'
       where resolver_id = 'one'`); err != nil {
		t.Fatal(err)
	}

	if _, err := test.registry.ResolverCredential(ctx, publicPolicy.ID, "one"); err == nil {
		t.Fatal("a broken envelope opened")
	}
	// The read that carries the credential beside its policy reports it instead of failing.
	read := must[*ResolverRead](t)(test.registry.ActiveResolverRead(ctx, publicPolicy.ID, "one"))
	if read.Credential.Outcome != CredentialUnreadable {
		t.Fatalf("a broken envelope read as %v", read.Credential.Outcome)
	}
	second := must[*ResolverCredential](t)(test.registry.ResolverCredential(ctx, publicPolicy.ID, "two"))
	if *second != (ResolverCredential{AccessKeyID: "AKIA2", SecretAccessKey: "second"}) {
		t.Fatal("the readable credential did not open")
	}

	// Editing an unrelated resolver, replacing the broken credential, and removing
	// the broken resolver all work without opening the broken envelope.
	moved := bucket("two", "moved/{key}")
	must[Mutation[SpaceRecord]](t)(test.registry.EditResolver(ctx, publicPolicy.ID, ResolverChange{ResolverID: "two", Resolver: &moved}))
	repaired := credential("one", "AKIA3", "repaired")
	must[Mutation[SpaceRecord]](t)(test.registry.EditResolver(ctx, publicPolicy.ID, ResolverChange{ResolverID: "one", Resolver: &one, Credential: &repaired}))
	first := must[*ResolverCredential](t)(test.registry.ResolverCredential(ctx, publicPolicy.ID, "one"))
	if *first != (ResolverCredential{AccessKeyID: "AKIA3", SecretAccessKey: "repaired"}) {
		t.Fatal("the replaced credential did not open")
	}

	must[Mutation[SpaceRecord]](t)(test.registry.EditResolver(ctx, publicPolicy.ID, ResolverChange{ResolverID: "one"}))
	summaries := must[[]ResolverCredentialSummary](t)(test.registry.ListResolverCredentials(ctx, publicPolicy.ID))
	if len(summaries) != 1 || summaries[0].ResolverID != "two" || summaries[0].AccessKeyID != "AKIA2" {
		t.Fatalf("credentials after removal: %+v", summaries)
	}
}

func TestPostgresRejectsPublicIdentifierAndRouteClassChangesInDirectSQL(t *testing.T) {
	test := newHarness(t)
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(context.Background(), publicPolicy, nil))

	err := test.exec(`update spaces set space_id = 'replacement' where space_id = $1`, publicPolicy.ID)
	if err == nil || !strings.Contains(err.Error(), "public identifier is immutable") {
		t.Fatalf("renaming a Space: %v", err)
	}
	err = test.exec(`update spaces set route_class = 'private' where space_id = $1`, publicPolicy.ID)
	if err == nil || !strings.Contains(err.Error(), "route class is immutable") {
		t.Fatalf("changing a route class: %v", err)
	}
}

func TestPostgresStoresASourceResolverOnAPrivateSpace(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, privatePolicy, nil))
	media := template("media", "https://private.example.com/{key}", protocol.Placeholder{Name: "key"})
	must[Mutation[SpaceRecord]](t)(test.registry.EditResolver(ctx, privatePolicy.ID, ResolverChange{ResolverID: "media", Resolver: &media, Create: true}))

	policy := must[*protocol.SpacePolicy](t)(test.registry.ActiveSpacePolicy(ctx, privatePolicy.ID))
	if policy.RouteClass != protocol.RoutePrivate || len(policy.Resolvers) != 1 || policy.Resolvers[0].ID != "media" {
		t.Fatalf("private Space policy %s", encode(t, policy))
	}
}

func TestPostgresIssuesVerifiesAndRevokesAGloballyUniqueHashedAPIToken(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, publicPolicy, nil))
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, privatePolicy, nil))

	token := suppliedToken
	issued := must[Mutation[IssuedAPIToken]](t)(test.registry.IssueAPIToken(ctx, publicPolicy.ID, "  application ", &token))
	if issued.Generation != 3 || issued.Value.Token != token || issued.Value.Label != "application" || issued.Value.DisplayPrefix != "supplied-token" {
		t.Fatalf("issued %+v", issued.Value.APITokenSummary)
	}

	var storedHash string
	if err := test.pool.QueryRow(ctx, `select token_hash from space_api_tokens`).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(storedHash, token) || storedHash != APITokenHash(token) || len(storedHash) != 64 {
		t.Fatalf("stored hash %q", storedHash)
	}

	if !must[bool](t)(test.registry.VerifyAPIToken(ctx, publicPolicy.ID, token)) {
		t.Fatal("the token did not verify on its Space")
	}
	if must[bool](t)(test.registry.VerifyAPIToken(ctx, privatePolicy.ID, token)) {
		t.Fatal("the token verified on another Space")
	}
	_, err := test.registry.IssueAPIToken(ctx, privatePolicy.ID, "duplicate", &token)
	expectCode(t, err, CodeConflict)

	revoked := must[Mutation[APITokenSummary]](t)(test.registry.RevokeAPIToken(ctx, publicPolicy.ID, issued.Value.ID))
	if revoked.Generation != 4 {
		t.Fatalf("revoked at generation %d", revoked.Generation)
	}
	if must[bool](t)(test.registry.VerifyAPIToken(ctx, publicPolicy.ID, token)) {
		t.Fatal("a revoked token verified")
	}

	tokens := must[[]APITokenSummary](t)(test.registry.ListAPITokens(ctx, publicPolicy.ID))
	if len(tokens) != 1 || tokens[0].ID != issued.Value.ID || tokens[0].Label != "application" || !tokens[0].CreatedAt.Equal(fixedNow) || tokens[0].RevokedAt == nil || !tokens[0].RevokedAt.Equal(fixedNow) {
		t.Fatalf("listed tokens %+v", tokens)
	}
}

func TestPostgresSealsAcceptedCapabilityKeysAndReturnsOneAtomicActiveSnapshot(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, publicPolicy, nil))
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, privatePolicy, nil))

	key := randomKey(t)
	accepted := must[Mutation[IssuedCapabilityKey]](t)(test.registry.AddCapabilityKey(ctx, privatePolicy.ID, "key-1", key))
	if accepted.Generation != 3 || accepted.Value.KeyID != "key-1" || accepted.Value.Key != protocol.EncodeBase64URL(key) || !accepted.Value.AcceptedAt.Equal(fixedNow) {
		t.Fatalf("accepted %+v", accepted.Value.CapabilityKeySummary)
	}
	var sealedKey string
	if err := test.pool.QueryRow(ctx, `select sealed_key from space_capability_keys`).Scan(&sealedKey); err != nil {
		t.Fatal(err)
	}
	if sealedKey == protocol.EncodeBase64URL(key) {
		t.Fatal("the Capability Key is stored unsealed")
	}

	snapshot := must[*EdgeSnapshot](t)(test.registry.LoadEdgeSnapshot(ctx))
	if snapshot.Generation != 3 || !snapshot.RegistryUpdatedAt.Equal(fixedNow) {
		t.Fatalf("snapshot at generation %d, updated %v", snapshot.Generation, snapshot.RegistryUpdatedAt)
	}
	expectSame(t, snapshot.Spaces, []protocol.SpacePolicy{publicPolicy, privatePolicy})
	if stored, found := snapshot.CapabilityKeys[privatePolicy.ID].Lookup("key-1"); !found || !bytes.Equal(stored, key) {
		t.Fatal("the snapshot does not carry the accepted key")
	}
	if keys, present := snapshot.CapabilityKeys[publicPolicy.ID]; !present || len(keys) != 0 {
		t.Fatal("a Space without keys has no empty entry in the snapshot")
	}

	disabled := must[Mutation[CapabilityKeySummary]](t)(test.registry.DisableCapabilityKey(ctx, privatePolicy.ID, "key-1"))
	if disabled.Generation != 4 {
		t.Fatalf("disabled at generation %d", disabled.Generation)
	}
	if keys := must[*EdgeSnapshot](t)(test.registry.LoadEdgeSnapshot(ctx)).CapabilityKeys[privatePolicy.ID]; len(keys) != 0 {
		t.Fatal("the snapshot still carries a disabled key")
	}
}

func TestPostgresFailsCapabilityKeyReadsAndWritesWhenEncryptionIsNotConfigured(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()
	unconfigured := test.open(Options{Clock: clock.Fixed(fixedNow)})

	must[Mutation[SpaceRecord]](t)(unconfigured.CreateSpace(ctx, privatePolicy, nil))
	token := must[Mutation[IssuedAPIToken]](t)(unconfigured.IssueAPIToken(ctx, privatePolicy.ID, "application", nil))

	_, err := unconfigured.LoadEdgeSnapshot(ctx)
	expectCode(t, err, CodeUnavailable)
	if err.Error() != "Capability Key encryption is not configured" {
		t.Fatalf("message %q", err.Error())
	}
	_, err = unconfigured.AddCapabilityKey(ctx, privatePolicy.ID, "key-1", nil)
	expectCode(t, err, CodeUnavailable)
	_, err = unconfigured.SpaceAuthorization(ctx, privatePolicy.ID)
	expectCode(t, err, CodeUnavailable)

	request := SpaceRequest{SpaceID: privatePolicy.ID, Token: token.Value.Token, HasToken: true}
	_, _, err = unconfigured.AuthorizeSpaceRequestWithKeys(ctx, request)
	expectCode(t, err, CodeUnavailable)

	// A request that verifies no Source Capability never needs the encryption key.
	access, grant, err := unconfigured.AuthorizeSpaceRequest(ctx, request)
	if err != nil || access != AccessAuthorized {
		t.Fatalf("authorize without encryption: %v %v", access, err)
	}
	expectSame(t, grant.Policy, privatePolicy)
	expectSame(t, must[*protocol.SpacePolicy](t)(unconfigured.ActiveSpacePolicy(ctx, privatePolicy.ID)), privatePolicy)
	expectSame(t, must[*SpaceRecord](t)(unconfigured.Space(ctx, privatePolicy.ID)).Policy, privatePolicy)

	// An s3 credential cannot be sealed either, and the refused create leaves nothing behind.
	_, err = unconfigured.CreateSpace(ctx, bucketedPolicy(bucket("bucket", "{key}")), []ResolverCredentialInput{credential("bucket", "AKIA", "secret")})
	expectCode(t, err, CodeUnavailable)
	if record := must[*SpaceRecord](t)(unconfigured.Space(ctx, publicPolicy.ID)); record != nil {
		t.Fatal("a refused create left a Space")
	}
}

func TestPostgresExcludesAnUndecryptableCapabilityKeyInsteadOfFailingTheSpace(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	type report struct {
		scope KeyReadScope
		count int
	}
	var mutex sync.Mutex
	reported := []report{}
	tolerant := test.open(Options{
		EncryptionKey: test.key,
		Clock:         clock.Fixed(fixedNow),
		OnUndecryptableKeys: func(scope KeyReadScope, count int) {
			mutex.Lock()
			defer mutex.Unlock()
			reported = append(reported, report{scope, count})
		},
	})

	must[Mutation[SpaceRecord]](t)(tolerant.CreateSpace(ctx, privatePolicy, nil))
	token := must[Mutation[IssuedAPIToken]](t)(tolerant.IssueAPIToken(ctx, privatePolicy.ID, "application", nil))
	must[Mutation[IssuedCapabilityKey]](t)(tolerant.AddCapabilityKey(ctx, privatePolicy.ID, "key-1", nil))
	must[Mutation[IssuedCapabilityKey]](t)(tolerant.AddCapabilityKey(ctx, privatePolicy.ID, "key-2", nil))
	if err := test.exec(`update space_capability_keys set sealed_key = 'AAAA' where key_id = 'key-1'`); err != nil {
		t.Fatal(err)
	}

	_, authorized, err := tolerant.AuthorizeSpaceRequestWithKeys(ctx, SpaceRequest{SpaceID: privatePolicy.ID, Token: token.Value.Token, HasToken: true})
	if err != nil || !reflect.DeepEqual(keyIDs(authorized.CapabilityKeys), []string{"key-2"}) {
		t.Fatalf("authorized keys: %v", err)
	}
	claim := must[*Authorization](t)(tolerant.SpaceAuthorization(ctx, privatePolicy.ID))
	if !reflect.DeepEqual(keyIDs(claim.CapabilityKeys), []string{"key-2"}) {
		t.Fatalf("claim keys %v", keyIDs(claim.CapabilityKeys))
	}
	snapshot := must[*EdgeSnapshot](t)(tolerant.LoadEdgeSnapshot(ctx))
	if !reflect.DeepEqual(keyIDs(snapshot.CapabilityKeys[privatePolicy.ID]), []string{"key-2"}) {
		t.Fatalf("snapshot keys %v", keyIDs(snapshot.CapabilityKeys[privatePolicy.ID]))
	}

	want := []report{{ScopeSpaceAuthorization, 1}, {ScopeSpaceAuthorization, 1}, {ScopeEdgeSnapshot, 1}}
	if !reflect.DeepEqual(reported, want) {
		t.Fatalf("reported %+v", reported)
	}
}

func TestPostgresOpensNothingWithAnotherEncryptionKey(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, bucketedPolicy(bucket("bucket", "{key}")), []ResolverCredentialInput{credential("bucket", "AKIA", "secret")}))
	must[Mutation[IssuedCapabilityKey]](t)(test.registry.AddCapabilityKey(ctx, publicPolicy.ID, "key-1", nil))

	rekeyed := test.open(Options{EncryptionKey: randomKey(t), Clock: clock.Fixed(fixedNow)})
	if keys := must[*Authorization](t)(rekeyed.SpaceAuthorization(ctx, publicPolicy.ID)).CapabilityKeys; len(keys) != 0 {
		t.Fatal("another encryption key opened a Capability Key")
	}
	if _, err := rekeyed.ResolverCredential(ctx, publicPolicy.ID, "bucket"); err == nil {
		t.Fatal("another encryption key opened a resolver credential")
	}
}

func TestPostgresAnswersEachRegistryReadWithOneStatementAndNoTransaction(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()
	registry := test.registry

	must[Mutation[SpaceRecord]](t)(registry.CreateSpace(ctx, bucketedPolicy(bucket("bucket", "{key}")), []ResolverCredentialInput{credential("bucket", "AKIA", "secret")}))
	token := must[Mutation[IssuedAPIToken]](t)(registry.IssueAPIToken(ctx, publicPolicy.ID, "application", nil))
	must[Mutation[IssuedCapabilityKey]](t)(registry.AddCapabilityKey(ctx, publicPolicy.ID, "key-1", nil))
	request := SpaceRequest{SpaceID: publicPolicy.ID, Token: token.Value.Token, HasToken: true}

	// Record the token's use now, so the reads below have no usage write to make.
	if _, _, err := registry.AuthorizeSpaceRequest(ctx, request); err != nil {
		t.Fatal(err)
	}
	registry.Wait()
	if tokens := must[[]APITokenSummary](t)(registry.ListAPITokens(ctx, publicPolicy.ID)); tokens[0].LastUsedAt == nil || !tokens[0].LastUsedAt.Equal(fixedNow) {
		t.Fatalf("last use %v", tokens[0].LastUsedAt)
	}

	reads := map[string]func() error{
		"Space":             func() error { _, err := registry.Space(ctx, publicPolicy.ID); return err },
		"ActiveSpacePolicy": func() error { _, err := registry.ActiveSpacePolicy(ctx, publicPolicy.ID); return err },
		"ActiveResolverRead": func() error {
			_, err := registry.ActiveResolverRead(ctx, publicPolicy.ID, "bucket")

			return err
		},
		"ResolverCredential": func() error {
			_, err := registry.ResolverCredential(ctx, publicPolicy.ID, "bucket")

			return err
		},
		"SpaceAuthorization":    func() error { _, err := registry.SpaceAuthorization(ctx, publicPolicy.ID); return err },
		"AuthorizeSpaceRequest": func() error { _, _, err := registry.AuthorizeSpaceRequest(ctx, request); return err },
		"AuthorizeSpaceRequestWithKeys": func() error {
			_, _, err := registry.AuthorizeSpaceRequestWithKeys(ctx, request)

			return err
		},
		"VerifyAPIToken": func() error {
			_, err := registry.VerifyAPIToken(ctx, publicPolicy.ID, token.Value.Token)

			return err
		},
		"Generation":              func() error { _, err := registry.Generation(ctx); return err },
		"ListSpaces":              func() error { _, err := registry.ListSpaces(ctx); return err },
		"ListAPITokens":           func() error { _, err := registry.ListAPITokens(ctx, publicPolicy.ID); return err },
		"ListCapabilityKeys":      func() error { _, err := registry.ListCapabilityKeys(ctx, publicPolicy.ID); return err },
		"ListResolverCredentials": func() error { _, err := registry.ListResolverCredentials(ctx, publicPolicy.ID); return err },
	}
	for name, read := range reads {
		test.queries.reset()
		if err := read(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		registry.Wait()
		if sent := test.queries.sent(); len(sent) != 1 {
			t.Errorf("%s sent %d statements: %q", name, len(sent), sent)
		}
	}
}

func TestPostgresMemoizesTheEdgeSnapshotUntilTheRegistryGenerationMoves(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, privatePolicy, nil))
	must[Mutation[IssuedCapabilityKey]](t)(test.registry.AddCapabilityKey(ctx, privatePolicy.ID, "key-1", nil))

	test.queries.reset()
	first := must[*EdgeSnapshot](t)(test.registry.LoadEdgeSnapshot(ctx))
	if sent := test.queries.sent(); len(sent) != 2 {
		t.Fatalf("the first snapshot sent %d statements", len(sent))
	}

	test.queries.reset()
	second := must[*EdgeSnapshot](t)(test.registry.LoadEdgeSnapshot(ctx))
	// One generation read proves the memo current; nothing is rebuilt.
	if sent := test.queries.sent(); !reflect.DeepEqual(sent, []string{"select generation, updated_at from space_registry_metadata where id = 1"}) {
		t.Fatalf("a memoized snapshot sent %q", sent)
	}
	if second != first {
		t.Fatal("the memoized snapshot was rebuilt")
	}

	must[Mutation[IssuedCapabilityKey]](t)(test.registry.AddCapabilityKey(ctx, privatePolicy.ID, "key-2", nil))
	third := must[*EdgeSnapshot](t)(test.registry.LoadEdgeSnapshot(ctx))
	if third == first || third.Generation != 3 || !reflect.DeepEqual(keyIDs(third.CapabilityKeys[privatePolicy.ID]), []string{"key-1", "key-2"}) {
		t.Fatalf("the snapshot after a write: generation %d", third.Generation)
	}
}

func TestPostgresSharesOneSnapshotRebuildBetweenRequestsThatObservedTheSameGeneration(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, privatePolicy, nil))

	// Hold a rebuild open: the requests below observe the generation and then
	// wait for the leader, which cannot finish its read until the lock is released.
	state := test.registry.shared
	blocker := &snapshotBuild{generation: 1, done: make(chan struct{})}
	state.mutex.Lock()
	state.build = blocker
	state.mutex.Unlock()

	const waiters = 3
	results := make(chan *EdgeSnapshot, waiters)
	test.queries.reset()
	for range waiters {
		go func() {
			snapshot, err := test.registry.LoadEdgeSnapshot(ctx)
			if err != nil {
				t.Error(err)
			}
			results <- snapshot
		}()
	}

	// Each waiter has read the generation once it is parked on the build.
	eventually(t, func() bool { return len(test.queries.sent()) >= waiters })
	test.queries.reset()
	shared := &EdgeSnapshot{Generation: 1}
	blocker.snapshot = shared
	close(blocker.done)

	for range waiters {
		if snapshot := <-results; snapshot != shared {
			t.Fatal("a waiter did not receive the shared rebuild")
		}
	}
	if sent := test.queries.sent(); len(sent) != 0 {
		t.Fatalf("waiters sent %d statements of their own", len(sent))
	}
}

func TestPostgresRebuildsTheSnapshotOnceForConcurrentRequests(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, privatePolicy, nil))
	must[*EdgeSnapshot](t)(test.registry.LoadEdgeSnapshot(ctx))
	must[Mutation[IssuedCapabilityKey]](t)(test.registry.AddCapabilityKey(ctx, privatePolicy.ID, "key-1", nil))

	const requests = 8
	test.queries.reset()
	results := make(chan *EdgeSnapshot, requests)
	for range requests {
		go func() {
			snapshot, err := test.registry.LoadEdgeSnapshot(ctx)
			if err != nil {
				t.Error(err)
			}
			results <- snapshot
		}()
	}

	first := <-results
	for range requests - 1 {
		if snapshot := <-results; snapshot != first {
			t.Fatal("concurrent requests received different snapshots")
		}
	}
	if first.Generation != 2 {
		t.Fatalf("generation %d", first.Generation)
	}
	// Each request reads the generation; whichever arrives first rebuilds, and
	// the rest wait for it or find its memo.
	if sent := test.queries.sent(); len(sent) != requests+1 {
		t.Fatalf("%d requests sent %d statements", requests, len(sent))
	}
}

func TestPostgresRebuildsAMemoizedSnapshotForAnyGenerationChange(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, privatePolicy, nil))
	if snapshot := must[*EdgeSnapshot](t)(test.registry.LoadEdgeSnapshot(ctx)); snapshot.Generation != 1 {
		t.Fatalf("generation %d", snapshot.Generation)
	}

	// A restore from a backup can move the generation back with different contents.
	if err := test.exec(`update spaces set qualities = '{75}', default_quality = 75`); err != nil {
		t.Fatal(err)
	}
	if err := test.exec(`update space_registry_metadata set generation = 0 where id = 1`); err != nil {
		t.Fatal(err)
	}

	restored := must[*EdgeSnapshot](t)(test.registry.LoadEdgeSnapshot(ctx))
	expected := privatePolicy
	expected.Qualities = []int{75}
	if restored.Generation != 0 {
		t.Fatalf("restored generation %d", restored.Generation)
	}
	expectSame(t, restored.Spaces, []protocol.SpacePolicy{expected})
}

func TestPostgresDoesNotMemoizeInsideACallerOwnedTransaction(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, privatePolicy, nil))
	must[*EdgeSnapshot](t)(test.registry.LoadEdgeSnapshot(ctx))

	var inside *EdgeSnapshot
	err := test.registry.WithTransaction(ctx, func(transaction Transaction) error {
		if _, err := transaction.AddCapabilityKey(ctx, privatePolicy.ID, "key-1", nil); err != nil {
			return err
		}
		snapshot, err := transaction.LoadEdgeSnapshot(ctx)
		inside = snapshot

		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if inside.Generation != 2 || !reflect.DeepEqual(keyIDs(inside.CapabilityKeys[privatePolicy.ID]), []string{"key-1"}) {
		t.Fatalf("the snapshot inside the transaction: generation %d", inside.Generation)
	}
	if outside := must[*EdgeSnapshot](t)(test.registry.LoadEdgeSnapshot(ctx)); outside.Generation != 2 {
		t.Fatalf("the snapshot after the transaction: generation %d", outside.Generation)
	}
}

func TestPostgresRewritesAnAPITokensLastUseAtMostOnceAMinute(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	now := fixedNow
	var mutex sync.Mutex
	setClock := func(instant time.Time) {
		mutex.Lock()
		defer mutex.Unlock()
		now = instant
	}
	timed := test.open(Options{EncryptionKey: test.key, Clock: func() time.Time {
		mutex.Lock()
		defer mutex.Unlock()

		return now
	}})

	must[Mutation[SpaceRecord]](t)(timed.CreateSpace(ctx, privatePolicy, nil))
	token := must[Mutation[IssuedAPIToken]](t)(timed.IssueAPIToken(ctx, privatePolicy.ID, "application", nil))
	request := SpaceRequest{SpaceID: privatePolicy.ID, Token: token.Value.Token, HasToken: true}
	lastUsedAt := func() *time.Time {
		timed.Wait()

		return must[[]APITokenSummary](t)(timed.ListAPITokens(ctx, privatePolicy.ID))[0].LastUsedAt
	}
	if used := lastUsedAt(); used != nil {
		t.Fatalf("an unused token was last used at %v", used)
	}

	if _, _, err := timed.AuthorizeSpaceRequest(ctx, request); err != nil {
		t.Fatal(err)
	}
	if used := lastUsedAt(); used == nil || !used.Equal(fixedNow) {
		t.Fatalf("last use %v", used)
	}

	setClock(fixedNow.Add(59 * time.Second))
	test.queries.reset()
	if _, _, err := timed.AuthorizeSpaceRequest(ctx, request); err != nil {
		t.Fatal(err)
	}
	if !must[bool](t)(timed.VerifyAPIToken(ctx, privatePolicy.ID, token.Value.Token)) {
		t.Fatal("the token did not verify")
	}
	timed.Wait()
	for _, statement := range test.queries.sent() {
		if strings.HasPrefix(statement, "update") {
			t.Fatalf("a usage write was sent inside the resolution: %q", statement)
		}
	}
	if used := lastUsedAt(); !used.Equal(fixedNow) {
		t.Fatalf("last use moved to %v", used)
	}

	setClock(fixedNow.Add(60 * time.Second))
	if _, _, err := timed.AuthorizeSpaceRequestWithKeys(ctx, request); err != nil {
		t.Fatal(err)
	}
	if used := lastUsedAt(); !used.Equal(fixedNow.Add(60 * time.Second)) {
		t.Fatalf("last use %v after the resolution passed", used)
	}
}

func TestPostgresReadsAPolicyWhoseConfigCarriesItsOwnIdentifierAndType(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, publicPolicy, nil))

	// The row's identifier and type win over anything a config document says.
	if err := test.exec(`update space_resolvers set config = config || '{"id": "other", "type": "s3"}'::jsonb`); err != nil {
		t.Fatal(err)
	}
	expectSame(t, must[*protocol.SpacePolicy](t)(test.registry.ActiveSpacePolicy(ctx, publicPolicy.ID)), publicPolicy)

	// A config the protocol refuses is refused on read, with the protocol's reason.
	if err := test.exec(`update space_resolvers set config = '{"url": "http://sources.example.com/{key}", "placeholders": {"key": {}}}'::jsonb`); err != nil {
		t.Fatal(err)
	}
	_, err := test.registry.ActiveSpacePolicy(ctx, publicPolicy.ID)
	if refusal, isPolicyError := err.(*protocol.PolicyError); !isPolicyError || refusal.Message != "resolvers[].url: a resolver template must start with https://" {
		t.Fatalf("a refused stored policy read as %v", err)
	}
}

func TestResolverConfigIsTheDocumentTheNodeControlStores(t *testing.T) {
	cases := map[string]protocol.Resolver{
		`{"url":"https://{region}.cdn.example.com/a&b/{file}","placeholders":{"region":{"allowed":["eu","us"]},"file":{}}}`: template(
			"cdn", "https://{region}.cdn.example.com/a&b/{file}",
			protocol.Placeholder{Name: "region", Allowed: []string{"eu", "us"}}, protocol.Placeholder{Name: "file"},
		),
		`{"endpoint":"https://objects.example.test","region":"auto","bucket":"example-bucket","pathStyle":true,"keyTemplate":"originals/{key}"}`: bucket("media", "originals/{key}"),
	}
	for want, resolver := range cases {
		got, err := resolverConfig(resolver)
		if err != nil || got != want {
			t.Fatalf("config %s (%v), want %s", got, err, want)
		}
		if _, err := schema.Decode([]byte(got)); err != nil {
			t.Fatalf("config %s is not JSON", got)
		}
	}

	_, err := resolverConfig(protocol.Resolver{ID: "ut", Type: protocol.ResolverUploadThing})
	expectCode(t, err, CodeInvalid)
}
