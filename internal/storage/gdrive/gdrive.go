// Package gdrive implements the storage.Storage interface on top of Google Drive.
//
// Drive is not a key/value store: files are addressed by opaque IDs and several
// files in one folder may share a name. This adapter keeps every object as a
// direct child of a single folder, uses the full storage key as the file name,
// and maintains an in-memory key -> file index so each key maps to one object.
package gdrive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/sync/errgroup"
	"google.golang.org/api/drive/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"github.com/tawanorg/claude-sync/internal/storage"
)

const (
	folderMimeType = "application/vnd.google-apps.folder"
	fileFields     = "id,name,size,modifiedTime,md5Checksum"

	// Drive accepts at most 5MB in a single multipart upload; anything larger
	// goes through the resumable protocol in chunks of this size.
	uploadChunkSize = 5 * 1024 * 1024

	deleteConcurrency = 5
	maxAttempts       = 6
)

// retryBaseDelay is the first backoff delay; it doubles on each attempt.
// It is a variable so tests can shorten it.
var retryBaseDelay = time.Second

func init() {
	storage.NewGDrive = New
}

// Client implements the storage.Storage interface for Google Drive.
type Client struct {
	svc        *drive.Service
	folderName string

	// mu guards the lazily resolved folder ID and file index. It is held while
	// they load so concurrent workers share a single lookup.
	mu       sync.Mutex
	folderID string
	// index maps each key to its Drive files, newest first. There is normally
	// one, but two devices creating the same key at once can leave duplicates.
	index map[string][]*drive.File
}

// New creates a new Google Drive storage client.
func New(cfg *storage.StorageConfig) (storage.Storage, error) {
	ctx := context.Background()
	httpClient := oauthConfig(cfg.OAuthClientID, cfg.OAuthClientSecret, "").
		Client(ctx, &oauth2.Token{RefreshToken: cfg.OAuthRefreshToken})

	svc, err := drive.NewService(ctx, option.WithHTTPClient(httpClient))
	if err != nil {
		return nil, fmt.Errorf("failed to create Google Drive client: %w", err)
	}
	return newClient(svc, cfg.Bucket), nil
}

func newClient(svc *drive.Service, folderName string) *Client {
	return &Client{svc: svc, folderName: folderName}
}

// Upload stores data with the given key, replacing any existing content.
func (c *Client) Upload(ctx context.Context, key string, data []byte) error {
	files, err := c.lookup(ctx, key)
	if err != nil {
		return fmt.Errorf("failed to upload %s: %w", key, err)
	}

	var uploaded *drive.File
	if len(files) > 0 {
		err = withRetry(ctx, func() (err error) {
			uploaded, err = c.svc.Files.Update(files[0].Id, &drive.File{}).
				Media(bytes.NewReader(data), mediaOptions()...).
				Fields(fileFields).Context(ctx).Do()
			return err
		})
		if err != nil && !isNotFound(err) {
			return fmt.Errorf("failed to upload %s: %w", key, err)
		}
	}

	// No existing file, or it was deleted since the index was loaded.
	if uploaded == nil || err != nil {
		folderID, ferr := c.folder(ctx)
		if ferr != nil {
			return fmt.Errorf("failed to upload %s: %w", key, ferr)
		}
		err = withRetry(ctx, func() (err error) {
			uploaded, err = c.svc.Files.Create(&drive.File{Name: key, Parents: []string{folderID}}).
				Media(bytes.NewReader(data), mediaOptions()...).
				Fields(fileFields).Context(ctx).Do()
			return err
		})
		if err != nil {
			return fmt.Errorf("failed to upload %s: %w", key, err)
		}
	}

	// Clean up superseded duplicates. The copy just written is the newest, so
	// it wins regardless; any that fail to delete are retried next upload.
	current := []*drive.File{uploaded}
	for _, f := range files {
		if f.Id == uploaded.Id {
			continue
		}
		if err := c.deleteFile(ctx, f.Id); err != nil {
			current = append(current, f)
		}
	}
	c.setIndex(key, current)
	return nil
}

func mediaOptions() []googleapi.MediaOption {
	return []googleapi.MediaOption{
		googleapi.ContentType("application/octet-stream"),
		googleapi.ChunkSize(uploadChunkSize),
	}
}

// Download retrieves data for the given key.
func (c *Client) Download(ctx context.Context, key string) ([]byte, error) {
	files, err := c.lookup(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("failed to download %s: %w", key, err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("object not found: %s", key)
	}

	var data []byte
	err = withRetry(ctx, func() error {
		resp, err := c.svc.Files.Get(files[0].Id).Context(ctx).Download()
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()

		// Limit download size to prevent memory exhaustion
		data, err = io.ReadAll(io.LimitReader(resp.Body, storage.MaxDownloadSize+1))
		return err
	})
	if err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("object not found: %s", key)
		}
		return nil, fmt.Errorf("failed to download %s: %w", key, err)
	}
	if int64(len(data)) > storage.MaxDownloadSize {
		return nil, fmt.Errorf("file %s exceeds maximum download size of %d bytes", key, storage.MaxDownloadSize)
	}
	return data, nil
}

// Delete permanently removes the object with the given key. Deleting a key
// that does not exist is not an error.
func (c *Client) Delete(ctx context.Context, key string) error {
	files, err := c.lookup(ctx, key)
	if err != nil {
		return fmt.Errorf("failed to delete %s: %w", key, err)
	}
	// Remove duplicates too, or an older copy would reappear in List.
	for _, f := range files {
		if err := c.deleteFile(ctx, f.Id); err != nil {
			return fmt.Errorf("failed to delete %s: %w", key, err)
		}
	}
	c.setIndex(key, nil)
	return nil
}

// DeleteBatch removes multiple objects concurrently.
func (c *Client) DeleteBatch(ctx context.Context, keys []string) error {
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(deleteConcurrency)
	for _, key := range keys {
		g.Go(func() error { return c.Delete(ctx, key) })
	}
	return g.Wait()
}

// List returns all objects whose key starts with prefix.
func (c *Client) List(ctx context.Context, prefix string) ([]storage.ObjectInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Always refetch: callers list to observe changes from other devices.
	if err := c.loadIndexLocked(ctx); err != nil {
		return nil, fmt.Errorf("failed to list objects: %w", err)
	}

	var objects []storage.ObjectInfo
	for key, files := range c.index {
		if strings.HasPrefix(key, prefix) {
			objects = append(objects, objectInfo(key, files[0]))
		}
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].Key < objects[j].Key })
	return objects, nil
}

// Head returns metadata for the given key without downloading content.
func (c *Client) Head(ctx context.Context, key string) (*storage.ObjectInfo, error) {
	files, err := c.lookup(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("failed to head %s: %w", key, err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("object not found: %s", key)
	}
	info := objectInfo(key, files[0])
	return &info, nil
}

// BucketExists checks access to the sync folder, creating it if missing.
//
// Creation happens only here (called during init). Every other operation fails
// when the folder is gone, so that a deleted folder is reported instead of
// being silently replaced by an empty one.
func (c *Client) BucketExists(ctx context.Context) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	err := c.resolveFolderLocked(ctx)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, errFolderNotFound) {
		return false, err
	}

	var folder *drive.File
	err = withRetry(ctx, func() (err error) {
		folder, err = c.svc.Files.Create(&drive.File{Name: c.folderName, MimeType: folderMimeType}).
			Fields("id").Context(ctx).Do()
		return err
	})
	if err != nil {
		return false, fmt.Errorf("failed to create Google Drive folder '%s': %w", c.folderName, err)
	}
	c.folderID = folder.Id
	return true, nil
}

var errFolderNotFound = errors.New("folder not found in Google Drive (restore it from the trash, " +
	"or run 'claude-sync reset --local' and 'claude-sync init' to start over)")

// folder returns the ID of the sync folder.
func (c *Client) folder(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	err := c.resolveFolderLocked(ctx)
	return c.folderID, err
}

func (c *Client) resolveFolderLocked(ctx context.Context) error {
	if c.folderID != "" {
		return nil
	}

	// The drive.file scope limits results to folders created by this OAuth
	// client, so unrelated folders with the same name are never matched. If two
	// devices raced to create it, all of them settle on the oldest.
	query := fmt.Sprintf("name = '%s' and mimeType = '%s' and trashed = false",
		escapeQuery(c.folderName), folderMimeType)
	var list *drive.FileList
	err := withRetry(ctx, func() (err error) {
		list, err = c.svc.Files.List().Q(query).OrderBy("createdTime").
			Fields("files(id)").Context(ctx).Do()
		return err
	})
	if err != nil {
		return fmt.Errorf("failed to look up Google Drive folder '%s': %w", c.folderName, err)
	}
	if len(list.Files) == 0 {
		return fmt.Errorf("'%s': %w", c.folderName, errFolderNotFound)
	}
	c.folderID = list.Files[0].Id
	return nil
}

// lookup returns the Drive files stored under key, newest first.
func (c *Client) lookup(ctx context.Context, key string) ([]*drive.File, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.index == nil {
		if err := c.loadIndexLocked(ctx); err != nil {
			return nil, err
		}
	}
	return c.index[key], nil
}

func (c *Client) setIndex(key string, files []*drive.File) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(files) == 0 {
		delete(c.index, key)
		return
	}
	c.index[key] = files
}

func (c *Client) loadIndexLocked(ctx context.Context) error {
	if err := c.resolveFolderLocked(ctx); err != nil {
		return err
	}

	query := fmt.Sprintf("'%s' in parents and mimeType != '%s' and trashed = false",
		escapeQuery(c.folderID), folderMimeType)
	index := make(map[string][]*drive.File)
	pageToken := ""
	for {
		var page *drive.FileList
		err := withRetry(ctx, func() (err error) {
			page, err = c.svc.Files.List().Q(query).PageSize(1000).PageToken(pageToken).
				Fields("nextPageToken", "files("+fileFields+")").Context(ctx).Do()
			return err
		})
		if err != nil {
			return err
		}
		for _, f := range page.Files {
			index[f.Name] = append(index[f.Name], f)
		}
		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}

	for _, files := range index {
		sort.Slice(files, func(i, j int) bool {
			ti, tj := modTime(files[i]), modTime(files[j])
			if ti.Equal(tj) {
				return files[i].Id < files[j].Id
			}
			return ti.After(tj)
		})
	}
	c.index = index
	return nil
}

func (c *Client) deleteFile(ctx context.Context, id string) error {
	err := withRetry(ctx, func() error {
		return c.svc.Files.Delete(id).Context(ctx).Do()
	})
	if isNotFound(err) {
		return nil
	}
	return err
}

func objectInfo(key string, f *drive.File) storage.ObjectInfo {
	return storage.ObjectInfo{
		Key:          key,
		Size:         f.Size,
		LastModified: modTime(f),
		ETag:         f.Md5Checksum,
	}
}

func modTime(f *drive.File) time.Time {
	t, _ := time.Parse(time.RFC3339, f.ModifiedTime)
	return t
}

// escapeQuery escapes a string literal for a Drive search query.
func escapeQuery(s string) string {
	return strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s)
}

func isNotFound(err error) bool {
	var apiErr *googleapi.Error
	return errors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound
}

// isRetryable reports whether err is a rate limit or transient server error.
// Drive reports rate limiting as either 429 or 403 with a specific reason.
func isRetryable(err error) bool {
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.Code == http.StatusTooManyRequests || apiErr.Code >= 500 {
		return true
	}
	return hasReason(err, http.StatusForbidden, "rateLimitExceeded", "userRateLimitExceeded")
}

// hasReason reports whether err is a Drive API error with the given status and
// any of the given reasons.
func hasReason(err error, code int, reasons ...string) bool {
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) || apiErr.Code != code {
		return false
	}
	for _, e := range apiErr.Errors {
		if slices.Contains(reasons, e.Reason) {
			return true
		}
	}
	return false
}

// withRetry runs fn, retrying with jittered exponential backoff when Drive is
// rate limiting or temporarily failing.
func withRetry(ctx context.Context, fn func() error) error {
	delay := retryBaseDelay
	for attempt := 1; ; attempt++ {
		err := fn()
		if err == nil {
			return nil
		}
		if attempt == maxAttempts || !isRetryable(err) {
			return explainAuthError(err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay + time.Duration(rand.Int63n(int64(delay)))):
		}
		delay *= 2
	}
}
