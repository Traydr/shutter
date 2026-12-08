package objectstore

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}

	return parsed
}

// The expected URLs were produced by the AWS SDK for JavaScript that the Node
// Control presigns with (@aws-sdk/client-s3 and @aws-sdk/s3-request-presigner
// 3.1185): `getSignedUrl(new S3Client({ endpoint, region, forcePathStyle,
// credentials }), new GetObjectCommand({ Bucket, Key }), { expiresIn,
// signingDate: new Date("2026-01-02T03:04:05.000Z") })` with the documentation
// credentials below. They pin the path encoding, the query parameters and
// their order, and the signature.
func TestPresignGetMatchesTheAWSSDK(t *testing.T) {
	cases := []struct {
		name      string
		endpoint  string
		region    string
		pathStyle bool
		bucket    string
		key       string
		expires   time.Duration
		want      string
	}{
		{
			name: "path-style", endpoint: "https://account.r2.cloudflarestorage.com", region: "auto", pathStyle: true,
			bucket: "shutter-media", key: "masters/v1/example-private/47DEQpj8HBSa-_TImW-5JCeuQeRkm5NMpJWZG3hSuFU/video.webp",
			expires: 60 * time.Second,
			want: "https://account.r2.cloudflarestorage.com/shutter-media/masters/v1/example-private/47DEQpj8HBSa-_TImW-5JCeuQeRkm5NMpJWZG3hSuFU/video.webp" +
				"?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Content-Sha256=UNSIGNED-PAYLOAD" +
				"&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20260102%2Fauto%2Fs3%2Faws4_request&X-Amz-Date=20260102T030405Z&X-Amz-Expires=60" +
				"&X-Amz-Signature=0d3dc177e2ce50d843f9b1455a504e39c6addce319e8eddfc83e83aa3927f67b" +
				"&X-Amz-SignedHeaders=host&x-amz-checksum-mode=ENABLED&x-id=GetObject",
		},
		{
			name: "virtual-hosted", endpoint: "https://s3.eu-central-1.amazonaws.com", region: "eu-central-1", pathStyle: false,
			bucket: "customer-uploads", key: "uploads/2026/report final.pdf", expires: 600 * time.Second,
			want: "https://customer-uploads.s3.eu-central-1.amazonaws.com/uploads/2026/report%20final.pdf" +
				"?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Content-Sha256=UNSIGNED-PAYLOAD" +
				"&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20260102%2Feu-central-1%2Fs3%2Faws4_request&X-Amz-Date=20260102T030405Z&X-Amz-Expires=600" +
				"&X-Amz-Signature=4890644ab27062490986b46077b56821121a1a565ff0e7589e7570565f8f16eb" +
				"&X-Amz-SignedHeaders=host&x-amz-checksum-mode=ENABLED&x-id=GetObject",
		},
		{
			name: "special characters and a port", endpoint: "https://objects.example.test:8443", region: "us-east-1", pathStyle: true,
			bucket: "bucket.with.dots", key: "a b/c+d/e~f/g*h/(i)'j!/k@l:m,n;o=p&q$r/ü.jpg", expires: time.Hour,
			want: "https://objects.example.test:8443/bucket.with.dots/a%20b/c%2Bd/e~f/g%2Ah/%28i%29%27j%21/k%40l%3Am%2Cn%3Bo%3Dp%26q%24r/%C3%BC.jpg" +
				"?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Content-Sha256=UNSIGNED-PAYLOAD" +
				"&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20260102%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20260102T030405Z&X-Amz-Expires=3600" +
				"&X-Amz-Signature=46494e72746155439efd1ece7c282eb90364c9495591bcf547d12409ceb893c8" +
				"&X-Amz-SignedHeaders=host&x-amz-checksum-mode=ENABLED&x-id=GetObject",
		},
		{
			name: "endpoint with a path", endpoint: "https://storage.example.test/base/", region: "auto", pathStyle: true,
			bucket: "media", key: "one/two.webp", expires: 60 * time.Second,
			want: "https://storage.example.test/base/media/one/two.webp" +
				"?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Content-Sha256=UNSIGNED-PAYLOAD" +
				"&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20260102%2Fauto%2Fs3%2Faws4_request&X-Amz-Date=20260102T030405Z&X-Amz-Expires=60" +
				"&X-Amz-Signature=9eba74e9fa768a8a13cbb548a3934ad6d7ba0f34f555cbdb2c8768f41e92b3b9" +
				"&X-Amz-SignedHeaders=host&x-amz-checksum-mode=ENABLED&x-id=GetObject",
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got, err := PresignGet(GetPresign{
				Endpoint: mustURL(t, test.endpoint), Region: test.region, Bucket: test.bucket, PathStyle: test.pathStyle,
				AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
				Key: test.key, Expires: test.expires, At: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
			})
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("got\n%s\nwant\n%s", got, test.want)
			}
		})
	}
}

func TestClientPresignGetIsPathStyleAtTheClientsClockAndDefaultsTheRegion(t *testing.T) {
	client := &Client{
		Endpoint: mustURL(t, "https://account.r2.cloudflarestorage.com:443"), Bucket: "shutter-media",
		AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		Now: func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) },
	}

	got, err := client.PresignGet("masters/v1/example-private/47DEQpj8HBSa-_TImW-5JCeuQeRkm5NMpJWZG3hSuFU/video.webp", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// The first vector above: an empty region signs as "auto", and the default
	// port is not part of the host a client sends.
	if !strings.HasPrefix(got, "https://account.r2.cloudflarestorage.com/shutter-media/masters/") ||
		!strings.Contains(got, "X-Amz-Signature=0d3dc177e2ce50d843f9b1455a504e39c6addce319e8eddfc83e83aa3927f67b") {
		t.Fatalf("got %s", got)
	}
}

func TestPresignGetRefusesUnusableInput(t *testing.T) {
	valid := GetPresign{
		Endpoint: mustURL(t, "https://store.example.test"), Bucket: "media", PathStyle: true,
		AccessKeyID: "key", SecretAccessKey: "secret", Key: "a", Expires: time.Minute, At: time.Unix(0, 0),
	}
	if _, err := PresignGet(valid); err != nil {
		t.Fatal(err)
	}

	broken := map[string]func(*GetPresign){
		"no endpoint":      func(input *GetPresign) { input.Endpoint = nil },
		"not http":         func(input *GetPresign) { input.Endpoint = mustURL(t, "ftp://store.example.test") },
		"no bucket":        func(input *GetPresign) { input.Bucket = "" },
		"no key":           func(input *GetPresign) { input.Key = "" },
		"no credential":    func(input *GetPresign) { input.SecretAccessKey = "" },
		"under a second":   func(input *GetPresign) { input.Expires = 500 * time.Millisecond },
		"over seven days":  func(input *GetPresign) { input.Expires = MaxPresignLifetime + time.Second },
		"negative expires": func(input *GetPresign) { input.Expires = -time.Minute },
	}
	for name, breakIt := range broken {
		input := valid
		breakIt(&input)
		if _, err := PresignGet(input); !errors.Is(err, ErrPresign) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestSourcePrefixIsTheEndpointFollowedByTheBucket(t *testing.T) {
	cases := map[string]string{
		"https://account.r2.cloudflarestorage.com":      "https://account.r2.cloudflarestorage.com/shutter-media",
		"https://Account.R2.cloudflarestorage.com:443/": "https://account.r2.cloudflarestorage.com/shutter-media",
		"https://storage.example.test:8443/base//":      "https://storage.example.test:8443/base/shutter-media",
	}
	for endpoint, want := range cases {
		if got := SourcePrefix(mustURL(t, endpoint), "shutter-media"); got != want {
			t.Errorf("SourcePrefix(%q) = %q, want %q", endpoint, got, want)
		}
	}
}

// The "GET Bucket (List Objects)" and "GET Bucket Lifecycle" examples from the
// AWS Signature Version 4 documentation for S3: a query with values, and a
// subresource without one.
func TestSignQueryMatchesTheAWSDocumentedExamples(t *testing.T) {
	cases := []struct {
		query     map[string]string
		canonical string
		signature string
	}{
		{
			map[string]string{"prefix": "J", "max-keys": "2"}, "max-keys=2&prefix=J",
			"34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7",
		},
		{
			map[string]string{"lifecycle": ""}, "lifecycle=",
			"fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543",
		},
	}

	for _, test := range cases {
		canonical := canonicalQueryString(test.query)
		if canonical != test.canonical {
			t.Fatalf("canonical query = %q, want %q", canonical, test.canonical)
		}

		request, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/?"+canonical, nil)
		if err != nil {
			t.Fatal(err)
		}
		client := &Client{
			Region: "us-east-1", AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			Now: func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) },
		}
		client.signQuery(request, "/", canonical, nil)

		want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
			"SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=" + test.signature
		if got := request.Header.Get("Authorization"); got != want {
			t.Fatalf("Authorization =\n%s\nwant\n%s", got, want)
		}
	}
}

func TestCanonicalQuerySortsByNameAndEncodesEveryReservedByte(t *testing.T) {
	got := canonicalQueryString(map[string]string{
		"a-b": "2", "a": "1", "prefix": "cache/v1/public/space/a b+c=/", "continuation-token": "1/x==",
	})
	want := "a=1&a-b=2&continuation-token=1%2Fx%3D%3D&prefix=cache%2Fv1%2Fpublic%2Fspace%2Fa%20b%2Bc%3D%2F"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestListSendsASignedBucketRequestAndReadsOnePage(t *testing.T) {
	var queries []string
	client, requests := store(t, func(call int, response http.ResponseWriter) {
		response.Header().Set("Content-Type", "application/xml")
		if call == 1 {
			fmt.Fprint(response, `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>media</Name><Prefix>masters/v1/space/hash/</Prefix>
<IsTruncated>true</IsTruncated><NextContinuationToken>1/token==</NextContinuationToken>
<Contents><Key>masters/v1/space/hash/video.webp</Key><Size>4</Size></Contents>
<Contents><Key>masters/v1/space/hash/a&amp;b.webp</Key></Contents><Contents><Size>1</Size></Contents></ListBucketResult>`)

			return
		}
		fmt.Fprint(response, `<ListBucketResult><IsTruncated>false</IsTruncated><KeyCount>0</KeyCount></ListBucketResult>`)
	})
	client.HTTP.Transport = recordQuery(client.HTTP.Transport, &queries)

	first, err := client.List(context.Background(), "masters/v1/space/hash/", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(first.Keys, ",") != "masters/v1/space/hash/video.webp,masters/v1/space/hash/a&b.webp" || first.NextToken != "1/token==" {
		t.Fatalf("first page = %+v", first)
	}

	second, err := client.List(context.Background(), "masters/v1/space/hash/", first.NextToken)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Keys) != 0 || second.NextToken != "" {
		t.Fatalf("second page = %+v", second)
	}

	wantQueries := []string{
		"list-type=2&prefix=masters%2Fv1%2Fspace%2Fhash%2F",
		"continuation-token=1%2Ftoken%3D%3D&list-type=2&prefix=masters%2Fv1%2Fspace%2Fhash%2F",
	}
	if strings.Join(queries, " ") != strings.Join(wantQueries, " ") {
		t.Fatalf("queries = %q", queries)
	}
	for _, request := range *requests {
		if request.method != http.MethodGet || request.path != "/media" {
			t.Errorf("request = %s %s", request.method, request.path)
		}
		if !strings.Contains(request.header.Get("Authorization"), "SignedHeaders=host;x-amz-content-sha256;x-amz-date") {
			t.Errorf("Authorization = %q", request.header.Get("Authorization"))
		}
	}
}

type queryRecorder struct {
	next    http.RoundTripper
	queries *[]string
}

func (recorder queryRecorder) RoundTrip(request *http.Request) (*http.Response, error) {
	*recorder.queries = append(*recorder.queries, request.URL.RawQuery)

	return recorder.next.RoundTrip(request)
}

func recordQuery(next http.RoundTripper, queries *[]string) http.RoundTripper {
	if next == nil {
		next = http.DefaultTransport
	}

	return queryRecorder{next: next, queries: queries}
}

func TestListRefusesATruncatedPageWithoutATokenAndAMalformedAnswer(t *testing.T) {
	client, _ := store(t, func(call int, response http.ResponseWriter) {
		switch call {
		case 1:
			fmt.Fprint(response, `<ListBucketResult><IsTruncated>true</IsTruncated><Contents><Key>a</Key></Contents></ListBucketResult>`)
		case 2:
			fmt.Fprint(response, `<Error><Code>InternalError</Code></Error>`)
		default:
			fmt.Fprint(response, `not xml`)
		}
	})

	if _, err := client.List(context.Background(), "p/", ""); !errors.Is(err, ErrPagination) {
		t.Fatalf("truncated without a token: %v", err)
	}
	if _, err := client.List(context.Background(), "p/", ""); !errors.Is(err, ErrAnswerMalformed) {
		t.Fatalf("an error document answered with 200: %v", err)
	}
	if _, err := client.List(context.Background(), "p/", ""); !errors.Is(err, ErrAnswerMalformed) {
		t.Fatalf("not XML: %v", err)
	}
}

func TestListRetriesAServerErrorAndGivesUpOnARefusal(t *testing.T) {
	client, requests := store(t, func(call int, response http.ResponseWriter) {
		if call == 1 {
			response.WriteHeader(http.StatusServiceUnavailable)

			return
		}
		if call == 2 {
			fmt.Fprint(response, `<ListBucketResult><Contents><Key>a</Key></Contents></ListBucketResult>`)

			return
		}
		response.WriteHeader(http.StatusForbidden)
	})

	page, err := client.List(context.Background(), "p/", "")
	if err != nil || len(page.Keys) != 1 {
		t.Fatalf("got %+v, %v", page, err)
	}

	var status *StatusError
	if _, err := client.List(context.Background(), "p/", ""); !errors.As(err, &status) || status.Status != http.StatusForbidden {
		t.Fatalf("got %v", err)
	}
	if len(*requests) != 3 {
		t.Fatalf("sent %d requests", len(*requests))
	}
}

func TestDeleteObjectsSendsAQuietSignedBatchAndReportsEachFailure(t *testing.T) {
	var queries []string
	client, requests := store(t, func(_ int, response http.ResponseWriter) {
		fmt.Fprint(response, `<?xml version="1.0" encoding="UTF-8"?>
<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Error><Key>cache/b&lt;1&gt;.webp</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error></DeleteResult>`)
	})
	client.HTTP.Transport = recordQuery(client.HTTP.Transport, &queries)

	failures, err := client.DeleteObjects(context.Background(), []string{"cache/a.webp", "cache/b<1>.webp"})
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) != 1 || failures[0] != (DeleteFailure{Key: "cache/b<1>.webp", Code: "AccessDenied"}) {
		t.Fatalf("failures = %+v", failures)
	}

	request := (*requests)[0]
	wantBody := `<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
		`<Delete xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Object><Key>cache/a.webp</Key></Object>` +
		`<Object><Key>cache/b&lt;1&gt;.webp</Key></Object><Quiet>true</Quiet></Delete>`
	if request.body != wantBody {
		t.Fatalf("body =\n%s\nwant\n%s", request.body, wantBody)
	}
	digest := md5.Sum([]byte(wantBody))
	if got := request.header.Get("Content-MD5"); got != base64.StdEncoding.EncodeToString(digest[:]) {
		t.Fatalf("Content-MD5 = %q", got)
	}
	if request.method != http.MethodPost || request.path != "/media" || queries[0] != "delete=" {
		t.Fatalf("request = %s %s?%s", request.method, request.path, queries[0])
	}
	if !strings.Contains(request.header.Get("Authorization"), "SignedHeaders=content-md5;content-type;host;x-amz-content-sha256;x-amz-date") {
		t.Fatalf("Authorization = %q", request.header.Get("Authorization"))
	}
}

func TestDeleteObjectsSplitsBatchesAndAcceptsAnEmptyAnswer(t *testing.T) {
	client, requests := store(t, func(call int, response http.ResponseWriter) {
		if call == 1 {
			fmt.Fprint(response, `<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></DeleteResult>`)
		}
	})

	keys := make([]string, 1001)
	for index := range keys {
		keys[index] = fmt.Sprintf("cache/%04d.webp", index)
	}

	failures, err := client.DeleteObjects(context.Background(), keys)
	if err != nil || len(failures) != 0 {
		t.Fatalf("got %+v, %v", failures, err)
	}
	if len(*requests) != 2 {
		t.Fatalf("sent %d requests", len(*requests))
	}
	if first, second := strings.Count((*requests)[0].body, "<Object>"), strings.Count((*requests)[1].body, "<Object>"); first != 1000 || second != 1 {
		t.Fatalf("batches of %d and %d", first, second)
	}

	none, err := client.DeleteObjects(context.Background(), nil)
	if err != nil || len(none) != 0 || len(*requests) != 2 {
		t.Fatalf("an empty delete sent a request: %+v, %v", none, err)
	}
}

func TestDeleteObjectsFailsWhenTheStoreRefusesTheRequest(t *testing.T) {
	client, _ := store(t, func(_ int, response http.ResponseWriter) {
		response.WriteHeader(http.StatusForbidden)
	})

	var status *StatusError
	if _, err := client.DeleteObjects(context.Background(), []string{"a"}); !errors.As(err, &status) || status.Status != http.StatusForbidden {
		t.Fatalf("got %v", err)
	}
}

func TestBucketCallsStopWhenTheCallersContextEnds(t *testing.T) {
	release := make(chan struct{})
	client, _ := store(t, func(_ int, _ http.ResponseWriter) { <-release })
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	if _, err := client.List(ctx, "p/", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}
