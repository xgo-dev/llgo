package diskcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Default remote CAS request timeouts.
const (
	DefaultRemoteActionTimeout = 5 * time.Second
	DefaultRemoteBlobTimeout   = 30 * time.Second
)

// RemoteActionEntry holds the content-addressed blob digest and byte size
// associated with an ActionID in a RemoteBackend.
type RemoteActionEntry struct {
	OutputID [32]byte
	Size     int64
}

// RemoteBackend is a pluggable content-addressed remote cache separating action
// index lookups (ActionID -> (OutputID, Size)) from immutable SHA-256 blob
// storage (OutputID -> bytes).
type RemoteBackend interface {
	GetAction(ctx context.Context, actionID [32]byte) (RemoteActionEntry, bool, error)
	PutAction(ctx context.Context, actionID [32]byte, entry RemoteActionEntry) error
	GetBlob(ctx context.Context, outputID [32]byte) (io.ReadCloser, bool, error)
	PutBlob(ctx context.Context, outputID [32]byte, r io.Reader, size int64) error
}

// RemoteOptions configures OpenRemoteBackend and HTTPRemoteBackend.
type RemoteOptions struct {
	// Token optionally sends an HTTP "Authorization: Bearer <Token>" header.
	Token string

	// ReadOnly makes PutAction and PutBlob no-ops.
	ReadOnly bool

	// ActionTimeout bounds metadata requests (GetAction / PutAction).
	// Defaults to DefaultRemoteActionTimeout.
	ActionTimeout time.Duration

	// BlobTimeout bounds payload transfers (GetBlob / PutBlob).
	// Defaults to DefaultRemoteBlobTimeout.
	BlobTimeout time.Duration

	// HTTPClient optionally overrides the stdlib HTTP client.
	HTTPClient *http.Client
}

// OpenRemoteBackend constructs a RemoteBackend from an http://, https://, or
// file:// URL.
func OpenRemoteBackend(rawURL string, opts RemoteOptions) (RemoteBackend, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, errors.New("diskcache: empty remote cache URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("diskcache: parse remote cache URL %q: %w", trimmed, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Host == "" {
			return nil, fmt.Errorf("diskcache: remote cache URL %q missing host", trimmed)
		}
		return newHTTPRemoteBackend(strings.TrimRight(u.String(), "/"), opts), nil
	case "file":
		dir, err := fileURLToPath(u)
		if err != nil {
			return nil, err
		}
		return newFileRemoteBackend(dir, opts.ReadOnly)
	default:
		return nil, fmt.Errorf("diskcache: unsupported remote cache URL scheme %q (expected http, https, or file)", u.Scheme)
	}
}

func fileURLToPath(u *url.URL) (string, error) {
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		if runtime.GOOS == "windows" {
			return filepath.FromSlash("//" + u.Host + u.Path), nil
		}
		return "", fmt.Errorf("diskcache: unsupported host %q in file:// remote cache URL", u.Host)
	}
	p := u.Path
	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	p = filepath.Clean(filepath.FromSlash(p))
	if p == "" || p == "." {
		return "", errors.New("diskcache: empty path in file:// remote cache URL")
	}
	return p, nil
}

func parseTruthyEnv(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// ResolveRemoteFromEnv configures a RemoteBackend from environment variables:
//   - LLGO_REMOTE_CACHE: http(s)://... or file://... (empty/"off"/"none" disables)
//   - LLGO_REMOTE_CACHE_TOKEN: optional Bearer token
//   - LLGO_REMOTE_CACHE_READONLY: truthy ("1"/"true") disables remote writes
func ResolveRemoteFromEnv(getenv func(string) string) (RemoteBackend, bool, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	rawURL := strings.TrimSpace(getenv("LLGO_REMOTE_CACHE"))
	if rawURL == "" || strings.EqualFold(rawURL, "off") || strings.EqualFold(rawURL, "none") {
		return nil, false, nil
	}
	readOnly := parseTruthyEnv(getenv("LLGO_REMOTE_CACHE_READONLY"))
	token := strings.TrimSpace(getenv("LLGO_REMOTE_CACHE_TOKEN"))
	backend, err := OpenRemoteBackend(rawURL, RemoteOptions{
		Token:    token,
		ReadOnly: readOnly,
	})
	if err != nil {
		return nil, false, err
	}
	return backend, readOnly, nil
}

// HTTPRemoteBackend implements RemoteBackend over standard HTTP/HTTPS:
//   - GET/PUT <base>/ac/<prefix>/<actionID>
//   - GET/PUT <base>/cas/<prefix>/<outputID>
type HTTPRemoteBackend struct {
	baseURL       string
	token         string
	readOnly      bool
	actionTimeout time.Duration
	blobTimeout   time.Duration
	client        *http.Client
}

func newHTTPRemoteBackend(baseURL string, opts RemoteOptions) *HTTPRemoteBackend {
	actionTimeout := opts.ActionTimeout
	if actionTimeout <= 0 {
		actionTimeout = DefaultRemoteActionTimeout
	}
	blobTimeout := opts.BlobTimeout
	if blobTimeout <= 0 {
		blobTimeout = DefaultRemoteBlobTimeout
	}
	client := opts.HTTPClient
	if client == nil {
		dialTimeout := min(actionTimeout, 2*time.Second)
		tlsTimeout := min(actionTimeout, 3*time.Second)
		transport := &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   dialTimeout,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   tlsTimeout,
			ResponseHeaderTimeout: actionTimeout,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       60 * time.Second,
		}
		client = &http.Client{Transport: transport}
	}
	return &HTTPRemoteBackend{
		baseURL:       baseURL,
		token:         opts.Token,
		readOnly:      opts.ReadOnly,
		actionTimeout: actionTimeout,
		blobTimeout:   blobTimeout,
		client:        client,
	}
}

func (b *HTTPRemoteBackend) actionURL(id [32]byte) string {
	h := hex.EncodeToString(id[:])
	return b.baseURL + "/ac/" + h[:2] + "/" + h
}

func (b *HTTPRemoteBackend) blobURL(id [32]byte) string {
	h := hex.EncodeToString(id[:])
	return b.baseURL + "/cas/" + h[:2] + "/" + h
}

func (b *HTTPRemoteBackend) setHeaders(req *http.Request, contentType string) {
	req.Header.Set("User-Agent", "llgo-cas/1")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if b.token != "" {
		req.Header.Set("Authorization", "Bearer "+b.token)
	}
}

func (b *HTTPRemoteBackend) GetAction(ctx context.Context, actionID [32]byte) (RemoteActionEntry, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, b.actionTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, b.actionURL(actionID), nil)
	if err != nil {
		return RemoteActionEntry{}, false, err
	}
	b.setHeaders(req, "")
	resp, err := b.client.Do(req)
	if err != nil {
		return RemoteActionEntry{}, false, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode == http.StatusNotFound {
		return RemoteActionEntry{}, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return RemoteActionEntry{}, false, fmt.Errorf("diskcache: remote GetAction HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return RemoteActionEntry{}, false, err
	}
	rec, ok := parseActionRecord(raw)
	if !ok {
		return RemoteActionEntry{}, false, errors.New("diskcache: malformed remote action record")
	}
	return RemoteActionEntry{OutputID: rec.outputID, Size: rec.size}, true, nil
}

func (b *HTTPRemoteBackend) PutAction(ctx context.Context, actionID [32]byte, entry RemoteActionEntry) error {
	if b.readOnly {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, b.actionTimeout)
	defer cancel()

	body := formatActionRecord(entry.OutputID, entry.Size, time.Now().UnixNano())
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPut, b.actionURL(actionID), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(body))
	b.setHeaders(req, "text/plain; charset=utf-8")
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("diskcache: remote PutAction HTTP %d", resp.StatusCode)
	}
	return nil
}

type cancelReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelReadCloser) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

func (b *HTTPRemoteBackend) GetBlob(ctx context.Context, outputID [32]byte) (io.ReadCloser, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, b.blobTimeout)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, b.blobURL(outputID), nil)
	if err != nil {
		cancel()
		return nil, false, err
	}
	b.setHeaders(req, "")
	resp, err := b.client.Do(req)
	if err != nil {
		cancel()
		return nil, false, err
	}
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		cancel()
		return nil, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		cancel()
		return nil, false, fmt.Errorf("diskcache: remote GetBlob HTTP %d", resp.StatusCode)
	}
	return &cancelReadCloser{ReadCloser: resp.Body, cancel: cancel}, true, nil
}

func (b *HTTPRemoteBackend) PutBlob(ctx context.Context, outputID [32]byte, r io.Reader, size int64) error {
	if b.readOnly {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, b.blobTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPut, b.blobURL(outputID), r)
	if err != nil {
		return err
	}
	if size >= 0 {
		req.ContentLength = size
	}
	b.setHeaders(req, "application/octet-stream")
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("diskcache: remote PutBlob HTTP %d", resp.StatusCode)
	}
	return nil
}

// FileRemoteBackend implements RemoteBackend backed by a shared filesystem
// directory (file://) using the exact same two-tier sharded layout as DiskCache.
type FileRemoteBackend struct {
	dir      string
	readOnly bool
}

func newFileRemoteBackend(dir string, readOnly bool) (*FileRemoteBackend, error) {
	clean := filepath.Clean(dir)
	if info, err := os.Lstat(clean); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("diskcache: file remote cache %q must not be a symlink", clean)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("diskcache: file remote cache %q is not a directory", clean)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("diskcache: stat file remote cache %q: %w", clean, err)
	} else if !readOnly {
		if err := os.MkdirAll(clean, 0o755); err != nil {
			return nil, fmt.Errorf("diskcache: create file remote cache %q: %w", clean, err)
		}
		readmePath := filepath.Join(clean, DiskCacheMarkerFile)
		_ = PublishFile(readmePath, []byte(DiskCacheMarkerPrefix+"\nShared file:// CAS cache.\n"), cacheFilePerm)
	}
	return &FileRemoteBackend{dir: clean, readOnly: readOnly}, nil
}

func (b *FileRemoteBackend) GetAction(_ context.Context, actionID [32]byte) (RemoteActionEntry, bool, error) {
	aPath := actionPathIn(b.dir, actionID)
	info, err := lstatResilient(aPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return RemoteActionEntry{}, false, nil
		}
		return RemoteActionEntry{}, false, err
	}
	if !info.Mode().IsRegular() {
		return RemoteActionEntry{}, false, nil
	}
	raw, err := readFileResilient(aPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return RemoteActionEntry{}, false, nil
		}
		return RemoteActionEntry{}, false, err
	}
	rec, ok := parseActionRecord(raw)
	if !ok {
		return RemoteActionEntry{}, false, errors.New("diskcache: malformed file remote action record")
	}
	return RemoteActionEntry{OutputID: rec.outputID, Size: rec.size}, true, nil
}

func (b *FileRemoteBackend) PutAction(_ context.Context, actionID [32]byte, entry RemoteActionEntry) error {
	if b.readOnly {
		return nil
	}
	aPath := actionPathIn(b.dir, actionID)
	body := formatActionRecord(entry.OutputID, entry.Size, time.Now().UnixNano())
	return PublishFile(aPath, body, cacheFilePerm)
}

func (b *FileRemoteBackend) GetBlob(_ context.Context, outputID [32]byte) (io.ReadCloser, bool, error) {
	dPath := dataPathIn(b.dir, outputID)
	info, err := lstatResilient(dPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, nil
	}
	f, err := os.Open(dPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return f, true, nil
}

func (b *FileRemoteBackend) PutBlob(_ context.Context, outputID [32]byte, r io.Reader, size int64) error {
	if b.readOnly {
		return nil
	}
	dPath := dataPathIn(b.dir, outputID)
	if info, err := lstatResilient(dPath); err == nil && info.Mode().IsRegular() && (size < 0 || info.Size() == size) {
		return nil
	}
	tmpDir := filepath.Join(b.dir, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(tmpDir, "put-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	h := sha256.New()
	cw := &countWriter{w: io.MultiWriter(tmp, h)}
	_, copyErr := io.Copy(cw, r)
	chmodErr := tmp.Chmod(cacheFilePerm)
	closeErr := tmp.Close()
	if copyErr != nil {
		return copyErr
	}
	if chmodErr != nil {
		return chmodErr
	}
	if closeErr != nil {
		return closeErr
	}
	if size >= 0 && cw.n != size {
		return fmt.Errorf("diskcache: file remote PutBlob size mismatch (got %d, want %d)", cw.n, size)
	}
	var got [32]byte
	h.Sum(got[:0])
	if got != outputID {
		return fmt.Errorf("diskcache: file remote PutBlob sha256 mismatch (got %x, want %x)", got[:8], outputID[:8])
	}
	if err := os.MkdirAll(filepath.Dir(dPath), 0o755); err != nil {
		return err
	}
	if err := renameIfAbsent(tmpPath, dPath); err != nil {
		if info, lerr := lstatResilient(dPath); lerr == nil && info.Mode().IsRegular() && info.Size() == cw.n {
			return nil
		}
		if repErr := renameAtomic(tmpPath, dPath); repErr != nil {
			return repErr
		}
	}
	cleanupTmp = false
	return nil
}

func (c *DiskCache) getFromRemote(actionID [32]byte) (ArtifactRef, bool) {
	ctx := context.Background()
	entry, hit, err := c.remote.GetAction(ctx, actionID)
	if err != nil {
		c.stats.remoteErrors.Add(1)
		return ArtifactRef{}, false
	}
	if !hit || entry.Size < 0 {
		return ArtifactRef{}, false
	}

	dPath := c.dataPath(entry.OutputID)
	haveLocalBlob := false
	if dInfo, serr := lstatResilient(dPath); serr == nil && dInfo.Mode().IsRegular() && dInfo.Size() == entry.Size {
		haveLocalBlob = true
	} else if len(c.readOnlyLayers) > 0 {
		if lp, _, ok := c.findVerifiedBlobInLayers(entry.OutputID, entry.Size); ok {
			if promoted, perr := c.promoteBlobFile(lp, entry.OutputID, entry.Size); perr == nil {
				dPath = promoted
				haveLocalBlob = true
			}
		}
	}

	if !haveLocalBlob {
		rc, blobHit, berr := c.remote.GetBlob(ctx, entry.OutputID)
		if berr != nil {
			c.stats.remoteErrors.Add(1)
			return ArtifactRef{}, false
		}
		if !blobHit {
			return ArtifactRef{}, false
		}
		publishedPath, _, perr := c.publishVerifiedBlob(entry.OutputID, rc, entry.Size)
		_ = rc.Close()
		if perr != nil {
			c.stats.remoteErrors.Add(1)
			return ArtifactRef{}, false
		}
		dPath = publishedPath
	}

	now := c.now()
	if err := c.publishActionEntry(actionID, entry.OutputID, entry.Size, now); err != nil {
		return ArtifactRef{}, false
	}
	if c.customNow {
		_ = touchFileTime(c.actionPath(actionID), now)
	}
	c.remoteUploadedBlobs.Store(entry.OutputID, struct{}{})
	c.stats.remoteHits.Add(1)
	return ArtifactRef{
		Path:   dPath,
		Digest: entry.OutputID,
		Size:   entry.Size,
	}, true
}

func (c *DiskCache) outputFileFromRemote(outputID [32]byte) (string, bool) {
	rc, hit, err := c.remote.GetBlob(context.Background(), outputID)
	if err != nil {
		c.stats.remoteErrors.Add(1)
		return "", false
	}
	if !hit {
		return "", false
	}
	dPath, _, perr := c.publishVerifiedBlob(outputID, rc, -1)
	_ = rc.Close()
	if perr != nil {
		c.stats.remoteErrors.Add(1)
		return "", false
	}
	c.remoteUploadedBlobs.Store(outputID, struct{}{})
	c.stats.remoteHits.Add(1)
	return dPath, true
}

func (c *DiskCache) putRemote(actionID, outputID [32]byte, size int64, dPath string) {
	if c == nil || c.remote == nil || c.remoteReadOnly {
		return
	}
	ctx := context.Background()
	if _, uploaded := c.remoteUploadedBlobs.Load(outputID); !uploaded {
		f, err := os.Open(dPath)
		if err != nil {
			c.stats.remoteErrors.Add(1)
			return
		}
		err = c.remote.PutBlob(ctx, outputID, f, size)
		_ = f.Close()
		if err != nil {
			c.stats.remoteErrors.Add(1)
			return
		}
		c.remoteUploadedBlobs.Store(outputID, struct{}{})
	}
	if err := c.remote.PutAction(ctx, actionID, RemoteActionEntry{OutputID: outputID, Size: size}); err != nil {
		c.stats.remoteErrors.Add(1)
		return
	}
	c.stats.remotePuts.Add(1)
}
