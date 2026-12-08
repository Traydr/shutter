package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	"shutter/internal/objectstore"
	"shutter/internal/purge"
)

// fakeBucket is an S3 endpoint holding one bucket's keys. It refuses to delete
// the keys in locked.
type fakeBucket struct {
	mutex   sync.Mutex
	keys    []string
	locked  map[string]bool
	pageLen int
	lists   []string
}

func (bucket *fakeBucket) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	bucket.mutex.Lock()
	defer bucket.mutex.Unlock()

	query := request.URL.Query()
	switch {
	case request.Method == http.MethodGet && query.Get("list-type") == "2":
		bucket.lists = append(bucket.lists, query.Get("continuation-token"))

		matching := []string{}
		for _, key := range bucket.keys {
			if strings.HasPrefix(key, query.Get("prefix")) && key > query.Get("continuation-token") {
				matching = append(matching, key)
			}
		}

		truncated := len(matching) > bucket.pageLen
		if truncated {
			matching = matching[:bucket.pageLen]
		}
		fmt.Fprintf(response, `<ListBucketResult><IsTruncated>%t</IsTruncated>`, truncated)
		if truncated {
			fmt.Fprintf(response, `<NextContinuationToken>%s</NextContinuationToken>`, matching[len(matching)-1])
		}
		for _, key := range matching {
			fmt.Fprintf(response, `<Contents><Key>%s</Key></Contents>`, key)
		}
		fmt.Fprint(response, `</ListBucketResult>`)
	case request.Method == http.MethodPost && query.Has("delete"):
		body, _ := io.ReadAll(request.Body)
		fmt.Fprint(response, `<DeleteResult>`)

		kept := []string{}
		for _, key := range bucket.keys {
			named := strings.Contains(string(body), "<Key>"+key+"</Key>")
			switch {
			case named && bucket.locked[key]:
				fmt.Fprintf(response, `<Error><Key>%s</Key><Code>AccessDenied</Code><Message>secret reason</Message></Error>`, key)
				kept = append(kept, key)
			case !named:
				kept = append(kept, key)
			}
		}
		bucket.keys = kept
		fmt.Fprint(response, `</DeleteResult>`)
	default:
		response.WriteHeader(http.StatusBadRequest)
	}
}

func (bucket *fakeBucket) remaining() []string {
	bucket.mutex.Lock()
	defer bucket.mutex.Unlock()

	return append([]string{}, bucket.keys...)
}

func mediaStoreOn(t *testing.T, bucket *fakeBucket) mediaStore {
	t.Helper()

	server := httptest.NewServer(bucket)
	t.Cleanup(server.Close)
	endpoint, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	return mediaStore{client: &objectstore.Client{
		Endpoint:        endpoint,
		Region:          "auto",
		Bucket:          "media",
		AccessKeyID:     "access",
		SecretAccessKey: "secret",
		HTTP:            server.Client(),
	}}
}

func TestMediaStoreListsAPrefixPageByPage(t *testing.T) {
	bucket := &fakeBucket{keys: []string{"cache/a", "cache/b", "cache/c", "masters/a"}, pageLen: 2}
	store := mediaStoreOn(t, bucket)
	ctx := context.Background()

	first, err := store.List(ctx, "cache/", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := (purge.ObjectPage{Keys: []string{"cache/a", "cache/b"}, Truncated: true, NextContinuation: "cache/b"}); !reflect.DeepEqual(first, want) {
		t.Fatalf("first page %+v", first)
	}

	last, err := store.List(ctx, "cache/", first.NextContinuation)
	if err != nil {
		t.Fatal(err)
	}
	if want := (purge.ObjectPage{Keys: []string{"cache/c"}}); !reflect.DeepEqual(last, want) {
		t.Fatalf("last page %+v", last)
	}
	if !reflect.DeepEqual(bucket.lists, []string{"", "cache/b"}) {
		t.Errorf("continuations sent: %v", bucket.lists)
	}
}

func TestMediaStoreDeleteFailsWhenTheStoreRefusesAnyKey(t *testing.T) {
	bucket := &fakeBucket{keys: []string{"cache/a", "cache/b", "cache/c"}, locked: map[string]bool{"cache/b": true}, pageLen: 10}
	store := mediaStoreOn(t, bucket)
	ctx := context.Background()

	err := store.Delete(ctx, []string{"cache/a", "cache/b"})
	var refused *RefusedDeletionError
	if !errors.As(err, &refused) || refused.Count != 1 {
		t.Fatalf("a refused key was reported as %v", err)
	}
	// The error carries a count: no key, and nothing the store said.
	if message := err.Error(); strings.Contains(message, "cache/b") || strings.Contains(message, "secret reason") || strings.Contains(message, "AccessDenied") {
		t.Errorf("the error repeats the store's answer: %q", message)
	}
	if !reflect.DeepEqual(bucket.remaining(), []string{"cache/b", "cache/c"}) {
		t.Errorf("keys left: %v", bucket.remaining())
	}

	if err := store.Delete(ctx, []string{"cache/c", "cache/never-existed"}); err != nil {
		t.Fatalf("deleting keys the store accepts: %v", err)
	}
	if !reflect.DeepEqual(bucket.remaining(), []string{"cache/b"}) {
		t.Errorf("keys left: %v", bucket.remaining())
	}
}

func TestMediaStoreFailsWhenTheStoreCannotBeReached(t *testing.T) {
	bucket := &fakeBucket{pageLen: 10}
	store := mediaStoreOn(t, bucket)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.List(cancelled, "cache/", ""); err == nil {
		t.Error("a listing on a cancelled context succeeded")
	}
	if err := store.Delete(cancelled, []string{"cache/a"}); err == nil {
		t.Error("a deletion on a cancelled context succeeded")
	}
}

// A Source Purge empties a prefix through the adapter, page by page.
func TestSourcePurgeEmptiesTheMediaStoreThroughTheAdapter(t *testing.T) {
	bucket := &fakeBucket{pageLen: 2}
	for index := range 5 {
		bucket.keys = append(bucket.keys, fmt.Sprintf("other/%d", index))
	}
	store := mediaStoreOn(t, bucket)
	ctx := context.Background()

	continuation := ""
	deleted := 0
	for {
		page, err := store.List(ctx, "other/", continuation)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Delete(ctx, page.Keys); err != nil {
			t.Fatal(err)
		}
		deleted += len(page.Keys)
		if !page.Truncated {
			break
		}
		continuation = page.NextContinuation
	}
	if deleted != 5 || len(bucket.remaining()) != 0 {
		t.Errorf("deleted %d, left %v", deleted, bucket.remaining())
	}
}
