package webdav

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/tawanorg/claude-sync/internal/storage"
)

func init() {
	storage.NewWebDAV = New
}

// requestTimeout bounds an entire HTTP request — connect, headers, and full
// body transfer — since http.Client.Timeout covers all of it, not just
// connection setup.
//
// Was 60s, which is fine for small files but fails every upload/download of
// a large one with "context deadline exceeded", regardless of the transfer
// actually succeeding given enough time: a real transcript push hit this at
// 887MB on a home connection. 90 minutes covers MaxDownloadSize's new 2GB
// ceiling even at a conservative ~5 Mbps upload (≈55 minutes worst case),
// while still failing an actually-stuck connection eventually instead of
// hanging forever.
const requestTimeout = 90 * time.Minute

// Client implements the storage.Storage interface for WebDAV (Nextcloud, ownCloud, etc.)
type Client struct {
	baseURL    string
	pathPrefix string
	httpClient *http.Client
	username   string
	password   string

	// mkdirMu serializes MKCOL requests so concurrent uploads (the sync
	// worker pool runs up to defaultWorkers in parallel) never race to
	// create the same brand-new directory at once — see ensureCollection.
	mkdirMu     sync.Mutex
	createdDirs map[string]bool
}

// New creates a new WebDAV storage client
func New(cfg *storage.StorageConfig) (storage.Storage, error) {
	baseURL := strings.TrimRight(cfg.WebDAVURL, "/")
	if baseURL == "" {
		return nil, fmt.Errorf("WebDAV URL is required")
	}

	// Enforce HTTPS to protect Basic Auth credentials, except for localhost
	if !strings.HasPrefix(baseURL, "https://") {
		if !isLocalhost(baseURL) {
			return nil, fmt.Errorf("WebDAV URL must use HTTPS to protect credentials (use https:// instead of http://)")
		}
	}

	prefix := strings.Trim(cfg.PathPrefix, "/")

	// Push/pull fire up to defaultWorkers (internal/sync) concurrent requests
	// at the same host. http.DefaultTransport's MaxIdleConnsPerHost is 2, so
	// most of those requests would otherwise need a brand-new TLS handshake
	// every time instead of reusing a pooled connection. Besides the extra
	// latency, a burst of simultaneous new handshakes against the same
	// certificate chain has been observed to trip a data race in
	// crypto/x509's concurrent policy validation (fatal error: concurrent
	// map writes — a process crash, not a recoverable panic). Keeping enough
	// idle connections around for the whole worker pool means steady-state
	// traffic reuses connections instead of re-handshaking, which avoids
	// that race once the pool is warm — but raising MaxIdleConnsPerHost only
	// helps after connections exist; it does nothing for the cold-start
	// burst itself, when a fresh client has no idle connections yet and the
	// worker pool's first round of requests can still dial and handshake
	// concurrently. serializeTLSHandshakes below closes that gap by
	// ensuring no two handshakes to this host ever run at the same time,
	// regardless of how many connections are being established at once.
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		// http.DefaultTransport has been replaced with a non-*http.Transport
		// RoundTripper (e.g. under test, or by an embedder) — fall back to a
		// fresh transport rather than panicking on the type assertion.
		transport = &http.Transport{}
	} else {
		transport = transport.Clone()
	}
	transport.MaxIdleConnsPerHost = 32
	transport.DialTLSContext = serializeTLSHandshakes(transport.DialContext, transport.TLSClientConfig)

	return &Client{
		baseURL:     baseURL,
		pathPrefix:  prefix,
		username:    cfg.WebDAVUsername,
		password:    cfg.WebDAVPassword,
		httpClient:  &http.Client{Timeout: requestTimeout, Transport: transport},
		createdDirs: make(map[string]bool),
	}, nil
}

// tlsHandshakeSem serializes every TLS handshake dialed via
// serializeTLSHandshakes, process-wide, by acting as a capacity-1 mutex a
// caller can also abandon via select on ctx.Done() — a plain sync.Mutex
// can't be acquired with a context, so a request that's canceled (or hits
// the client's own timeout) while waiting behind an unrelated stalled
// handshake would otherwise stay blocked in DialTLSContext until that
// unrelated handshake finishes, instead of unwinding on its own deadline.
// Not per-Client/per-host on purpose: the race it guards against lives in
// crypto/x509's shared, process-global certificate-validation cache, not
// in anything scoped to one host, so serializing per-Client wouldn't help
// if more than one WebDAV Client (or any other code sharing that cache)
// dials concurrently.
var tlsHandshakeSem = make(chan struct{}, 1)

// serializeTLSHandshakes wraps dialContext (the transport's plain TCP
// dialer) into a DialTLSContext that performs the TLS handshake itself,
// serialized across every call. Raising MaxIdleConnsPerHost only prevents
// re-handshaking once connections exist in the pool; it does nothing for
// the cold-start burst, when a fresh client has no idle connections yet
// and the worker pool's first round of requests would otherwise dial and
// handshake concurrently — which has been observed to trip a data race in
// crypto/x509's concurrent policy validation the first time a certificate
// chain is validated (fatal error: concurrent map writes, a process crash).
// Once a connection is established here it's pooled and reused by the
// transport like any other, so only this first handshake per connection —
// never the request/response traffic on it — pays the serialization cost.
func serializeTLSHandshakes(dialContext func(ctx context.Context, network, addr string) (net.Conn, error), tlsConfig *tls.Config) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if dialContext == nil {
		dialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	if tlsConfig == nil {
		tlsConfig = &tls.Config{}
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		rawConn, err := dialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}

		cfg := tlsConfig.Clone()
		if cfg.ServerName == "" {
			if host, _, splitErr := net.SplitHostPort(addr); splitErr == nil {
				cfg.ServerName = host
			}
		}
		tlsConn := tls.Client(rawConn, cfg)

		select {
		case tlsHandshakeSem <- struct{}{}:
		case <-ctx.Done():
			_ = rawConn.Close()
			return nil, ctx.Err()
		}
		defer func() { <-tlsHandshakeSem }()

		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, err
		}
		return tlsConn, nil
	}
}

// isLocalhost checks if a URL points to localhost (safe for HTTP)
func isLocalhost(url string) bool {
	// Strip scheme
	host := strings.TrimPrefix(url, "http://")
	host = strings.TrimPrefix(host, "https://")
	// Get host part before any path
	if idx := strings.Index(host, "/"); idx > 0 {
		host = host[:idx]
	}
	// Remove port if present
	if idx := strings.LastIndex(host, ":"); idx > 0 {
		host = host[:idx]
	}
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func (c *Client) fullURL(key string) string {
	if c.pathPrefix != "" {
		return c.baseURL + "/" + c.pathPrefix + "/" + key
	}
	return c.baseURL + "/" + key
}

func (c *Client) collectionURL() string {
	if c.pathPrefix != "" {
		return c.baseURL + "/" + c.pathPrefix + "/"
	}
	return c.baseURL + "/"
}

func (c *Client) doRequest(ctx context.Context, method, url string, body io.Reader, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(c.username, c.password)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return c.httpClient.Do(req)
}

// Upload stores data with the given key, creating parent directories as needed.
func (c *Client) Upload(ctx context.Context, key string, data []byte) error {
	if err := c.ensureParentDirs(ctx, key); err != nil {
		return fmt.Errorf("failed to create parent directories for %s: %w", key, err)
	}

	resp, err := c.doRequest(ctx, "PUT", c.fullURL(key), bytes.NewReader(data), map[string]string{
		"Content-Type": "application/octet-stream",
	})
	if err != nil {
		return fmt.Errorf("failed to upload %s: %w", key, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("failed to upload %s: HTTP %d: %s", key, resp.StatusCode, string(body))
	}

	return nil
}

// Download retrieves data for the given key as a stream, bounded to
// storage.MaxDownloadSize. The caller must close it.
func (c *Client) Download(ctx context.Context, key string) (io.ReadCloser, error) {
	resp, err := c.doRequest(ctx, "GET", c.fullURL(key), nil, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to download %s: %w", key, err)
	}

	if resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("object not found: %s", key)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("failed to download %s: HTTP %d", key, resp.StatusCode)
	}

	return storage.LimitReadCloser(resp.Body, key, storage.MaxDownloadSize), nil
}

// Delete removes the object with the given key.
func (c *Client) Delete(ctx context.Context, key string) error {
	resp, err := c.doRequest(ctx, "DELETE", c.fullURL(key), nil, nil)
	if err != nil {
		return fmt.Errorf("failed to delete %s: %w", key, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("failed to delete %s: HTTP %d", key, resp.StatusCode)
	}

	return nil
}

// DeleteBatch removes multiple objects sequentially.
func (c *Client) DeleteBatch(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}

	for _, key := range keys {
		if err := c.Delete(ctx, key); err != nil {
			return err
		}
	}

	return nil
}

// propfindListBody is the PROPFIND request body used to enumerate objects.
// maxPropfindResponseSize is the maximum allowed size for PROPFIND XML responses (10MB).
// This prevents memory exhaustion from malicious servers sending huge XML payloads.
const maxPropfindResponseSize = 10 * 1024 * 1024

const propfindListBody = `<?xml version="1.0" encoding="UTF-8"?>
<d:propfind xmlns:d="DAV:">
  <d:prop>
    <d:getcontentlength/>
    <d:getlastmodified/>
    <d:getetag/>
    <d:resourcetype/>
  </d:prop>
</d:propfind>`

// List returns all objects under the given prefix using PROPFIND.
//
// It first attempts a single Depth: infinity request, which Nextcloud and
// ownCloud support. Many other servers — notably Synology's WebDAV Server and
// Apache mod_dav with its default DavDepthInfinity off — reject infinite-depth
// PROPFIND with 403/405/501. In that case we fall back to walking the tree with
// Depth: 1 requests, which every WebDAV server supports.
func (c *Client) List(ctx context.Context, prefix string) ([]storage.ObjectInfo, error) {
	startURL := c.collectionURL()
	if prefix != "" {
		startURL = c.collectionURL() + prefix
		if !strings.HasSuffix(startURL, "/") {
			startURL += "/"
		}
	}

	responses, status, err := c.propfind(ctx, startURL, "infinity")
	if err != nil {
		return nil, fmt.Errorf("failed to list objects: %w", err)
	}

	switch {
	case status == http.StatusNotFound:
		return nil, nil
	case status == 207:
		return c.collectObjects(responses), nil
	case infinityUnsupported(status):
		// Server refuses Depth: infinity — walk the tree one level at a time.
		return c.listRecursive(ctx, startURL)
	default:
		return nil, fmt.Errorf("failed to list objects: HTTP %d", status)
	}
}

// infinityUnsupported reports whether a status code indicates the server
// rejected a Depth: infinity PROPFIND (as opposed to a genuine error).
func infinityUnsupported(status int) bool {
	switch status {
	case http.StatusForbidden, http.StatusMethodNotAllowed, http.StatusNotImplemented, http.StatusBadRequest:
		return true
	default:
		return false
	}
}

// listRecursive walks the collection tree using Depth: 1 PROPFIND requests,
// for servers that reject Depth: infinity. Directories are visited breadth-first.
func (c *Client) listRecursive(ctx context.Context, startURL string) ([]storage.ObjectInfo, error) {
	var objects []storage.ObjectInfo
	queue := []string{startURL}
	visited := map[string]bool{}

	for len(queue) > 0 {
		dirURL := queue[0]
		queue = queue[1:]
		if visited[dirURL] {
			continue
		}
		visited[dirURL] = true

		responses, status, err := c.propfind(ctx, dirURL, "1")
		if err != nil {
			return nil, fmt.Errorf("failed to list objects: %w", err)
		}
		if status == http.StatusNotFound {
			continue
		}
		if status != 207 {
			return nil, fmt.Errorf("failed to list objects: HTTP %d", status)
		}

		for _, r := range responses {
			key := c.hrefToKey(r.Href)
			if key == "" {
				continue // the collection referencing itself
			}
			if r.IsCollection {
				childURL := c.collectionURL() + key
				if !strings.HasSuffix(childURL, "/") {
					childURL += "/"
				}
				queue = append(queue, childURL)
				continue
			}
			objects = append(objects, storage.ObjectInfo{
				Key:          key,
				Size:         r.ContentLength,
				LastModified: r.LastModified,
				ETag:         r.ETag,
			})
		}
	}

	return objects, nil
}

// propfind issues a PROPFIND at the given depth and returns the parsed entries
// together with the HTTP status code. A non-207 status yields (nil, status, nil)
// so callers can decide how to react without treating it as a transport error.
func (c *Client) propfind(ctx context.Context, url, depth string) ([]parsedResponse, int, error) {
	resp, err := c.doRequest(ctx, "PROPFIND", url, strings.NewReader(propfindListBody), map[string]string{
		"Content-Type": "application/xml",
		"Depth":        depth,
	})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 207 {
		return nil, resp.StatusCode, nil
	}

	// Limit response size to prevent memory exhaustion from large XML payloads
	limited := io.LimitReader(resp.Body, maxPropfindResponseSize+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("failed to read PROPFIND response: %w", err)
	}
	if int64(len(body)) > maxPropfindResponseSize {
		return nil, resp.StatusCode, fmt.Errorf("PROPFIND response exceeds maximum size of %d bytes", maxPropfindResponseSize)
	}

	responses, err := parsePropfindResponse(body)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("failed to parse PROPFIND response: %w", err)
	}

	return responses, resp.StatusCode, nil
}

// collectObjects turns PROPFIND entries into ObjectInfos, dropping collections
// and the self-reference of the listed directory.
func (c *Client) collectObjects(responses []parsedResponse) []storage.ObjectInfo {
	var objects []storage.ObjectInfo
	for _, r := range responses {
		if r.IsCollection {
			continue
		}
		key := c.hrefToKey(r.Href)
		if key == "" {
			continue
		}
		objects = append(objects, storage.ObjectInfo{
			Key:          key,
			Size:         r.ContentLength,
			LastModified: r.LastModified,
			ETag:         r.ETag,
		})
	}
	return objects
}

// hrefToKey converts a PROPFIND href into a storage key relative to the
// configured path prefix.
func (c *Client) hrefToKey(href string) string {
	key := href
	if idx := strings.Index(key, c.pathPrefix+"/"); c.pathPrefix != "" && idx >= 0 {
		key = key[idx+len(c.pathPrefix)+1:]
	} else {
		key = strings.TrimPrefix(key, c.collectionURL())
	}
	return strings.TrimLeft(key, "/")
}

// Head returns metadata for the given key without downloading content.
func (c *Client) Head(ctx context.Context, key string) (*storage.ObjectInfo, error) {
	resp, err := c.doRequest(ctx, "PROPFIND", c.fullURL(key), strings.NewReader(propfindListBody), map[string]string{
		"Content-Type": "application/xml",
		"Depth":        "0",
	})
	if err != nil {
		return nil, fmt.Errorf("failed to head %s: %w", key, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%s: %w", key, storage.ErrNotFound)
	}

	if resp.StatusCode != 207 {
		return nil, fmt.Errorf("failed to head %s: HTTP %d", key, resp.StatusCode)
	}

	// Limit response size to prevent memory exhaustion
	limited := io.LimitReader(resp.Body, maxPropfindResponseSize+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("failed to read PROPFIND response: %w", err)
	}
	if int64(len(body)) > maxPropfindResponseSize {
		return nil, fmt.Errorf("PROPFIND response exceeds maximum size of %d bytes", maxPropfindResponseSize)
	}

	responses, err := parsePropfindResponse(body)
	if err != nil {
		return nil, fmt.Errorf("failed to parse PROPFIND response: %w", err)
	}

	if len(responses) == 0 {
		return nil, fmt.Errorf("%s: %w", key, storage.ErrNotFound)
	}

	r := responses[0]
	return &storage.ObjectInfo{
		Key:          key,
		Size:         r.ContentLength,
		LastModified: r.LastModified,
		ETag:         r.ETag,
	}, nil
}

// BucketExists checks if the configured path prefix exists and is accessible.
// For WebDAV, the "bucket" concept maps to the path prefix directory.
// Unlike S3/R2/GCS where buckets must be pre-created, WebDAV directories
// can be created on the fly, so this auto-creates the path prefix if missing.
func (c *Client) BucketExists(ctx context.Context) (bool, error) {
	resp, err := c.doRequest(ctx, "PROPFIND", c.collectionURL(), strings.NewReader(`<?xml version="1.0" encoding="UTF-8"?>
<d:propfind xmlns:d="DAV:">
  <d:prop>
    <d:resourcetype/>
  </d:prop>
</d:propfind>`), map[string]string{
		"Content-Type": "application/xml",
		"Depth":        "0",
	})
	if err != nil {
		return false, fmt.Errorf("failed to check WebDAV path: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == 207 || resp.StatusCode == http.StatusOK {
		return true, nil
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return false, fmt.Errorf("authentication failed (HTTP %d) - check your username and app password", resp.StatusCode)
	}

	if resp.StatusCode == http.StatusNotFound && c.pathPrefix != "" {
		// Auto-create the path prefix directory
		mkResp, mkErr := c.doRequest(ctx, "MKCOL", c.collectionURL(), nil, nil)
		if mkErr != nil {
			return false, fmt.Errorf("failed to create WebDAV directory '%s': %w", c.pathPrefix, mkErr)
		}
		_ = mkResp.Body.Close()
		if mkResp.StatusCode == http.StatusCreated || mkResp.StatusCode == http.StatusMethodNotAllowed {
			return true, nil
		}
		return false, fmt.Errorf("failed to create WebDAV directory '%s': HTTP %d", c.pathPrefix, mkResp.StatusCode)
	}

	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}

	return false, fmt.Errorf("unexpected HTTP %d checking WebDAV path", resp.StatusCode)
}

// ensureParentDirs creates all parent collections for the given key via MKCOL,
// walking from the top down so each level's parent already exists by the time
// it's created.
func (c *Client) ensureParentDirs(ctx context.Context, key string) error {
	dir := path.Dir(key)
	if dir == "." || dir == "/" || dir == "" {
		return nil
	}

	parts := strings.Split(dir, "/")
	current := ""
	for _, part := range parts {
		if part == "" {
			continue
		}
		if current == "" {
			current = part
		} else {
			current = current + "/" + part
		}

		if err := c.ensureCollection(ctx, current); err != nil {
			return fmt.Errorf("MKCOL %s: %w", current, err)
		}
	}

	return nil
}

// ensureCollection creates a single WebDAV collection (directory) if it
// doesn't already exist, memoizing success so repeat calls for the same path
// are a no-op.
//
// Push uploads with up to defaultWorkers concurrent requests, so the first
// files in a brand-new directory (e.g. two tool-results files landing in the
// same session at once) race to create it. The whole check-then-create
// sequence runs under mkdirMu — serializing MKCOL calls entirely — so two
// goroutines can never issue concurrent MKCOLs for the same not-yet-existing
// path and get an ambiguous response from the server; only the directory
// that's genuinely new pays the round-trip, everything else hits the cache.
//
// Previously this silently accepted any HTTP status (including a genuinely
// failed MKCOL) and let the caller's PUT fail with an opaque 404 instead —
// observed in practice under concurrent uploads to new subagent/tool-results
// directories.
func (c *Client) ensureCollection(ctx context.Context, dirPath string) error {
	c.mkdirMu.Lock()
	defer c.mkdirMu.Unlock()

	if c.createdDirs == nil {
		// Defensive: tests (and any other caller) construct Client with a
		// raw struct literal rather than New(), which would otherwise leave
		// this nil and panic on first write.
		c.createdDirs = make(map[string]bool)
	}
	if c.createdDirs[dirPath] {
		return nil
	}

	mkcolURL := c.collectionURL() + dirPath + "/"
	resp, err := c.doRequest(ctx, "MKCOL", mkcolURL, nil, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	// 201 = created, 405 = already existed — both leave the collection
	// present, which is all the caller needs.
	if resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusMethodNotAllowed {
		c.createdDirs[dirPath] = true
		return nil
	}

	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
}
