package resolvers_test

import (
	"context"
	"errors"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"shutter/internal/objectstore"
	"shutter/internal/protocol"
	"shutter/internal/registry"
	"shutter/internal/resolvers"
)

var policy = protocol.SpacePolicy{
	ID:             "example-public",
	RouteClass:     protocol.RoutePublic,
	Qualities:      []int{75},
	DefaultQuality: 75,
	AllowedSourceOrigins: []protocol.SourceOriginRule{
		{Origin: "https://example-project.ufs.sh", PathPrefix: "/f"},
		{Origin: "https://objects.example.test", PathPrefix: "/example-bucket"},
	},
	Resolvers: []protocol.Resolver{
		{
			ID:   "ut",
			Type: protocol.ResolverTemplate,
			URL:  "https://{project}.ufs.sh/f/{file}",
			Placeholders: []protocol.Placeholder{
				{Name: "project", Allowed: []string{"example-project"}},
				{Name: "file"},
			},
		},
		{
			ID:          "media",
			Type:        protocol.ResolverS3,
			Endpoint:    "https://objects.example.test",
			Region:      "auto",
			Bucket:      "example-bucket",
			PathStyle:   true,
			KeyTemplate: "originals/{key}",
		},
	},
}

var (
	now        = time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	credential = registry.ResolverCredential{AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "secret"}
)

const lifetime = 600 * time.Second

// credentialReader is a registry that holds at most one credential and counts
// how often it is asked.
type credentialReader struct {
	credential *registry.ResolverCredential
	err        error
	reads      []string
}

func (reader *credentialReader) ResolverCredential(_ context.Context, spaceID string, resolverID string) (*registry.ResolverCredential, error) {
	reader.reads = append(reader.reads, spaceID+"/"+resolverID)

	return reader.credential, reader.err
}

// presignCall is what one presign was asked to sign.
type presignCall struct {
	resolver   protocol.Resolver
	credential registry.ResolverCredential
	key        string
	lifetime   time.Duration
	at         time.Time
}

// presigner answers every presign with one locator and records the calls.
type presigner struct {
	locator string
	err     error
	calls   []presignCall
}

func (signing *presigner) presign(resolver protocol.Resolver, credential registry.ResolverCredential, key string, lifetime time.Duration, at time.Time) (string, error) {
	signing.calls = append(signing.calls, presignCall{resolver, credential, key, lifetime, at})
	if signing.err != nil {
		return "", signing.err
	}
	if signing.locator != "" {
		return signing.locator, nil
	}

	return "https://objects.example.test/example-bucket/originals/x?X-Amz-Signature=1", nil
}

func service(reader *credentialReader, signing *presigner) resolvers.Service {
	return resolvers.New(reader, signing.presign)
}

func input(resolverID string, reference ...string) resolvers.Input {
	return resolvers.Input{
		Policy:     policy,
		ResolverID: resolverID,
		Reference:  reference,
		Lifetime:   lifetime,
		Now:        now,
	}
}

func resolve(t *testing.T, resolving resolvers.Service, request resolvers.Input) resolvers.Resolution {
	t.Helper()

	resolution, err := resolving.Resolve(context.Background(), request)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	return resolution
}

func TestExpandsATemplateWithoutTouchingCredentials(t *testing.T) {
	reader, signing := &credentialReader{}, &presigner{}

	resolution := resolve(t, service(reader, signing), input("ut", "example-project", "file_9"))

	want := resolvers.Resolution{
		Outcome:   resolvers.Resolved,
		SourceID:  "ut/example-project/file_9",
		Locator:   "https://example-project.ufs.sh/f/file_9",
		ExpiresAt: time.Date(2026, 9, 9, 12, 10, 0, 0, time.UTC),
	}
	if resolution != want {
		t.Fatalf("resolution = %+v, want %+v", resolution, want)
	}
	if len(signing.calls) != 0 || len(reader.reads) != 0 {
		t.Fatalf("a template resolution presigned %d times and read %d credentials", len(signing.calls), len(reader.reads))
	}
}

func TestPresignsAnS3ReferenceWithTheResolversCredential(t *testing.T) {
	reader, signing := &credentialReader{credential: &credential}, &presigner{}

	resolution := resolve(t, service(reader, signing), input("media", "x"))

	want := resolvers.Resolution{
		Outcome:   resolvers.Resolved,
		SourceID:  "media/x",
		Locator:   "https://objects.example.test/example-bucket/originals/x?X-Amz-Signature=1",
		ExpiresAt: now.Add(lifetime),
	}
	if resolution != want {
		t.Fatalf("resolution = %+v, want %+v", resolution, want)
	}
	if !reflect.DeepEqual(reader.reads, []string{"example-public/media"}) {
		t.Fatalf("credential reads = %v", reader.reads)
	}

	wantCall := presignCall{resolver: policy.Resolvers[1], credential: credential, key: "originals/x", lifetime: lifetime, at: now}
	if !reflect.DeepEqual(signing.calls, []presignCall{wantCall}) {
		t.Fatalf("presign calls = %+v, want %+v", signing.calls, wantCall)
	}
}

func TestFailsClosedOnAMissingCredentialAnUnknownResolverOrABadReference(t *testing.T) {
	reader, signing := &credentialReader{}, &presigner{}
	resolving := service(reader, signing)

	cases := []struct {
		name    string
		request resolvers.Input
		want    resolvers.Outcome
	}{
		{"an s3 resolver without a credential", input("media", "x"), resolvers.ConfigurationError},
		{"an unknown resolver", input("nope", "x"), resolvers.NotFound},
		{"a value outside the placeholder's allowed list", input("ut", "other", "f"), resolvers.NotFound},
		{"too few segments", input("ut", "example-project"), resolvers.NotFound},
		{"too many segments", input("media", "x", "y"), resolvers.NotFound},
		{"a segment outside the reference grammar", input("media", "a b"), resolvers.NotFound},
		{"a dot segment", input("media", ".."), resolvers.NotFound},
		{"no segments", input("media"), resolvers.NotFound},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			resolution := resolve(t, resolving, testCase.request)
			if (resolution != resolvers.Resolution{Outcome: testCase.want}) {
				t.Fatalf("resolution = %+v, want only outcome %v", resolution, testCase.want)
			}
		})
	}
	if len(signing.calls) != 0 {
		t.Fatalf("a refused resolution presigned %d times", len(signing.calls))
	}
}

func TestRefusesAPresignedLocatorTheAllowlistDoesNotCover(t *testing.T) {
	reader := &credentialReader{credential: &credential}
	signing := &presigner{locator: "https://elsewhere.example/example-bucket/originals/x?sig=1"}

	resolution := resolve(t, service(reader, signing), input("media", "x"))

	if (resolution != resolvers.Resolution{Outcome: resolvers.NotAllowed}) {
		t.Fatalf("resolution = %+v, want only NotAllowed", resolution)
	}
}

func TestSignsWithTheCredentialReadBesideThePolicy(t *testing.T) {
	stored := registry.ResolverCredential{AccessKeyID: "STORED", SecretAccessKey: "stored-secret"}
	beside := registry.ResolverCredential{AccessKeyID: "BESIDE", SecretAccessKey: "beside-secret"}

	t.Run("an opened credential is used without another read", func(t *testing.T) {
		reader, signing := &credentialReader{credential: &stored}, &presigner{}
		request := input("media", "x")
		request.Credential = registry.CredentialRead{Outcome: registry.CredentialOpened, Credential: beside}

		if resolution := resolve(t, service(reader, signing), request); resolution.Outcome != resolvers.Resolved {
			t.Fatalf("outcome = %v", resolution.Outcome)
		}
		if len(reader.reads) != 0 {
			t.Fatalf("the credential was read again: %v", reader.reads)
		}
		if len(signing.calls) != 1 || signing.calls[0].credential != beside {
			t.Fatalf("presign calls = %+v", signing.calls)
		}
	})

	t.Run("an absent credential is a configuration error without another read", func(t *testing.T) {
		reader, signing := &credentialReader{credential: &stored}, &presigner{}
		request := input("media", "x")
		request.Credential = registry.CredentialRead{Outcome: registry.CredentialAbsent}

		resolution := resolve(t, service(reader, signing), request)
		if (resolution != resolvers.Resolution{Outcome: resolvers.ConfigurationError}) {
			t.Fatalf("resolution = %+v", resolution)
		}
		if len(reader.reads) != 0 || len(signing.calls) != 0 {
			t.Fatalf("reads = %v, presigns = %d", reader.reads, len(signing.calls))
		}
	})

	t.Run("a credential that would not open fails the resolution", func(t *testing.T) {
		reader, signing := &credentialReader{credential: &stored}, &presigner{}
		request := input("media", "x")
		request.Credential = registry.CredentialRead{Outcome: registry.CredentialUnreadable}

		_, err := service(reader, signing).Resolve(context.Background(), request)
		if !errors.Is(err, resolvers.ErrCredentialUnreadable) {
			t.Fatalf("err = %v, want ErrCredentialUnreadable", err)
		}
		if len(reader.reads) != 0 || len(signing.calls) != 0 {
			t.Fatalf("reads = %v, presigns = %d", reader.reads, len(signing.calls))
		}
	})

	t.Run("a template ignores an unreadable credential", func(t *testing.T) {
		reader, signing := &credentialReader{}, &presigner{}
		request := input("ut", "example-project", "f")
		request.Credential = registry.CredentialRead{Outcome: registry.CredentialUnreadable}

		if resolution := resolve(t, service(reader, signing), request); resolution.Outcome != resolvers.Resolved {
			t.Fatalf("outcome = %v", resolution.Outcome)
		}
	})
}

func TestAFaultIsAnErrorNotAnOutcome(t *testing.T) {
	fault := errors.New("fault")

	t.Run("the credential read fails", func(t *testing.T) {
		reader, signing := &credentialReader{err: fault}, &presigner{}
		if _, err := service(reader, signing).Resolve(context.Background(), input("media", "x")); !errors.Is(err, fault) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("the presign fails", func(t *testing.T) {
		reader, signing := &credentialReader{credential: &credential}, &presigner{err: fault}
		if _, err := service(reader, signing).Resolve(context.Background(), input("media", "x")); !errors.Is(err, fault) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestTheRetiredUploadThingKindResolvesLikeItsTemplate(t *testing.T) {
	retired := policy
	retired.Resolvers = []protocol.Resolver{
		{ID: "legacy", Type: protocol.ResolverUploadThing, AllowedProjectIDs: []string{"example-project"}},
	}
	request := input("legacy", "example-project", "file_9")
	request.Policy = retired
	resolving := service(&credentialReader{}, &presigner{})

	resolution := resolve(t, resolving, request)
	if resolution.Outcome != resolvers.Resolved || resolution.Locator != "https://example-project.ufs.sh/f/file_9" || resolution.SourceID != "legacy/example-project/file_9" {
		t.Fatalf("resolution = %+v", resolution)
	}

	request.Reference = []string{"other-project", "file_9"}
	if resolution := resolve(t, resolving, request); resolution.Outcome != resolvers.NotFound {
		t.Fatalf("a project outside the allowlist resolved: %+v", resolution)
	}
}

var signaturePattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func parse(t *testing.T, locator string) *url.URL {
	t.Helper()

	parsed, err := url.Parse(locator)
	if err != nil {
		t.Fatalf("the presigned locator does not parse: %v", err)
	}

	return parsed
}

// The pinned URLs were produced by the AWS SDK for JavaScript the Node Control
// presigns with: `getSignedUrl(new S3Client({ endpoint, region, forcePathStyle,
// credentials }), new GetObjectCommand({ Bucket, Key }), { expiresIn,
// signingDate: new Date("2026-09-09T12:00:00.000Z") })` for this file's
// resolver and credential.
func TestPresignS3SignsAGetUnderTheConfiguredAddressingStyle(t *testing.T) {
	resolver := policy.Resolvers[1]

	locator, err := resolvers.PresignS3(resolver, credential, "originals/file.one", lifetime, now)
	if err != nil {
		t.Fatal(err)
	}
	const wantPathStyle = "https://objects.example.test/example-bucket/originals/file.one?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Content-Sha256=UNSIGNED-PAYLOAD&X-Amz-Credential=AKIAEXAMPLE%2F20260909%2Fauto%2Fs3%2Faws4_request&X-Amz-Date=20260909T120000Z&X-Amz-Expires=600&X-Amz-Signature=f4cac6e20515f116f3c73c88b92f7df06d502e874ce2bc4a4e11565b37a93500&X-Amz-SignedHeaders=host&x-amz-checksum-mode=ENABLED&x-id=GetObject"
	if locator != wantPathStyle {
		t.Fatalf("path-style locator =\n%s\nwant\n%s", locator, wantPathStyle)
	}

	pathStyle := parse(t, locator)
	if origin := pathStyle.Scheme + "://" + pathStyle.Host; origin != "https://objects.example.test" {
		t.Fatalf("origin = %s", origin)
	}
	if pathStyle.Path != "/example-bucket/originals/file.one" {
		t.Fatalf("path = %s", pathStyle.Path)
	}
	query := pathStyle.Query()
	if query.Get("X-Amz-Expires") != "600" || !strings.Contains(query.Get("X-Amz-Credential"), "AKIAEXAMPLE") || !signaturePattern.MatchString(query.Get("X-Amz-Signature")) {
		t.Fatalf("query = %v", query)
	}
	if _, err := protocol.ValidateSourceLocator(locator, policy.AllowedSourceOrigins); err != nil {
		t.Fatalf("the presigned locator is outside the Space's allowlist: %v", err)
	}

	resolver.PathStyle = false
	locator, err = resolvers.PresignS3(resolver, credential, "originals/file.one", time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	const wantVirtual = "https://example-bucket.objects.example.test/originals/file.one?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Content-Sha256=UNSIGNED-PAYLOAD&X-Amz-Credential=AKIAEXAMPLE%2F20260909%2Fauto%2Fs3%2Faws4_request&X-Amz-Date=20260909T120000Z&X-Amz-Expires=60&X-Amz-Signature=3f181cecf2a26211808a0c213192dc8b7630ed4b4c0abcac0c3f8352f40ab20a&X-Amz-SignedHeaders=host&x-amz-checksum-mode=ENABLED&x-id=GetObject"
	if locator != wantVirtual {
		t.Fatalf("virtual-hosted locator =\n%s\nwant\n%s", locator, wantVirtual)
	}
}

func TestPresignS3SignsWithARotatedSecret(t *testing.T) {
	resolver := policy.Resolvers[1]
	signature := func(secretAccessKey string) string {
		t.Helper()

		locator, err := resolvers.PresignS3(
			resolver,
			registry.ResolverCredential{AccessKeyID: credential.AccessKeyID, SecretAccessKey: secretAccessKey},
			"originals/file.one", lifetime, now,
		)
		if err != nil {
			t.Fatal(err)
		}

		return parse(t, locator).Query().Get("X-Amz-Signature")
	}

	original := signature("secret")
	rotated := signature("rotated-secret")
	for index := range 40 {
		signature("other-" + string(rune('a'+index%26)))
	}

	if rotated == original {
		t.Fatal("a rotated secret signed like the old one")
	}
	if signature("secret") != original || signature("rotated-secret") != rotated {
		t.Fatal("the same secret did not sign the same way twice")
	}
}

func TestPresignS3RefusesAnEndpointItCannotSign(t *testing.T) {
	resolver := policy.Resolvers[1]
	resolver.Endpoint = "https://objects.example.test/%zz"

	if _, err := resolvers.PresignS3(resolver, credential, "originals/x", lifetime, now); !errors.Is(err, objectstore.ErrPresign) {
		t.Fatalf("err = %v, want ErrPresign", err)
	}
}

func TestTheServiceResolvesAnS3ReferenceEndToEnd(t *testing.T) {
	reader := &credentialReader{credential: &credential}
	resolving := resolvers.New(reader, resolvers.PresignS3)

	resolution := resolve(t, resolving, input("media", "file.one"))

	if resolution.Outcome != resolvers.Resolved || resolution.SourceID != "media/file.one" {
		t.Fatalf("resolution = %+v", resolution)
	}
	if !strings.HasPrefix(resolution.Locator, "https://objects.example.test/example-bucket/originals/file.one?") ||
		!strings.Contains(resolution.Locator, "X-Amz-Expires=600") || !strings.Contains(resolution.Locator, "X-Amz-Date=20260909T120000Z") {
		t.Fatalf("locator = %s", resolution.Locator)
	}
}

// The pinned URL was produced by the AWS SDK for JavaScript, as above, for the
// Media Store client of the Node Control's own test.
func TestMasterStoreCreatesABoundedReadOnlyPresignedGet(t *testing.T) {
	endpoint, err := url.Parse("https://account.r2.cloudflarestorage.com")
	if err != nil {
		t.Fatal(err)
	}
	store := resolvers.NewMasterStore(&objectstore.Client{
		Endpoint:        endpoint,
		Region:          "auto",
		Bucket:          "shutter-media",
		AccessKeyID:     "test-access-key",
		SecretAccessKey: "test-secret-key",
		Now:             func() time.Time { return now },
	})

	signed, err := store.PresignGet("masters/v1/space/fingerprint/video.webp")
	if err != nil {
		t.Fatal(err)
	}
	const want = "https://account.r2.cloudflarestorage.com/shutter-media/masters/v1/space/fingerprint/video.webp?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Content-Sha256=UNSIGNED-PAYLOAD&X-Amz-Credential=test-access-key%2F20260909%2Fauto%2Fs3%2Faws4_request&X-Amz-Date=20260909T120000Z&X-Amz-Expires=60&X-Amz-Signature=421389b81e0f2c95163ff4e993366a611f5e612cd85f0ed05392b0ddda483805&X-Amz-SignedHeaders=host&x-amz-checksum-mode=ENABLED&x-id=GetObject"
	if signed != want {
		t.Fatalf("signed =\n%s\nwant\n%s", signed, want)
	}

	parsed := parse(t, signed)
	if parsed.Path != "/shutter-media/masters/v1/space/fingerprint/video.webp" {
		t.Fatalf("path = %s", parsed.Path)
	}
	prefix := objectstore.SourcePrefix(endpoint, "shutter-media")
	if prefix != "https://account.r2.cloudflarestorage.com/shutter-media" || !strings.HasPrefix(signed, prefix+"/") {
		t.Fatalf("the signed URL is not under the Media Store prefix %s", prefix)
	}
	if parsed.Query().Get("X-Amz-Expires") != "60" || resolvers.MasterReadExpiry != time.Minute {
		t.Fatalf("expiry = %s", parsed.Query().Get("X-Amz-Expires"))
	}
	if !signaturePattern.MatchString(parsed.Query().Get("X-Amz-Signature")) {
		t.Fatalf("signature = %s", parsed.Query().Get("X-Amz-Signature"))
	}
}
