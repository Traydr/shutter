package registry

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"shutter/internal/protocol"
)

// The Space Registry contract, ported from apps/control/test/space-registry-contract.ts.

var contractPolicy = protocol.SpacePolicy{
	ID:                   "contract-private",
	RouteClass:           protocol.RoutePrivate,
	Qualities:            []int{50, 75},
	DefaultQuality:       75,
	AllowedSourceOrigins: []protocol.SourceOriginRule{rule("https://sources.example.com", "")},
}

var otherPolicy = protocol.SpacePolicy{
	ID:                   "contract-other",
	RouteClass:           protocol.RoutePublic,
	Qualities:            []int{75},
	DefaultQuality:       75,
	AllowedSourceOrigins: []protocol.SourceOriginRule{rule("https://other.example.com", "")},
}

func contractUpdate(policy protocol.SpacePolicy) PolicyUpdate {
	resolvers := policy.Resolvers
	if resolvers == nil {
		resolvers = []protocol.Resolver{}
	}

	return PolicyUpdate{
		Qualities:            policy.Qualities,
		DefaultQuality:       policy.DefaultQuality,
		AllowedSourceOrigins: policy.AllowedSourceOrigins,
		Resolvers:            &resolvers,
	}
}

func TestContractOwnsTheActiveSpaceLifecycleAndGeneration(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	created := must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, contractPolicy, nil))
	if created.Generation != 1 {
		t.Fatalf("created at generation %d", created.Generation)
	}
	if generation := must[Generation](t)(test.registry.Generation(ctx)); generation.Generation != 1 || !generation.UpdatedAt.Equal(fixedNow) {
		t.Fatalf("generation %+v", generation)
	}
	expectSame(t, must[*protocol.SpacePolicy](t)(test.registry.ActiveSpacePolicy(ctx, contractPolicy.ID)), contractPolicy)

	decommissioned := must[Mutation[SpaceRecord]](t)(test.registry.DecommissionSpace(ctx, contractPolicy.ID))
	if decommissioned.Generation != 2 || decommissioned.Value.Status != StatusDecommissioned {
		t.Fatalf("decommissioned %+v", decommissioned)
	}
	if policy := must[*protocol.SpacePolicy](t)(test.registry.ActiveSpacePolicy(ctx, contractPolicy.ID)); policy != nil {
		t.Fatal("a decommissioned Space still has an active policy")
	}
}

func TestContractIssuesAndRevokesAPITokens(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, contractPolicy, nil))

	issued := must[Mutation[IssuedAPIToken]](t)(test.registry.IssueAPIToken(ctx, contractPolicy.ID, "application", nil))
	if !strings.HasPrefix(issued.Value.Token, "shutter_api_") || len(issued.Value.Token) != len("shutter_api_")+43 {
		t.Fatalf("generated token has an unexpected shape (%d characters)", len(issued.Value.Token))
	}
	if issued.Value.DisplayPrefix != issued.Value.Token[:16] {
		t.Fatalf("display prefix %q", issued.Value.DisplayPrefix)
	}

	if must[bool](t)(test.registry.VerifyAPIToken(ctx, contractPolicy.ID, "short")) {
		t.Fatal("a malformed token verified")
	}
	if !must[bool](t)(test.registry.VerifyAPIToken(ctx, contractPolicy.ID, issued.Value.Token)) {
		t.Fatal("the issued token did not verify")
	}
	must[Mutation[APITokenSummary]](t)(test.registry.RevokeAPIToken(ctx, contractPolicy.ID, issued.Value.ID))
	if must[bool](t)(test.registry.VerifyAPIToken(ctx, contractPolicy.ID, issued.Value.Token)) {
		t.Fatal("a revoked token verified")
	}
}

func TestContractBumpsTheGenerationOncePerMutation(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	steps := []func() (int64, error){
		func() (int64, error) {
			mutation, err := test.registry.CreateSpace(ctx, contractPolicy, nil)

			return mutation.Generation, err
		},
		func() (int64, error) {
			update := contractUpdate(contractPolicy)
			update.DefaultQuality = 50
			mutation, err := test.registry.EditSpace(ctx, contractPolicy.ID, update)

			return mutation.Generation, err
		},
		func() (int64, error) {
			mutation, err := test.registry.IssueAPIToken(ctx, contractPolicy.ID, "application", nil)

			return mutation.Generation, err
		},
		func() (int64, error) {
			mutation, err := test.registry.RevokeAPIToken(ctx, contractPolicy.ID, 1)

			return mutation.Generation, err
		},
		func() (int64, error) {
			mutation, err := test.registry.AddCapabilityKey(ctx, contractPolicy.ID, "key-1", nil)

			return mutation.Generation, err
		},
		func() (int64, error) {
			mutation, err := test.registry.DisableCapabilityKey(ctx, contractPolicy.ID, "key-1")

			return mutation.Generation, err
		},
		func() (int64, error) {
			mutation, err := test.registry.DecommissionSpace(ctx, contractPolicy.ID)

			return mutation.Generation, err
		},
	}
	for index, step := range steps {
		generation, err := step()
		if err != nil || generation != int64(index+1) {
			t.Fatalf("mutation %d reached generation %d (%v)", index+1, generation, err)
		}
	}
}

func TestContractRoundTripsEveryPolicySpellingThroughItsCanonicalParse(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	spelled := protocol.SpacePolicy{
		ID:             "contract-round-trip",
		RouteClass:     protocol.RoutePublic,
		Qualities:      []int{40, 80},
		DefaultQuality: 80,
		AllowedSourceOrigins: []protocol.SourceOriginRule{
			rule("https://roots.example.com", "/"),
			rule("https://media.example.com", "/media/"),
		},
		Resolvers: []protocol.Resolver{
			template("roots", "https://roots.example.com/{key}", protocol.Placeholder{Name: "key"}),
		},
	}
	canonical := must[protocol.SpacePolicy](t)(spelled.Revalidate())
	expectSame(t, canonical.AllowedSourceOrigins, []protocol.SourceOriginRule{
		rule("https://roots.example.com", ""), rule("https://media.example.com", "/media"),
	})

	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, spelled, nil))
	expectSame(t, must[*protocol.SpacePolicy](t)(test.registry.ActiveSpacePolicy(ctx, spelled.ID)), canonical)
	records := must[[]SpaceRecord](t)(test.registry.ListSpaces(ctx))
	if len(records) != 1 {
		t.Fatalf("listed %d Spaces", len(records))
	}
	expectSame(t, records[0].Policy, canonical)

	update := contractUpdate(spelled)
	update.AllowedSourceOrigins = []protocol.SourceOriginRule{rule("https://roots.example.com", "//")}
	edited := must[Mutation[SpaceRecord]](t)(test.registry.EditSpace(ctx, spelled.ID, update))
	expectSame(t, edited.Value.Policy.AllowedSourceOrigins, []protocol.SourceOriginRule{rule("https://roots.example.com", "")})
	expectSame(t, must[*protocol.SpacePolicy](t)(test.registry.ActiveSpacePolicy(ctx, spelled.ID)), edited.Value.Policy)
}

func TestContractStoresResolverCredentialsBesideS3ResolversAndNeverInsidePolicy(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	media := bucket("media", "{key}")
	media.Bucket = "contract-bucket"
	policy := otherPolicy
	policy.ID = "contract-resolvers"
	policy.AllowedSourceOrigins = []protocol.SourceOriginRule{
		rule("https://other.example.com", ""),
		rule("https://objects.example.test", "/contract-bucket"),
	}
	policy.Resolvers = []protocol.Resolver{
		template("lw", "https://other.example.com/cdn/{token}", protocol.Placeholder{Name: "token"}),
		media,
	}
	supplied := credential("media", "AKIA1", "s3cr3t")

	_, err := test.registry.CreateSpace(ctx, policy, nil)
	expectCode(t, err, CodeInvalid)
	_, err = test.registry.CreateSpace(ctx, policy, []ResolverCredentialInput{credential("lw", "AKIA1", "s3cr3t")})
	expectCode(t, err, CodeInvalid)
	// Neither refusal left a Space or moved the generation.
	if generation := must[Generation](t)(test.registry.Generation(ctx)); generation.Generation != 0 {
		t.Fatalf("a refused create reached generation %d", generation.Generation)
	}

	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, policy, []ResolverCredentialInput{supplied}))
	expectSame(t, must[*protocol.SpacePolicy](t)(test.registry.ActiveSpacePolicy(ctx, policy.ID)), policy)

	snapshot := must[*EdgeSnapshot](t)(test.registry.LoadEdgeSnapshot(ctx))
	if written := encode(t, snapshot.Spaces); strings.Contains(written, "s3cr3t") || strings.Contains(written, "AKIA1") {
		t.Fatal("the Edge snapshot carries a resolver credential")
	}

	summaries := must[[]ResolverCredentialSummary](t)(test.registry.ListResolverCredentials(ctx, policy.ID))
	if len(summaries) != 1 || summaries[0].ResolverID != "media" || summaries[0].AccessKeyID != "AKIA1" || !summaries[0].UpdatedAt.Equal(fixedNow) {
		t.Fatalf("credential summaries %+v", summaries)
	}
	expectCredential := func(want *ResolverCredential) {
		t.Helper()
		got := must[*ResolverCredential](t)(test.registry.ResolverCredential(ctx, policy.ID, "media"))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("credential %+v, want %+v", got, want)
		}
	}
	expectCredential(&ResolverCredential{AccessKeyID: "AKIA1", SecretAccessKey: "s3cr3t"})
	if got := must[*ResolverCredential](t)(test.registry.ResolverCredential(ctx, policy.ID, "lw")); got != nil {
		t.Fatal("a template resolver has a credential")
	}

	// An edit that does not mention the credential keeps it.
	must[Mutation[SpaceRecord]](t)(test.registry.EditSpace(ctx, policy.ID, contractUpdate(policy)))
	expectCredential(&ResolverCredential{AccessKeyID: "AKIA1", SecretAccessKey: "s3cr3t"})

	// A supplied one replaces it; dropping the resolver drops the credential.
	replaced := contractUpdate(policy)
	replaced.ResolverCredentials = []ResolverCredentialInput{credential("media", "AKIA2", "next")}
	must[Mutation[SpaceRecord]](t)(test.registry.EditSpace(ctx, policy.ID, replaced))
	expectCredential(&ResolverCredential{AccessKeyID: "AKIA2", SecretAccessKey: "next"})

	withoutBucket := contractUpdate(policy)
	withoutBucket.Resolvers = &[]protocol.Resolver{policy.Resolvers[0]}
	must[Mutation[SpaceRecord]](t)(test.registry.EditSpace(ctx, policy.ID, withoutBucket))
	if summaries := must[[]ResolverCredentialSummary](t)(test.registry.ListResolverCredentials(ctx, policy.ID)); len(summaries) != 0 {
		t.Fatalf("a dropped resolver kept its credential: %+v", summaries)
	}

	_, err = test.registry.EditSpace(ctx, policy.ID, contractUpdate(policy))
	expectCode(t, err, CodeInvalid)
	_, err = test.registry.ListResolverCredentials(ctx, "missing-space")
	expectCode(t, err, CodeNotFound)
}

func TestContractEditsOneResolverAtATimeUnderTheIdentifierRules(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	policy := otherPolicy
	policy.ID = "contract-edit-resolver"
	policy.AllowedSourceOrigins = []protocol.SourceOriginRule{
		rule("https://other.example.com", ""),
		rule("https://objects.example.test", "/contract-bucket"),
	}
	lw := template("lw", "https://other.example.com/cdn/{token}", protocol.Placeholder{Name: "token"})
	media := bucket("media", "{key}")
	media.Bucket = "contract-bucket"

	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, policy, nil))
	added := must[Mutation[SpaceRecord]](t)(test.registry.EditResolver(ctx, policy.ID, ResolverChange{ResolverID: "lw", Resolver: &lw, Create: true}))
	if added.Generation != 2 {
		t.Fatalf("resolver added at generation %d", added.Generation)
	}
	expectSame(t, added.Value.Policy.Resolvers, []protocol.Resolver{lw})

	_, err := test.registry.EditResolver(ctx, policy.ID, ResolverChange{ResolverID: "lw", Resolver: &lw, Create: true})
	expectCode(t, err, CodeConflict)
	_, err = test.registry.EditResolver(ctx, policy.ID, ResolverChange{ResolverID: "media"})
	expectCode(t, err, CodeNotFound)
	_, err = test.registry.EditResolver(ctx, policy.ID, ResolverChange{ResolverID: "media", Resolver: &media, Create: true})
	expectCode(t, err, CodeInvalid)
	renamed := lw
	renamed.ID = "renamed"
	_, err = test.registry.EditResolver(ctx, policy.ID, ResolverChange{ResolverID: "lw", Resolver: &renamed})
	expectCode(t, err, CodeInvalid)

	supplied := credential("media", "AKIA1", "s")
	must[Mutation[SpaceRecord]](t)(test.registry.EditResolver(ctx, policy.ID, ResolverChange{
		ResolverID: "media", Resolver: &media, Credential: &supplied, Create: true,
	}))
	expectSame(t, must[*protocol.SpacePolicy](t)(test.registry.ActiveSpacePolicy(ctx, policy.ID)).Resolvers, []protocol.Resolver{lw, media})

	moved := media
	moved.KeyTemplate = "originals/{key}"
	must[Mutation[SpaceRecord]](t)(test.registry.EditResolver(ctx, policy.ID, ResolverChange{ResolverID: "media", Resolver: &moved}))
	kept := must[*ResolverCredential](t)(test.registry.ResolverCredential(ctx, policy.ID, "media"))
	if kept == nil || *kept != (ResolverCredential{AccessKeyID: "AKIA1", SecretAccessKey: "s"}) {
		t.Fatalf("the edited resolver lost its credential: %+v", kept)
	}

	must[Mutation[SpaceRecord]](t)(test.registry.EditResolver(ctx, policy.ID, ResolverChange{ResolverID: "lw"}))
	expectSame(t, must[*protocol.SpacePolicy](t)(test.registry.ActiveSpacePolicy(ctx, policy.ID)).Resolvers, []protocol.Resolver{moved})

	_, err = test.registry.EditResolver(ctx, "missing-space", ResolverChange{ResolverID: "lw", Resolver: &lw, Create: true})
	expectCode(t, err, CodeNotFound)
}

func TestContractRefusesToStoreTheRetiredUploadThingKind(t *testing.T) {
	test := newHarness(t)

	policy := otherPolicy
	policy.ID = "contract-retired"
	policy.Resolvers = []protocol.Resolver{{ID: "ut", Type: protocol.ResolverUploadThing, AllowedProjectIDs: []string{"p"}}}
	_, err := test.registry.CreateSpace(context.Background(), policy, nil)
	expectCode(t, err, CodeInvalid)
}

func TestContractReportsTheSameErrorCodeForEveryFailure(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()
	registry := test.registry

	_, err := registry.IssueAPIToken(ctx, "missing-space", "", nil)
	expectCode(t, err, CodeNotFound)
	_, err = registry.AddCapabilityKey(ctx, "missing-space", "key-1", nil)
	expectCode(t, err, CodeNotFound)
	_, err = registry.ListAPITokens(ctx, "missing-space")
	expectCode(t, err, CodeNotFound)
	_, err = registry.ListCapabilityKeys(ctx, "missing-space")
	expectCode(t, err, CodeNotFound)
	_, err = registry.DecommissionSpace(ctx, "missing-space")
	expectCode(t, err, CodeNotFound)

	must[Mutation[SpaceRecord]](t)(registry.CreateSpace(ctx, contractPolicy, nil))
	_, err = registry.CreateSpace(ctx, contractPolicy, nil)
	expectCode(t, err, CodeConflict)
	_, err = registry.IssueAPIToken(ctx, contractPolicy.ID, "", nil)
	expectCode(t, err, CodeInvalid)
	short := "short"
	_, err = registry.IssueAPIToken(ctx, contractPolicy.ID, "application", &short)
	expectCode(t, err, CodeInvalid)

	issued := must[Mutation[IssuedAPIToken]](t)(registry.IssueAPIToken(ctx, contractPolicy.ID, "application", nil))
	_, err = registry.IssueAPIToken(ctx, contractPolicy.ID, "duplicate", &issued.Value.Token)
	expectCode(t, err, CodeConflict)
	_, err = registry.RevokeAPIToken(ctx, contractPolicy.ID, 999)
	expectCode(t, err, CodeNotFound)
	_, err = registry.AddCapabilityKey(ctx, contractPolicy.ID, "not valid!", nil)
	expectCode(t, err, CodeInvalid)
	_, err = registry.AddCapabilityKey(ctx, contractPolicy.ID, "short-key", make([]byte, 31))
	expectCode(t, err, CodeInvalid)
	must[Mutation[IssuedCapabilityKey]](t)(registry.AddCapabilityKey(ctx, contractPolicy.ID, "key-1", nil))
	_, err = registry.AddCapabilityKey(ctx, contractPolicy.ID, "key-1", nil)
	expectCode(t, err, CodeConflict)
	_, err = registry.DisableCapabilityKey(ctx, contractPolicy.ID, "missing")
	expectCode(t, err, CodeNotFound)

	// Every refusal above rolled back: the generation counts the three writes that held.
	if generation := must[Generation](t)(registry.Generation(ctx)); generation.Generation != 3 {
		t.Fatalf("refused writes moved the generation to %d", generation.Generation)
	}

	must[Mutation[SpaceRecord]](t)(registry.DecommissionSpace(ctx, contractPolicy.ID))
	_, err = registry.EditSpace(ctx, contractPolicy.ID, contractUpdate(contractPolicy))
	expectCode(t, err, CodeNotFound)
	_, err = registry.IssueAPIToken(ctx, contractPolicy.ID, "application", nil)
	expectCode(t, err, CodeNotFound)
}

func TestContractRefusesAPolicyTheProtocolRefuses(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	invalid := contractPolicy
	invalid.DefaultQuality = 60
	_, err := test.registry.CreateSpace(ctx, invalid, nil)
	var refusal *protocol.PolicyError
	if !errors.As(err, &refusal) || refusal.Message != "defaultQuality must be one of the permitted qualities" {
		t.Fatalf("create returned %v", err)
	}

	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, contractPolicy, nil))
	update := contractUpdate(contractPolicy)
	update.AllowedSourceOrigins = nil
	_, err = test.registry.EditSpace(ctx, contractPolicy.ID, update)
	if !errors.As(err, &refusal) || refusal.Message != "allowedSourceOrigins must not be empty" {
		t.Fatalf("edit returned %v", err)
	}

	outside := template("elsewhere", "https://elsewhere.example.com/{key}", protocol.Placeholder{Name: "key"})
	_, err = test.registry.EditResolver(ctx, contractPolicy.ID, ResolverChange{ResolverID: "elsewhere", Resolver: &outside, Create: true})
	if !errors.As(err, &refusal) || refusal.Message != "resolver elsewhere can produce a location outside allowedSourceOrigins" {
		t.Fatalf("resolver edit returned %v", err)
	}
	if generation := must[Generation](t)(test.registry.Generation(ctx)); generation.Generation != 1 {
		t.Fatalf("refused edits moved the generation to %d", generation.Generation)
	}
}

func TestContractKeepsTheCredentialKillSwitchesOnADecommissionedSpace(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, contractPolicy, nil))
	token := must[Mutation[IssuedAPIToken]](t)(test.registry.IssueAPIToken(ctx, contractPolicy.ID, "application", nil))
	must[Mutation[IssuedCapabilityKey]](t)(test.registry.AddCapabilityKey(ctx, contractPolicy.ID, "key-1", nil))
	must[Mutation[SpaceRecord]](t)(test.registry.DecommissionSpace(ctx, contractPolicy.ID))

	revoked := must[Mutation[APITokenSummary]](t)(test.registry.RevokeAPIToken(ctx, contractPolicy.ID, token.Value.ID))
	if revoked.Value.RevokedAt == nil || !revoked.Value.RevokedAt.Equal(fixedNow) {
		t.Fatalf("revoked at %v", revoked.Value.RevokedAt)
	}
	disabled := must[Mutation[CapabilityKeySummary]](t)(test.registry.DisableCapabilityKey(ctx, contractPolicy.ID, "key-1"))
	if disabled.Value.DisabledAt == nil || !disabled.Value.DisabledAt.Equal(fixedNow) {
		t.Fatalf("disabled at %v", disabled.Value.DisabledAt)
	}
}

func TestContractAddsAndDisablesCapabilityKeysInTheAtomicEdgeSnapshot(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, contractPolicy, nil))
	issued := must[Mutation[IssuedCapabilityKey]](t)(test.registry.AddCapabilityKey(ctx, contractPolicy.ID, "key-1", nil))
	expected := must[[]byte](t)(protocol.DecodeBase64URL(issued.Value.Key))

	snapshot := must[*EdgeSnapshot](t)(test.registry.LoadEdgeSnapshot(ctx))
	if key, found := snapshot.CapabilityKeys[contractPolicy.ID].Lookup("key-1"); !found || !bytes.Equal(key, expected) || len(key) != 32 {
		t.Fatal("the snapshot does not carry the issued key")
	}

	must[Mutation[CapabilityKeySummary]](t)(test.registry.DisableCapabilityKey(ctx, contractPolicy.ID, "key-1"))
	snapshot = must[*EdgeSnapshot](t)(test.registry.LoadEdgeSnapshot(ctx))
	keys, present := snapshot.CapabilityKeys[contractPolicy.ID]
	if _, found := keys.Lookup("key-1"); found || !present {
		t.Fatal("the snapshot still carries a disabled key, or lost the Space's entry")
	}
}

func TestContractRetainsAuthorizationPolicyForWorkAcceptedBeforeDecommissioning(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, contractPolicy, nil))
	must[Mutation[IssuedCapabilityKey]](t)(test.registry.AddCapabilityKey(ctx, contractPolicy.ID, "key-1", sequentialKey()))
	token := must[Mutation[IssuedAPIToken]](t)(test.registry.IssueAPIToken(ctx, contractPolicy.ID, "application", nil))
	must[Mutation[SpaceRecord]](t)(test.registry.DecommissionSpace(ctx, contractPolicy.ID))

	request := SpaceRequest{SpaceID: contractPolicy.ID, Token: token.Value.Token, HasToken: true}
	if access, grant, err := test.registry.AuthorizeSpaceRequest(ctx, request); err != nil || access != AccessMissing || grant != nil {
		t.Fatalf("authorize: %v %v %v", access, grant, err)
	}
	if access, grant, err := test.registry.AuthorizeSpaceRequestWithKeys(ctx, request); err != nil || access != AccessMissing || grant != nil {
		t.Fatalf("authorize with keys: %v %v %v", access, grant, err)
	}

	authorization := must[*Authorization](t)(test.registry.SpaceAuthorization(ctx, contractPolicy.ID))
	expectSame(t, authorization.Policy, contractPolicy)
	if key, found := authorization.CapabilityKeys.Lookup("key-1"); !found || !bytes.Equal(key, sequentialKey()) {
		t.Fatal("the claim authorization lost its Capability Key")
	}
	if missing := must[*Authorization](t)(test.registry.SpaceAuthorization(ctx, "missing-space")); missing != nil {
		t.Fatal("an unknown Space has an authorization")
	}
}

func TestContractAuthorizesASpaceRequestOnlyForALiveTokenOnAnActiveSpace(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()
	registry := test.registry

	access, _, err := registry.AuthorizeSpaceRequest(ctx, SpaceRequest{SpaceID: "missing-space", Token: strings.Repeat("x", 40), HasToken: true})
	if err != nil || access != AccessMissing {
		t.Fatalf("missing Space: %v %v", access, err)
	}

	must[Mutation[SpaceRecord]](t)(registry.CreateSpace(ctx, contractPolicy, nil))
	must[Mutation[SpaceRecord]](t)(registry.CreateSpace(ctx, otherPolicy, nil))
	token := must[Mutation[IssuedAPIToken]](t)(registry.IssueAPIToken(ctx, contractPolicy.ID, "application", nil))
	foreign := must[Mutation[IssuedAPIToken]](t)(registry.IssueAPIToken(ctx, otherPolicy.ID, "application", nil))
	must[Mutation[IssuedCapabilityKey]](t)(registry.AddCapabilityKey(ctx, contractPolicy.ID, "key-1", sequentialKey()))
	must[Mutation[IssuedCapabilityKey]](t)(registry.AddCapabilityKey(ctx, contractPolicy.ID, "key-2", nil))

	for _, rejected := range []SpaceRequest{
		{SpaceID: contractPolicy.ID},
		{SpaceID: contractPolicy.ID, Token: "short", HasToken: true},
		{SpaceID: contractPolicy.ID, Token: foreign.Value.Token, HasToken: true},
		// A token the request did not carry is not looked up, whatever the field holds.
		{SpaceID: contractPolicy.ID, Token: token.Value.Token},
	} {
		if access, grant, err := registry.AuthorizeSpaceRequest(ctx, rejected); err != nil || access != AccessUnauthorized || grant != nil {
			t.Fatalf("authorize %+v: %v %v %v", rejected.HasToken, access, grant, err)
		}
		if access, grant, err := registry.AuthorizeSpaceRequestWithKeys(ctx, rejected); err != nil || access != AccessUnauthorized || grant != nil {
			t.Fatalf("authorize with keys: %v %v %v", access, grant, err)
		}
	}

	request := SpaceRequest{SpaceID: contractPolicy.ID, Token: token.Value.Token, HasToken: true}
	// A plain authorization opens no Capability Key: its grant is the policy alone.
	access, grant, err := registry.AuthorizeSpaceRequest(ctx, request)
	if err != nil || access != AccessAuthorized {
		t.Fatalf("authorize: %v %v", access, err)
	}
	expectSame(t, grant.Policy, contractPolicy)

	access, keyed, err := registry.AuthorizeSpaceRequestWithKeys(ctx, request)
	if err != nil || access != AccessAuthorized {
		t.Fatalf("authorize with keys: %v %v", access, err)
	}
	expectSame(t, keyed.Policy, contractPolicy)
	if !reflect.DeepEqual(keyIDs(keyed.CapabilityKeys), []string{"key-1", "key-2"}) || !bytes.Equal(keyed.CapabilityKeys[0].Key, sequentialKey()) || len(keyed.CapabilityKeys[1].Key) != 32 {
		t.Fatalf("authorized keys %v", keyIDs(keyed.CapabilityKeys))
	}

	must[Mutation[CapabilityKeySummary]](t)(registry.DisableCapabilityKey(ctx, contractPolicy.ID, "key-1"))
	_, rotated, err := registry.AuthorizeSpaceRequestWithKeys(ctx, request)
	if err != nil || !reflect.DeepEqual(keyIDs(rotated.CapabilityKeys), []string{"key-2"}) {
		t.Fatalf("keys after rotation: %v", err)
	}

	must[Mutation[APITokenSummary]](t)(registry.RevokeAPIToken(ctx, contractPolicy.ID, token.Value.ID))
	if access, _, err := registry.AuthorizeSpaceRequest(ctx, request); err != nil || access != AccessUnauthorized {
		t.Fatalf("a revoked token authorized: %v %v", access, err)
	}
}

func TestContractReadsAnActivePolicyWithTheCredentialOfTheOneResolverARequestNames(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	policy := otherPolicy
	policy.AllowedSourceOrigins = []protocol.SourceOriginRule{
		rule("https://other.example.com", ""),
		rule("https://sources.example.com", ""),
		rule("https://objects.example.test", "/example-bucket"),
	}
	policy.Resolvers = []protocol.Resolver{
		template("template", "https://sources.example.com/{key}", protocol.Placeholder{Name: "key"}),
		bucket("bucket", "originals/{key}"),
	}

	if read := must[*ResolverRead](t)(test.registry.ActiveResolverRead(ctx, policy.ID, "bucket")); read != nil {
		t.Fatal("a missing Space has a resolver read")
	}
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, policy, []ResolverCredentialInput{credential("bucket", "AKIAREAD", "read-secret")}))

	read := must[*ResolverRead](t)(test.registry.ActiveResolverRead(ctx, policy.ID, "bucket"))
	expectSame(t, read.Policy, policy)
	if read.Credential != (CredentialRead{Outcome: CredentialOpened, Credential: ResolverCredential{AccessKeyID: "AKIAREAD", SecretAccessKey: "read-secret"}}) {
		t.Fatalf("credential read %+v", read.Credential.Outcome)
	}
	for _, resolverID := range []string{"template", "unknown"} {
		read := must[*ResolverRead](t)(test.registry.ActiveResolverRead(ctx, policy.ID, resolverID))
		expectSame(t, read.Policy, policy)
		if read.Credential != (CredentialRead{Outcome: CredentialAbsent}) {
			t.Fatalf("resolver %s has a credential read %+v", resolverID, read.Credential.Outcome)
		}
	}
	expectSame(t, must[*protocol.SpacePolicy](t)(test.registry.ActiveSpacePolicy(ctx, policy.ID)), policy)

	must[Mutation[SpaceRecord]](t)(test.registry.DecommissionSpace(ctx, policy.ID))
	if read := must[*ResolverRead](t)(test.registry.ActiveResolverRead(ctx, policy.ID, "bucket")); read != nil {
		t.Fatal("a decommissioned Space has a resolver read")
	}
}

func TestContractReadsOneSpaceRecordOfAnyStatus(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	if record := must[*SpaceRecord](t)(test.registry.Space(ctx, contractPolicy.ID)); record != nil {
		t.Fatal("an unknown Space has a record")
	}
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, contractPolicy, nil))
	record := must[*SpaceRecord](t)(test.registry.Space(ctx, contractPolicy.ID))
	expectSame(t, record.Policy, contractPolicy)
	if record.Status != StatusActive || record.DecommissionedAt != nil || !record.CreatedAt.Equal(fixedNow) {
		t.Fatalf("active record %+v", record)
	}

	must[Mutation[SpaceRecord]](t)(test.registry.DecommissionSpace(ctx, contractPolicy.ID))
	record = must[*SpaceRecord](t)(test.registry.Space(ctx, contractPolicy.ID))
	expectSame(t, record.Policy, contractPolicy)
	if record.Status != StatusDecommissioned || record.DecommissionedAt == nil || !record.DecommissionedAt.Equal(fixedNow) {
		t.Fatalf("decommissioned record %+v", record)
	}
}

func TestContractRollsBackEveryWriteOfAFailedTransaction(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()
	must[Mutation[SpaceRecord]](t)(test.registry.CreateSpace(ctx, contractPolicy, nil))

	abandoned := errors.New("abandon the import")
	err := test.registry.WithTransaction(ctx, func(transaction Transaction) error {
		if _, err := transaction.CreateSpace(ctx, otherPolicy, nil); err != nil {
			return err
		}
		if _, err := transaction.IssueAPIToken(ctx, contractPolicy.ID, "application", nil); err != nil {
			return err
		}
		if _, err := transaction.AddCapabilityKey(ctx, contractPolicy.ID, "key-1", nil); err != nil {
			return err
		}

		return abandoned
	})
	if !errors.Is(err, abandoned) {
		t.Fatalf("the transaction returned %v", err)
	}

	if generation := must[Generation](t)(test.registry.Generation(ctx)); generation.Generation != 1 {
		t.Fatalf("generation %d after a rolled-back transaction", generation.Generation)
	}
	records := must[[]SpaceRecord](t)(test.registry.ListSpaces(ctx))
	if len(records) != 1 || records[0].Policy.ID != contractPolicy.ID {
		t.Fatalf("Spaces after rollback: %d", len(records))
	}
	if tokens := must[[]APITokenSummary](t)(test.registry.ListAPITokens(ctx, contractPolicy.ID)); len(tokens) != 0 {
		t.Fatalf("%d tokens survived the rollback", len(tokens))
	}
	if keys := must[[]CapabilityKeySummary](t)(test.registry.ListCapabilityKeys(ctx, contractPolicy.ID)); len(keys) != 0 {
		t.Fatalf("%d keys survived the rollback", len(keys))
	}
}
