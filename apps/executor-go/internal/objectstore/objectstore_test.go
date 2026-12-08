package objectstore

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The "PUT Object" example from the AWS Signature Version 4 documentation for S3.
func TestSignMatchesTheAWSDocumentedExample(t *testing.T) {
	body := []byte("Welcome to Amazon S3.")
	request, err := http.NewRequest(http.MethodPut, "https://examplebucket.s3.amazonaws.com/test%24file.text", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Date", "Fri, 24 May 2013 00:00:00 GMT")
	request.Header.Set("X-Amz-Storage-Class", "REDUCED_REDUNDANCY")

	client := &Client{
		Region:          "us-east-1",
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		Now:             func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) },
	}
	client.sign(request, "/test%24file.text", body)

	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=date;host;x-amz-content-sha256;x-amz-date;x-amz-storage-class, " +
		"Signature=98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd"
	if got := request.Header.Get("Authorization"); got != want {
		t.Fatalf("Authorization =\n%s\nwant\n%s", got, want)
	}
}

type recorded struct {
	method string
	path   string
	header http.Header
	body   string
}

func store(t *testing.T, answer func(call int, response http.ResponseWriter)) (*Client, *[]recorded) {
	t.Helper()
	var calls atomic.Int32
	requests := &[]recorded{}
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		*requests = append(*requests, recorded{request.Method, request.URL.EscapedPath(), request.Header, string(body)})
		answer(int(calls.Add(1)), response)
	}))
	t.Cleanup(server.Close)
	endpoint, _ := url.Parse(server.URL)
	previous := retryDelay
	retryDelay = time.Millisecond
	t.Cleanup(func() { retryDelay = previous })

	return &Client{
		Endpoint: endpoint, Region: "auto", Bucket: "media",
		AccessKeyID: "key", SecretAccessKey: "secret", HTTP: server.Client(),
	}, requests
}

func TestPutSendsASignedPathStyleRequestAndReturnsTheETag(t *testing.T) {
	client, requests := store(t, func(_ int, response http.ResponseWriter) {
		response.Header().Set("ETag", `"abc123"`)
	})

	etag, err := client.Put(context.Background(), "masters/v1/space one/hash+1/video.webp", []byte("webp"), "image/webp")
	if err != nil || etag != `"abc123"` {
		t.Fatalf("got %q, %v", etag, err)
	}

	sent := (*requests)[0]
	if sent.method != http.MethodPut || sent.path != "/media/masters/v1/space%20one/hash%2B1/video.webp" || sent.body != "webp" {
		t.Fatalf("sent %s %s %q", sent.method, sent.path, sent.body)
	}
	if sent.header.Get("Content-Type") != "image/webp" ||
		!strings.Contains(sent.header.Get("Authorization"), "SignedHeaders=content-type;host;x-amz-content-sha256;x-amz-date,") {
		t.Fatalf("headers %v", sent.header)
	}
}

func TestDeleteIfMatchSendsTheETagAsASignedPrecondition(t *testing.T) {
	client, requests := store(t, func(_ int, response http.ResponseWriter) {
		response.WriteHeader(http.StatusNoContent)
	})
	if err := client.DeleteIfMatch(context.Background(), "masters/a.webp", `"abc123"`); err != nil {
		t.Fatal(err)
	}

	sent := (*requests)[0]
	if sent.method != http.MethodDelete || sent.header.Get("If-Match") != `"abc123"` ||
		!strings.Contains(sent.header.Get("Authorization"), "SignedHeaders=host;if-match;") {
		t.Fatalf("sent %s with %v", sent.method, sent.header)
	}
}

func TestAStoreErrorIsRetriedOnlyWhenItCouldPass(t *testing.T) {
	client, requests := store(t, func(call int, response http.ResponseWriter) {
		if call < 3 {
			response.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	if _, err := client.Put(context.Background(), "a.webp", nil, "image/webp"); err != nil || len(*requests) != 3 {
		t.Fatalf("a transient failure: %v after %d requests", err, len(*requests))
	}

	client, requests = store(t, func(_ int, response http.ResponseWriter) {
		response.WriteHeader(http.StatusPreconditionFailed)
	})
	var status *StatusError
	err := client.DeleteIfMatch(context.Background(), "a.webp", `"stale"`)
	if !errors.As(err, &status) || status.Status != http.StatusPreconditionFailed || len(*requests) != 1 {
		t.Fatalf("a failed precondition: %v after %d requests", err, len(*requests))
	}
}

// Runs against a real S3-compatible store when SHUTTER_TEST_S3_ENDPOINT names one,
// with SHUTTER_TEST_S3_BUCKET, SHUTTER_TEST_S3_ACCESS_KEY_ID and SHUTTER_TEST_S3_SECRET_ACCESS_KEY.
func TestAgainstARealStore(t *testing.T) {
	endpoint, err := url.Parse(os.Getenv("SHUTTER_TEST_S3_ENDPOINT"))
	if err != nil || endpoint.Host == "" {
		t.Skip("SHUTTER_TEST_S3_ENDPOINT is not set")
	}

	region := os.Getenv("SHUTTER_TEST_S3_REGION")
	if region == "" {
		region = "auto"
	}
	client := &Client{
		Endpoint:        endpoint,
		Region:          region,
		Bucket:          os.Getenv("SHUTTER_TEST_S3_BUCKET"),
		AccessKeyID:     os.Getenv("SHUTTER_TEST_S3_ACCESS_KEY_ID"),
		SecretAccessKey: os.Getenv("SHUTTER_TEST_S3_SECRET_ACCESS_KEY"),
		HTTP:            http.DefaultClient,
	}
	key := "executor-go-test/space one/hash+1 (ü)/video.webp"

	first, err := client.Put(context.Background(), key, []byte("first"), "image/webp")
	if err != nil || first == "" {
		t.Fatalf("put: %q, %v", first, err)
	}
	second, err := client.Put(context.Background(), key, []byte("second attempt"), "image/webp")
	if err != nil || second == "" || second == first {
		t.Fatalf("second put: %q, %v", second, err)
	}

	var status *StatusError
	if err := client.DeleteIfMatch(context.Background(), key, first); !errors.As(err, &status) || status.Status != http.StatusPreconditionFailed {
		t.Fatalf("deleting with a stale ETag: %v, want 412", err)
	}
	if err := client.DeleteIfMatch(context.Background(), key, second); err != nil {
		t.Fatalf("deleting with the current ETag: %v", err)
	}
}
