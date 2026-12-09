package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"regexp"
	"sync"
	"testing"
	"time"

	"shutter/internal/protocol"
	"shutter/internal/schema"
)

// nodeVectors is testdata/node-vectors.json, which the Node Control's own
// registry code wrote before that service was removed (ADR 0038). A database
// the Node Control wrote must still open, so these pin this registry to that
// one. Nothing regenerates the file and it is never edited.
type nodeVectors struct {
	Encryption struct {
		MasterKey          string `json:"masterKey"`
		MasterKeySpellings []struct {
			Value    string `json:"value"`
			Accepted bool   `json:"accepted"`
			Opens    bool   `json:"opens"`
		} `json:"masterKeySpellings"`
		Envelopes []struct {
			Name          string `json:"name"`
			SpaceID       string `json:"spaceId"`
			Scope         string `json:"scope"`
			CapabilityKey bool   `json:"capabilityKey"`
			Plaintext     string `json:"plaintext"`
			Sealed        struct {
				Nonce      string `json:"nonce"`
				Ciphertext string `json:"ciphertext"`
			} `json:"sealed"`
		} `json:"envelopes"`
	} `json:"encryption"`
	APITokens []struct {
		Token         string `json:"token"`
		WellFormed    bool   `json:"wellFormed"`
		Hash          string `json:"hash"`
		DisplayPrefix string `json:"displayPrefix"`
	} `json:"apiTokens"`
	Labels []struct {
		Label    string `json:"label"`
		Trimmed  string `json:"trimmed"`
		Accepted bool   `json:"accepted"`
	} `json:"labels"`
	KeyIDs []struct {
		KeyID string `json:"keyId"`
		Valid bool   `json:"valid"`
	} `json:"keyIds"`
	CredentialPlans []struct {
		Supplied []credentialVector `json:"supplied"`
		Error    *string            `json:"error"`
		Sealed   []credentialVector `json:"sealed"`
		Kept     []string           `json:"kept"`
	} `json:"credentialPlans"`
	ImportDocuments []struct {
		Name     string          `json:"name"`
		Document json.RawMessage `json:"document"`
		Error    *string         `json:"error"`
	} `json:"importDocuments"`
	Ledger struct {
		Times struct {
			Created time.Time `json:"created"`
			Edited  time.Time `json:"edited"`
			Retired time.Time `json:"retired"`
		} `json:"times"`
		Token   string `json:"token"`
		DumpSQL string `json:"dumpSql"`
		Dump    any    `json:"dump"`
	} `json:"ledger"`
}

type credentialVector struct {
	ResolverID      string `json:"resolverId"`
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
}

func loadNodeVectors(t *testing.T) nodeVectors {
	t.Helper()

	encoded, err := os.ReadFile("testdata/node-vectors.json")
	if err != nil {
		t.Fatal(err)
	}

	var vectors nodeVectors
	if err := json.Unmarshal(encoded, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Encryption.Envelopes) == 0 || len(vectors.APITokens) == 0 || len(vectors.ImportDocuments) == 0 {
		t.Fatal("the vectors file is missing a section")
	}

	return vectors
}

func TestSealedEnvelopesAreTheNodeControls(t *testing.T) {
	vectors := loadNodeVectors(t)
	master := must[[]byte](t)(DecodeEncryptionKey(vectors.Encryption.MasterKey))

	for _, vector := range vectors.Encryption.Envelopes {
		plaintext := must[[]byte](t)(protocol.DecodeBase64URL(vector.Plaintext))
		nonce := must[[]byte](t)(protocol.DecodeBase64URL(vector.Sealed.Nonce))
		// The vector's own nonce in place of randomness, so sealing is repeatable.
		sealer := must[*Sealer](t)(NewSealer(master, bytes.NewReader(nonce)))
		expected := Sealed{Nonce: vector.Sealed.Nonce, Ciphertext: vector.Sealed.Ciphertext}

		seal, open := sealer.SealSecret, sealer.OpenSecret
		if vector.CapabilityKey {
			seal, open = sealer.Seal, sealer.Open
		}

		// What Node sealed opens here, and what this seals is byte for byte what
		// Node sealed, so Node opens it.
		opened, err := open(vector.SpaceID, vector.Scope, expected)
		if err != nil || !bytes.Equal(opened, plaintext) {
			t.Errorf("%s: opened %x (%v)", vector.Name, opened, err)
		}
		sealed, err := seal(vector.SpaceID, vector.Scope, plaintext)
		if err != nil || sealed != expected {
			t.Errorf("%s: sealed %+v (%v), want %+v", vector.Name, sealed, err, expected)
		}
	}

	first := vectors.Encryption.Envelopes[0]
	for _, spelling := range vectors.Encryption.MasterKeySpellings {
		key, err := DecodeEncryptionKey(spelling.Value)
		if (err == nil) != spelling.Accepted {
			t.Errorf("master key %q: accepted %t, want %t", spelling.Value, err == nil, spelling.Accepted)

			continue
		}
		if err != nil {
			continue
		}

		sealer := must[*Sealer](t)(NewSealer(key, bytes.NewReader(nil)))
		_, err = sealer.OpenSecret(first.SpaceID, first.Scope, Sealed{Nonce: first.Sealed.Nonce, Ciphertext: first.Sealed.Ciphertext})
		if (err == nil) != spelling.Opens {
			t.Errorf("master key %q: opens %t, want %t", spelling.Value, err == nil, spelling.Opens)
		}
	}
}

func TestCredentialRulesAreTheNodeControls(t *testing.T) {
	vectors := loadNodeVectors(t)

	for _, vector := range vectors.APITokens {
		if IsWellFormedAPIToken(vector.Token) != vector.WellFormed {
			t.Errorf("token of %d bytes: well-formed %t, want %t", len(vector.Token), !vector.WellFormed, vector.WellFormed)
		}
		if hash := APITokenHash(vector.Token); hash != vector.Hash {
			t.Errorf("token of %d bytes hashed to %s, want %s", len(vector.Token), hash, vector.Hash)
		}
		if prefix := apiTokenDisplayPrefix(vector.Token); prefix != vector.DisplayPrefix {
			t.Errorf("display prefix %q, want %q", prefix, vector.DisplayPrefix)
		}
	}

	for _, vector := range vectors.Labels {
		trimmed := trimLabel(vector.Label)
		accepted := trimmed != "" && schema.Length(vector.Label) <= maxLabelLength
		if trimmed != vector.Trimmed || accepted != vector.Accepted {
			t.Errorf("label %q: trimmed %q accepted %t, want %q %t", vector.Label, trimmed, accepted, vector.Trimmed, vector.Accepted)
		}
	}

	for _, vector := range vectors.KeyIDs {
		if valid := validateCapabilityKeyID(vector.KeyID) == nil; valid != vector.Valid {
			t.Errorf("key identifier %q: valid %t, want %t", vector.KeyID, valid, vector.Valid)
		}
	}

	// The policy the Node test plans against: `media` and `archive` are s3
	// resolvers, `archive` already stores a credential.
	policy := bucketedPolicy(bucket("media", "originals/{key}"), bucket("archive", "archive/{key}"))
	policy.Resolvers[0].ID = "files"
	for index, vector := range vectors.CredentialPlans {
		supplied := []ResolverCredentialInput{}
		for _, input := range vector.Supplied {
			supplied = append(supplied, ResolverCredentialInput(input))
		}

		plan, err := planResolverCredentials(policy, supplied, map[string]struct{}{"archive": {}})
		if vector.Error != nil {
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != CodeInvalid || refusal.Message != *vector.Error {
				t.Errorf("credential plan %d: got %v, want %q", index, err, *vector.Error)
			}

			continue
		}
		if err != nil {
			t.Errorf("credential plan %d: %v", index, err)

			continue
		}

		sealed := []credentialVector{}
		for _, input := range plan.supplied {
			sealed = append(sealed, credentialVector{ResolverID: input.ResolverID, AccessKeyID: input.AccessKeyID})
		}
		kept := append([]string{}, plan.kept...)
		if !reflect.DeepEqual(sealed, append([]credentialVector{}, vector.Sealed...)) || !reflect.DeepEqual(kept, append([]string{}, vector.Kept...)) {
			t.Errorf("credential plan %d: sealed %+v kept %v, want %+v %v", index, sealed, kept, vector.Sealed, vector.Kept)
		}
	}
}

func TestImportDocumentsAreRefusedForTheNodeControlsReason(t *testing.T) {
	for _, vector := range loadNodeVectors(t).ImportDocuments {
		document, err := schema.Decode(vector.Document)
		if err != nil {
			t.Fatalf("%s: the vector is not JSON", vector.Name)
		}

		_, err = ParseImport(document)
		switch {
		case vector.Error == nil && err != nil:
			t.Errorf("%s: refused with %v", vector.Name, err)
		case vector.Error != nil:
			var refusal *ImportError
			if !errors.As(err, &refusal) || refusal.Message != *vector.Error {
				t.Errorf("%s: got %v, want %q", vector.Name, err, *vector.Error)
			}
		}
	}
}

var (
	hashPattern            = regexp.MustCompile(`^[0-9a-f]{64}$`)
	generatedPrefixPattern = regexp.MustCompile(`^shutter_api_[A-Za-z0-9_-]{4}$`)
)

// TestLedgerRowsAreTheNodeControls makes the registry calls of the Node test's
// `writeLedger`, call for call with the same clock, and compares every row they
// leave with the rows the Node Control left.
func TestLedgerRowsAreTheNodeControls(t *testing.T) {
	vectors := loadNodeVectors(t)
	ledger := vectors.Ledger
	test := newHarness(t)
	ctx := context.Background()

	now := ledger.Times.Created
	var mutex sync.Mutex
	setClock := func(instant time.Time) {
		mutex.Lock()
		defer mutex.Unlock()
		now = instant
	}
	master := must[[]byte](t)(DecodeEncryptionKey(vectors.Encryption.MasterKey))
	registry := test.open(Options{EncryptionKey: master, Clock: func() time.Time {
		mutex.Lock()
		defer mutex.Unlock()

		return now
	}})

	const spaceID = "ledger-public"
	media := bucket("media", "originals/{key}")
	policy := protocol.SpacePolicy{
		ID:             spaceID,
		RouteClass:     protocol.RoutePublic,
		Qualities:      []int{30, 50, 75},
		DefaultQuality: 75,
		AllowedSourceOrigins: []protocol.SourceOriginRule{
			rule("https://sources.example.com", "/media"),
			rule("https://eu.cdn.example.com", ""),
			rule("https://us.cdn.example.com", ""),
			rule("https://objects.example.test", "/example-bucket"),
		},
		Resolvers: []protocol.Resolver{
			template("cdn", "https://{region}.cdn.example.com/files/{file}",
				protocol.Placeholder{Name: "region", Allowed: []string{"eu", "us"}}, protocol.Placeholder{Name: "file"}),
			media,
		},
	}

	must[Mutation[SpaceRecord]](t)(registry.CreateSpace(ctx, policy, []ResolverCredentialInput{credential("media", "AKIA1", "s3cr3t")}))
	suppliedLedgerToken := ledger.Token
	token := must[Mutation[IssuedAPIToken]](t)(registry.IssueAPIToken(ctx, spaceID, "  application  ", &suppliedLedgerToken))
	must[Mutation[IssuedAPIToken]](t)(registry.IssueAPIToken(ctx, spaceID, "generated", nil))
	must[Mutation[IssuedCapabilityKey]](t)(registry.AddCapabilityKey(ctx, spaceID, "key-1", sequentialKey()))
	must[Mutation[IssuedCapabilityKey]](t)(registry.AddCapabilityKey(ctx, spaceID, "key-2", nil))

	setClock(ledger.Times.Edited)
	// The spellings are canonicalized, the resolvers and their credential are kept.
	must[Mutation[SpaceRecord]](t)(registry.EditSpace(ctx, spaceID, PolicyUpdate{
		Qualities:      []int{50, 75},
		DefaultQuality: 50,
		AllowedSourceOrigins: []protocol.SourceOriginRule{
			rule("https://sources.example.com", "/media/"),
			rule("https://EU.cdn.example.com:443", "/"),
			rule("https://us.cdn.example.com", ""),
			rule("https://objects.example.test", "/example-bucket///"),
		},
	}))
	cdn := template("cdn", "https://{region}.cdn.example.com/{file}",
		protocol.Placeholder{Name: "file"}, protocol.Placeholder{Name: "region", Allowed: []string{"us", "eu"}})
	must[Mutation[SpaceRecord]](t)(registry.EditResolver(ctx, spaceID, ResolverChange{ResolverID: "cdn", Resolver: &cdn}))
	archive := bucket("archive", "archive/{year}/{key}")
	archive.Region = "eu-central-1"
	archiveCredential := credential("archive", "AKIA2", "clé 🔑")
	must[Mutation[SpaceRecord]](t)(registry.EditResolver(ctx, spaceID, ResolverChange{
		ResolverID: "archive", Resolver: &archive, Credential: &archiveCredential, Create: true,
	}))
	if access, _, err := registry.AuthorizeSpaceRequest(ctx, SpaceRequest{SpaceID: spaceID, Token: ledger.Token, HasToken: true}); err != nil || access != AccessAuthorized {
		t.Fatalf("authorize: %v %v", access, err)
	}
	registry.Wait()

	setClock(ledger.Times.Retired)
	must[Mutation[APITokenSummary]](t)(registry.RevokeAPIToken(ctx, spaceID, token.Value.ID))
	must[Mutation[CapabilityKeySummary]](t)(registry.DisableCapabilityKey(ctx, spaceID, "key-1"))
	must[Mutation[SpaceRecord]](t)(registry.CreateSpace(ctx, protocol.SpacePolicy{
		ID:                   "ledger-private",
		RouteClass:           protocol.RoutePrivate,
		Qualities:            []int{80},
		DefaultQuality:       80,
		AllowedSourceOrigins: []protocol.SourceOriginRule{rule("https://private.example.com", "")},
	}, nil))
	must[Mutation[SpaceRecord]](t)(registry.DecommissionSpace(ctx, "ledger-private"))

	var encoded string
	if err := test.pool.QueryRow(ctx, ledger.DumpSQL).Scan(&encoded); err != nil {
		t.Fatal(err)
	}
	var dump map[string]any
	if err := json.Unmarshal([]byte(encoded), &dump); err != nil {
		t.Fatal(err)
	}

	// The generated token is random; check its shape, then blank it as Node did.
	tokens, _ := dump["tokens"].([]any)
	if len(tokens) != 2 {
		t.Fatalf("the ledger holds %d tokens", len(tokens))
	}
	generated, _ := tokens[1].(map[string]any)
	hash, _ := generated["token_hash"].(string)
	prefix, _ := generated["display_prefix"].(string)
	if !hashPattern.MatchString(hash) || !generatedPrefixPattern.MatchString(prefix) {
		t.Fatalf("the generated token was stored as hash %q, prefix %q", hash, prefix)
	}
	generated["token_hash"] = "<random>"
	generated["display_prefix"] = "<random>"

	if !reflect.DeepEqual(dump, ledger.Dump) {
		got, _ := json.MarshalIndent(dump, "", "  ")
		want, _ := json.MarshalIndent(ledger.Dump, "", "  ")
		t.Fatalf("the rows differ from the Node Control's.\ngot:\n%s\nwant:\n%s", got, want)
	}

	// And the rows read back as the policy Node would read from them.
	stored := must[*protocol.SpacePolicy](t)(registry.ActiveSpacePolicy(ctx, spaceID))
	expectSame(t, stored.Resolvers, []protocol.Resolver{
		media,
		template("cdn", "https://{region}.cdn.example.com/{file}",
			protocol.Placeholder{Name: "region", Allowed: []string{"us", "eu"}}, protocol.Placeholder{Name: "file"}),
		archive,
	})
	opened := must[*ResolverCredential](t)(registry.ResolverCredential(ctx, spaceID, "archive"))
	if *opened != (ResolverCredential{AccessKeyID: "AKIA2", SecretAccessKey: "clé 🔑"}) {
		t.Fatal("the archive credential did not read back")
	}
}
