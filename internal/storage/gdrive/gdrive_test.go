package gdrive

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/drive/v3"
	"google.golang.org/api/option"

	"github.com/tawanorg/claude-sync/internal/storage"
)

type fakeFile struct {
	id, name, mimeType, parent string
	data                       []byte
	modified                   time.Time
	seq                        int
}

// fakeDrive implements the subset of the Drive v3 API the adapter uses.
type fakeDrive struct {
	t        *testing.T
	mu       sync.Mutex
	files    map[string]*fakeFile
	seq      int
	pageSize int
	lists    int
	// resumable maps an upload session to its pending file and metadata.
	resumable     map[string]*fakeFile
	resumableUsed bool
	// fail, when set, may handle a request by writing an error response.
	fail func(w http.ResponseWriter, r *http.Request) bool
}

func newFakeDrive(t *testing.T) (*fakeDrive, *httptest.Server) {
	t.Helper()
	old := retryBaseDelay
	retryBaseDelay = time.Millisecond
	f := &fakeDrive{t: t, files: map[string]*fakeFile{}, resumable: map[string]*fakeFile{}, pageSize: 1000}
	srv := httptest.NewServer(f)
	t.Cleanup(func() { srv.Close(); retryBaseDelay = old })
	return f, srv
}

func testClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	svc, err := drive.NewService(context.Background(),
		option.WithHTTPClient(srv.Client()), option.WithEndpoint(srv.URL+"/drive/v3/"))
	if err != nil {
		t.Fatal(err)
	}
	return newClient(svc, "it's a folder")
}

func readyClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	c := testClient(t, srv)
	if ok, err := c.BucketExists(context.Background()); err != nil || !ok {
		t.Fatalf("BucketExists() = %v, %v", ok, err)
	}
	return c
}

func apiError(w http.ResponseWriter, code int, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":%q,"errors":[{"reason":%q}]}}`, code, reason, reason)
}

// put stores a file, assigning an ID on creation and bumping modifiedTime.
func (f *fakeDrive) put(file *fakeFile) *fakeFile {
	f.seq++
	if file.id == "" {
		file.id = "id" + strconv.Itoa(f.seq)
		file.seq = f.seq
	}
	file.modified = time.Date(2026, 1, 1, 0, 0, f.seq, 0, time.UTC)
	f.files[file.id] = file
	return file
}

func (f *fakeDrive) writeFile(w http.ResponseWriter, file *fakeFile) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(fileJSON(file))
}

func fileJSON(file *fakeFile) map[string]any {
	return map[string]any{
		"id": file.id, "name": file.name, "size": strconv.Itoa(len(file.data)),
		"modifiedTime": file.modified.Format(time.RFC3339Nano),
	}
}

var (
	nameRe   = regexp.MustCompile(`^name = '((?:[^'\\]|\\.)*)' and mimeType = '([^']+)' and trashed = false$`)
	parentRe = regexp.MustCompile(`^'([^']+)' in parents and mimeType != '([^']+)' and trashed = false$`)
	unescape = strings.NewReplacer(`\'`, `'`, `\\`, `\`)
)

func (f *fakeDrive) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil && f.fail(w, r) {
		return
	}

	isUpload := strings.HasPrefix(r.URL.Path, "/upload/")
	id := strings.Trim(strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/upload"), "/drive/v3/files"), "/")

	if session := r.URL.Query().Get("session"); session != "" {
		f.resumeUpload(w, r, session)
		return
	}
	if id != "" && f.files[id] == nil {
		apiError(w, http.StatusNotFound, "notFound")
		return
	}

	switch {
	case r.Method == http.MethodGet && id == "":
		f.list(w, r)
	case r.Method == http.MethodGet && r.URL.Query().Get("alt") == "media":
		_, _ = w.Write(f.files[id].data)
	case r.Method == http.MethodDelete:
		delete(f.files, id)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost || r.Method == http.MethodPatch:
		file := &fakeFile{}
		if id != "" {
			file = f.files[id]
		}
		var meta io.Reader = r.Body
		var media []byte
		if isUpload && r.URL.Query().Get("uploadType") == "multipart" {
			_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			mr := multipart.NewReader(r.Body, params["boundary"])
			part, err := mr.NextPart()
			if err != nil {
				f.t.Errorf("metadata part: %v", err)
				return
			}
			b, _ := io.ReadAll(part)
			meta = bytes.NewReader(b)
			if part, err = mr.NextPart(); err != nil {
				f.t.Errorf("media part: %v", err)
				return
			}
			media, _ = io.ReadAll(part)
		}
		var m drive.File
		_ = json.NewDecoder(meta).Decode(&m)
		if id == "" {
			file.name, file.mimeType = m.Name, m.MimeType
			if len(m.Parents) > 0 {
				file.parent = m.Parents[0]
			}
		}
		if isUpload && r.URL.Query().Get("uploadType") == "resumable" {
			f.resumableUsed = true
			session := strconv.Itoa(len(f.resumable) + 1)
			file.data = nil
			f.resumable[session] = file
			w.Header().Set("Location", "http://"+r.Host+"/upload/drive/v3/files?session="+session)
			return
		}
		file.data = media
		f.writeFile(w, f.put(file))
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}
}

func (f *fakeDrive) resumeUpload(w http.ResponseWriter, r *http.Request, session string) {
	file := f.resumable[session]
	b, _ := io.ReadAll(r.Body)
	file.data = append(file.data, b...)
	if strings.HasSuffix(r.Header.Get("Content-Range"), "/*") {
		w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(file.data)-1))
		w.Header().Set("X-Http-Status-Code-Override", "308")
		w.WriteHeader(http.StatusOK)
		return
	}
	f.writeFile(w, f.put(file))
}

func (f *fakeDrive) list(w http.ResponseWriter, r *http.Request) {
	f.lists++
	q := r.URL.Query().Get("q")
	var match func(*fakeFile) bool
	if m := nameRe.FindStringSubmatch(q); m != nil {
		match = func(x *fakeFile) bool { return x.name == unescape.Replace(m[1]) && x.mimeType == m[2] }
	} else if m := parentRe.FindStringSubmatch(q); m != nil {
		match = func(x *fakeFile) bool { return x.parent == m[1] && x.mimeType != m[2] }
	} else {
		f.t.Errorf("unexpected query %q", q)
		return
	}
	var found []*fakeFile
	for _, x := range f.files {
		if match(x) {
			found = append(found, x)
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].seq < found[j].seq })

	start, _ := strconv.Atoi(r.URL.Query().Get("pageToken"))
	end := min(start+f.pageSize, len(found))
	out := map[string]any{}
	files := []any{}
	for _, x := range found[start:end] {
		files = append(files, fileJSON(x))
	}
	out["files"] = files
	if end < len(found) {
		out["nextPageToken"] = strconv.Itoa(end)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (f *fakeDrive) named(name string) []*fakeFile {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*fakeFile
	for _, x := range f.files {
		if x.name == name {
			out = append(out, x)
		}
	}
	return out
}

func TestRoundTrip(t *testing.T) {
	ctx := context.Background()
	fake, srv := newFakeDrive(t)
	c := readyClient(t, srv)
	key := "projects/-home-o'brien/session.jsonl.age"

	for _, content := range []string{"one", "two"} {
		if err := c.Upload(ctx, key, []byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(fake.named(key)); n != 1 {
		t.Fatalf("overwriting produced %d files, want 1", n)
	}

	// A second device must find the same folder and content.
	other := readyClient(t, srv)
	data, err := other.Download(ctx, key)
	if err != nil || string(data) != "two" {
		t.Fatalf("Download() = %q, %v", data, err)
	}
	info, err := other.Head(ctx, key)
	if err != nil || info.Size != 3 || info.LastModified.IsZero() {
		t.Fatalf("Head() = %+v, %v", info, err)
	}

	if err := other.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := other.Delete(ctx, key); err != nil {
		t.Errorf("deleting a missing key should succeed, got %v", err)
	}
	if _, err := other.Download(ctx, key); err == nil || !strings.Contains(err.Error(), "object not found") {
		t.Errorf("Download() after delete error = %v", err)
	}
	if _, err := other.Head(ctx, key); err == nil {
		t.Error("Head() after delete should fail")
	}

	// The first client still has the deleted file indexed.
	if _, err := c.Download(ctx, key); err == nil || !strings.Contains(err.Error(), "object not found") {
		t.Errorf("stale Download() error = %v", err)
	}
	if err := c.Upload(ctx, key, []byte("three")); err != nil {
		t.Errorf("Upload() over a stale index entry: %v", err)
	}
	if n := len(fake.named(key)); n != 1 {
		t.Errorf("got %d files after stale upload, want 1", n)
	}
}

func TestListPrefixAndPagination(t *testing.T) {
	ctx := context.Background()
	fake, srv := newFakeDrive(t)
	fake.pageSize = 2
	c := readyClient(t, srv)
	for _, k := range []string{"projects/a", "projects/b", "projects/c", "agents/x", "projects-old"} {
		if err := c.Upload(ctx, k, []byte(k)); err != nil {
			t.Fatal(err)
		}
	}

	all, err := c.List(ctx, "")
	if err != nil || len(all) != 5 {
		t.Fatalf("List(\"\") = %d objects, %v; want 5", len(all), err)
	}
	some, err := c.List(ctx, "projects/")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, o := range some {
		keys = append(keys, o.Key)
	}
	if got := strings.Join(keys, ","); got != "projects/a,projects/b,projects/c" {
		t.Errorf("List(projects/) = %s", got)
	}

	if err := c.DeleteBatch(ctx, append(keys, "missing")); err != nil {
		t.Fatal(err)
	}
	if left, _ := c.List(ctx, ""); len(left) != 2 {
		t.Errorf("%d objects left after DeleteBatch, want 2", len(left))
	}
}

func TestConcurrentUploadsShareOneListing(t *testing.T) {
	ctx := context.Background()
	fake, srv := newFakeDrive(t)
	c := readyClient(t, srv)
	fake.lists = 0

	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.Upload(ctx, fmt.Sprintf("k%d", i), []byte("x")); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if fake.lists != 1 {
		t.Errorf("made %d list calls, want 1", fake.lists)
	}
	if objs, _ := c.List(ctx, ""); len(objs) != 20 {
		t.Errorf("stored %d objects, want 20", len(objs))
	}
}

func TestDuplicateKeys(t *testing.T) {
	ctx := context.Background()
	fake, srv := newFakeDrive(t)
	c := readyClient(t, srv)
	addDuplicates := func() {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		for _, data := range []string{"old", "new"} {
			fake.put(&fakeFile{name: "k", parent: c.folderID, data: []byte(data)})
		}
	}

	addDuplicates()
	objs, err := c.List(ctx, "")
	if err != nil || len(objs) != 1 {
		t.Fatalf("List() = %v, %v; want one object", objs, err)
	}
	if data, _ := c.Download(ctx, "k"); string(data) != "new" {
		t.Errorf("Download() = %q, want the newest copy", data)
	}
	if err := c.Upload(ctx, "k", []byte("newer")); err != nil {
		t.Fatal(err)
	}
	if n := len(fake.named("k")); n != 1 {
		t.Errorf("%d copies after upload, want 1", n)
	}

	addDuplicates()
	if _, err := c.List(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "k"); err != nil {
		t.Fatal(err)
	}
	if n := len(fake.named("k")); n != 0 {
		t.Errorf("%d copies after delete, want 0", n)
	}
}

func TestLargeUploadIsResumable(t *testing.T) {
	ctx := context.Background()
	fake, srv := newFakeDrive(t)
	c := readyClient(t, srv)
	data := bytes.Repeat([]byte("0123456789abcdef"), (2*uploadChunkSize+4096)/16)
	if err := c.Upload(ctx, "big", data); err != nil {
		t.Fatal(err)
	}
	if !fake.resumableUsed {
		t.Error("expected a resumable upload")
	}
	got, err := c.Download(ctx, "big")
	if err != nil || !bytes.Equal(got, data) {
		t.Errorf("downloaded %d bytes, err %v; want %d identical bytes", len(got), err, len(data))
	}
}

func TestMissingFolderIsAnError(t *testing.T) {
	ctx := context.Background()
	fake, srv := newFakeDrive(t)
	c := testClient(t, srv)
	if _, err := c.List(ctx, ""); err == nil || !strings.Contains(err.Error(), "claude-sync init") {
		t.Errorf("List() error = %v", err)
	}
	if err := c.Upload(ctx, "k", nil); err == nil {
		t.Error("Upload() should fail when the folder is missing")
	}
	if len(fake.files) != 0 {
		t.Error("the folder must only be created by BucketExists")
	}
}

func TestRetries(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name      string
		code      int
		reason    string
		retryable bool
	}{
		{"user rate limit", 403, "userRateLimitExceeded", true},
		{"too many requests", 429, "rateLimitExceeded", true},
		{"server error", 503, "backendError", true},
		{"quota full", 403, "storageQuotaExceeded", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake, srv := newFakeDrive(t)
			c := readyClient(t, srv)
			if _, err := c.List(ctx, ""); err != nil {
				t.Fatal(err)
			}
			failures := 0
			fake.fail = func(w http.ResponseWriter, r *http.Request) bool {
				if failures >= 2 {
					return false
				}
				failures++
				apiError(w, tt.code, tt.reason)
				return true
			}
			err := c.Upload(ctx, "k", []byte("payload"))
			if !tt.retryable {
				if err == nil || !strings.Contains(err.Error(), tt.reason) || failures != 1 {
					t.Errorf("Upload() error = %v after %d attempts, want immediate failure", err, failures)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			// The body must be resent in full on retry.
			if data, _ := c.Download(ctx, "k"); string(data) != "payload" {
				t.Errorf("stored %q after retry", data)
			}
		})
	}
}

func TestRegistered(t *testing.T) {
	store, err := storage.New(&storage.StorageConfig{
		Provider: storage.ProviderGDrive, Bucket: "claude-sync",
		OAuthClientID: "id", OAuthClientSecret: "secret", OAuthRefreshToken: "token",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store.(*Client); !ok {
		t.Errorf("storage.New() returned %T", store)
	}
}

func TestAPIDisabled(t *testing.T) {
	fake, srv := newFakeDrive(t)
	c := testClient(t, srv)
	if _, err := c.List(context.Background(), ""); err == nil || IsAPIDisabled(err) {
		t.Errorf("a missing folder must not look like a disabled API: %v", err)
	}
	fake.fail = func(w http.ResponseWriter, r *http.Request) bool {
		apiError(w, http.StatusForbidden, "accessNotConfigured")
		return true
	}
	if _, err := c.List(context.Background(), ""); !IsAPIDisabled(err) {
		t.Errorf("disabled API not recognized: %v", err)
	}
	if IsAPIDisabled(nil) {
		t.Error("nil error reported as disabled API")
	}

	const page = "https://console.developers.google.com/apis/api/drive.googleapis.com/overview?project=123456"
	for _, id := range []string{"123456-abc.apps.googleusercontent.com", "123456.apps.googleusercontent.com"} {
		if got := EnableAPIURL(id); got != page {
			t.Errorf("EnableAPIURL(%q) = %s", id, got)
		}
	}
}
