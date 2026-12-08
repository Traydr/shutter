package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"shutter/internal/database/dbtest"
	"shutter/internal/protocol"
	"shutter/internal/registry"
)

// preflightKey is the 32-byte encryption key the preflight fixtures are sealed under.
var preflightKey = bytes.Repeat([]byte{0xaa}, 32)

const (
	preflightAccessKey = "AKIAPREFLIGHTACCESS"
	preflightSecretKey = "preflight-secret-access-key"
)

// resolvingPolicy is a Space with one s3 resolver, whose credential the registry seals.
func resolvingPolicy(id string) protocol.SpacePolicy {
	return protocol.SpacePolicy{
		ID:             id,
		RouteClass:     protocol.RoutePublic,
		Qualities:      []int{75},
		DefaultQuality: 75,
		AllowedSourceOrigins: []protocol.SourceOriginRule{
			{Origin: "https://sources.example.com"},
			{Origin: "https://objects.example.test", PathPrefix: "/example-bucket"},
		},
		Resolvers: []protocol.Resolver{{
			ID:          "media",
			Type:        protocol.ResolverS3,
			Endpoint:    "https://objects.example.test",
			Region:      "auto",
			Bucket:      "example-bucket",
			PathStyle:   true,
			KeyTemplate: "originals/{key}",
		}},
	}
}

// preflightFixture is a registry of full Spaces and the secrets it holds.
type preflightFixture struct {
	pool    *pgxpool.Pool
	secrets []string
}

// newPreflightFixture stores one Space per name, each with an s3 resolver and
// its credential, a Capability Key, and an API token.
func newPreflightFixture(t *testing.T, spaceIDs ...string) *preflightFixture {
	t.Helper()

	ctx := context.Background()
	fixture := &preflightFixture{pool: dbtest.New(t), secrets: []string{
		preflightSecretKey,
		base64.RawURLEncoding.EncodeToString(preflightKey),
		strings.Repeat("aa", 32),
	}}
	stored, err := registry.NewPostgres(fixture.pool, registry.Options{EncryptionKey: preflightKey})
	if err != nil {
		t.Fatal(err)
	}
	defer stored.Wait()

	for _, spaceID := range spaceIDs {
		credentials := []registry.ResolverCredentialInput{{ResolverID: "media", AccessKeyID: preflightAccessKey, SecretAccessKey: preflightSecretKey}}
		if _, err := stored.CreateSpace(ctx, resolvingPolicy(spaceID), credentials); err != nil {
			t.Fatalf("create Space %s: %v", spaceID, err)
		}
		key, err := stored.AddCapabilityKey(ctx, spaceID, "key-1", nil)
		if err != nil {
			t.Fatalf("add a Capability Key to %s: %v", spaceID, err)
		}
		issued, err := stored.IssueAPIToken(ctx, spaceID, "application", nil)
		if err != nil {
			t.Fatalf("issue a token for %s: %v", spaceID, err)
		}
		fixture.secrets = append(fixture.secrets, key.Value.Key, issued.Value.Token)
	}

	return fixture
}

func (fixture *preflightFixture) corrupt(t *testing.T, statement string, arguments ...any) {
	t.Helper()

	changed, err := fixture.pool.Exec(context.Background(), statement, arguments...)
	if err != nil {
		t.Fatalf("corrupt the registry: %v", err)
	}
	if changed.RowsAffected() != 1 {
		t.Fatalf("the corruption changed %d rows", changed.RowsAffected())
	}
}

// check runs the preflight and returns the report with what it prints.
func (fixture *preflightFixture) check(t *testing.T) (PreflightReport, string) {
	t.Helper()

	report, err := Preflight(context.Background(), fixture.pool, preflightKey)
	if err != nil {
		t.Fatalf("the preflight could not run: %v", err)
	}
	var printed bytes.Buffer
	report.Write(&printed)

	for _, secret := range fixture.secrets {
		if strings.Contains(printed.String(), secret) {
			t.Errorf("the report prints a secret:\n%s", printed.String())
		}
	}
	if strings.Contains(printed.String(), preflightAccessKey) || strings.Contains(printed.String(), "objects.example.test") {
		t.Errorf("the report prints a credential identifier or a locator:\n%s", printed.String())
	}

	return report, printed.String()
}

func TestPreflightReadsAHealthyRegistryInFull(t *testing.T) {
	fixture := newPreflightFixture(t, "first", "second", "retired")
	ctx := context.Background()

	// A Space without a resolver, and a Space taken out of service: both are
	// states a running Control reads.
	stored, err := registry.NewPostgres(fixture.pool, registry.Options{EncryptionKey: preflightKey})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stored.CreateSpace(ctx, examplePolicy("plain", protocol.RoutePrivate), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := stored.DecommissionSpace(ctx, "retired"); err != nil {
		t.Fatal(err)
	}
	generation, err := stored.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stored.Wait()

	report, printed := fixture.check(t)
	want := PreflightReport{
		Spaces:              4,
		ActiveSpaces:        3,
		Generation:          generation.Generation,
		CapabilityKeys:      3,
		ResolverCredentials: 3,
		APITokens:           3,
		Failures:            []PreflightFailure{},
	}
	if !reflect.DeepEqual(report, want) {
		t.Fatalf("report %+v\nwant   %+v", report, want)
	}
	if !report.OK() {
		t.Error("a healthy registry is not OK")
	}
	wantPrinted := "spaces: 4 read, 3 active, 0 with failures\n" +
		"capability keys: 3 opened\n" +
		"resolver credentials: 3 opened\n" +
		"api tokens: 3 read\n" +
		"registry generation: 11\n" +
		"failures: 0\n"
	if printed != wantPrinted {
		t.Errorf("printed\n%s\nwant\n%s", printed, wantPrinted)
	}

	// The preflight wrote nothing: the generation is where it was.
	after, err := registry.NewPostgres(fixture.pool, registry.Options{EncryptionKey: preflightKey})
	if err != nil {
		t.Fatal(err)
	}
	defer after.Wait()
	if still, err := after.Generation(ctx); err != nil || still != generation {
		t.Errorf("the generation moved from %+v to %+v (%v)", generation, still, err)
	}
}

func TestPreflightReadsAnEmptyRegistry(t *testing.T) {
	fixture := &preflightFixture{pool: dbtest.New(t)}

	report, printed := fixture.check(t)
	if !report.OK() || report.Spaces != 0 {
		t.Errorf("report %+v", report)
	}
	if !strings.HasPrefix(printed, "spaces: 0 read, 0 active, 0 with failures\n") {
		t.Errorf("printed %s", printed)
	}
}

func TestPreflightNamesTheSpaceAndKindOfEverythingItCannotRead(t *testing.T) {
	fixture := newPreflightFixture(t, "healthy", "broken-key", "broken-credential", "broken-policy")

	fixture.corrupt(t, `update space_capability_keys set sealed_key = 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA'
    where space_id = (select id from spaces where space_id = 'broken-key')`)
	fixture.corrupt(t, `update space_resolvers set sealed_credential = 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA'
    where space_id = (select id from spaces where space_id = 'broken-credential')`)
	fixture.corrupt(t, `update space_source_origins set origin = 'ftp://not-allowed.example'
    where space_id = (select id from spaces where space_id = 'broken-policy') and origin = 'https://sources.example.com'`)

	report, printed := fixture.check(t)
	if report.OK() {
		t.Fatalf("a registry with unreadable rows is OK:\n%s", printed)
	}
	if report.Spaces != 4 {
		t.Errorf("%d Spaces read", report.Spaces)
	}

	bySpace := map[string][]string{}
	for _, failure := range report.Failures {
		bySpace[failure.SpaceID] = append(bySpace[failure.SpaceID], failure.Kind)
	}
	if len(bySpace["healthy"]) != 0 {
		t.Errorf("the healthy Space failed: %v", bySpace["healthy"])
	}
	if want := []string{"1 Capability Keys could not be opened"}; !reflect.DeepEqual(bySpace["broken-key"], want) {
		t.Errorf("broken-key: %v", bySpace["broken-key"])
	}
	if want := []string{"the credential of resolver media could not be opened"}; !reflect.DeepEqual(bySpace["broken-credential"], want) {
		t.Errorf("broken-credential: %v", bySpace["broken-credential"])
	}
	if kinds := bySpace["broken-policy"]; len(kinds) != 1 || !strings.HasPrefix(kinds[0], "the stored policy is not valid here: ") {
		t.Errorf("broken-policy: %v", kinds)
	}
	// A policy no Space read can parse also breaks the reads that take every Space at once.
	if want := []string{"the Space list could not be read as one", "the Edge snapshot could not be built"}; !reflect.DeepEqual(bySpace[""], want) {
		t.Errorf("registry-wide: %v", bySpace[""])
	}

	for _, line := range []string{
		"spaces: 4 read, 3 active, 3 with failures\n",
		"failures: 5\n",
		"failure: space broken-key: 1 Capability Keys could not be opened\n",
		"failure: space broken-credential: the credential of resolver media could not be opened\n",
		"failure: space broken-policy: the stored policy is not valid here: ",
		"failure: the Edge snapshot could not be built\n",
	} {
		if !strings.Contains(printed, line) {
			t.Errorf("the report lacks %q:\n%s", line, printed)
		}
	}
	if strings.Contains(printed, "not-allowed.example") {
		t.Errorf("the report repeats a stored value:\n%s", printed)
	}
}

func TestPreflightReportsAKeyThatDoesNotOpenTheRegistry(t *testing.T) {
	fixture := newPreflightFixture(t, "sealed")

	report, err := Preflight(context.Background(), fixture.pool, bytes.Repeat([]byte{0xbb}, 32))
	if err != nil {
		t.Fatal(err)
	}
	kinds := []string{}
	for _, failure := range report.Failures {
		if failure.SpaceID != "sealed" {
			t.Errorf("failure outside the Space: %+v", failure)
		}
		kinds = append(kinds, failure.Kind)
	}
	want := []string{"1 Capability Keys could not be opened", "the credential of resolver media could not be opened"}
	if !reflect.DeepEqual(kinds, want) {
		t.Errorf("failures %v", kinds)
	}
	if report.CapabilityKeys != 0 || report.ResolverCredentials != 0 {
		t.Errorf("report %+v", report)
	}
}
