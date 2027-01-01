package gcs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

const testBucket = "test-bucket"

// fakeGCS is an in-memory stand-in for the GCS JSON API that only supports
// object deletion. Like the real service, it answers 404 for missing objects.
type fakeGCS struct {
	mu        sync.Mutex
	objects   map[string]bool
	forbidden map[string]bool
}

func (f *fakeGCS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key, ok := strings.CutPrefix(r.URL.Path, "/b/"+testBucket+"/o/")
	if r.Method != http.MethodDelete || !ok {
		http.Error(w, "unexpected request: "+r.Method+" "+r.URL.Path, http.StatusNotImplemented)
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case f.forbidden[key]:
		http.Error(w, "forbidden", http.StatusForbidden)
	case !f.objects[key]:
		http.Error(w, "no such object", http.StatusNotFound)
	default:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *fakeGCS) remaining() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.objects)
}

// newTestClient returns a Client connected to a fake server holding the given keys.
func newTestClient(t *testing.T, keys ...string) (*Client, *fakeGCS) {
	t.Helper()

	fake := &fakeGCS{objects: map[string]bool{}, forbidden: map[string]bool{}}
	for _, key := range keys {
		fake.objects[key] = true
	}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	client, err := storage.NewClient(context.Background(),
		option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("storage.NewClient() error = %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	return &Client{client: client, bucket: testBucket}, fake
}

func makeKeys(n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("projects/session-%02d.jsonl.age", i)
	}
	return keys
}

func assertForbidden(t *testing.T, err error) {
	t.Helper()
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) || apiErr.Code != http.StatusForbidden {
		t.Errorf("error = %v, want HTTP 403", err)
	}
}

func TestDeleteMissingKey(t *testing.T) {
	client, _ := newTestClient(t)

	if err := client.Delete(context.Background(), "missing.age"); err != nil {
		t.Errorf("Delete() of a missing key error = %v, want nil", err)
	}
}

func TestDeleteBatchMissingKeyDoesNotStopOthers(t *testing.T) {
	existing := makeKeys(40)
	client, fake := newTestClient(t, existing...)

	// The missing key goes first so its 404 arrives while most deletes are still queued.
	keys := append([]string{"missing.age"}, existing...)
	if err := client.DeleteBatch(context.Background(), keys); err != nil {
		t.Errorf("DeleteBatch() error = %v, want nil", err)
	}
	if n := fake.remaining(); n != 0 {
		t.Errorf("%d of %d existing objects were not deleted", n, len(existing))
	}
}

func TestDeleteBatchRepeated(t *testing.T) {
	keys := makeKeys(40)
	client, _ := newTestClient(t, keys...)

	if err := client.DeleteBatch(context.Background(), keys); err != nil {
		t.Fatalf("first DeleteBatch() error = %v, want nil", err)
	}
	if err := client.DeleteBatch(context.Background(), keys); err != nil {
		t.Errorf("repeated DeleteBatch() error = %v, want nil", err)
	}
}

func TestDeleteForbidden(t *testing.T) {
	client, fake := newTestClient(t)
	fake.forbidden["locked.age"] = true

	assertForbidden(t, client.Delete(context.Background(), "locked.age"))
}

func TestDeleteBatchForbidden(t *testing.T) {
	existing := makeKeys(5)
	client, fake := newTestClient(t, existing...)
	fake.forbidden["locked.age"] = true

	assertForbidden(t, client.DeleteBatch(context.Background(), append(existing, "locked.age")))
}
