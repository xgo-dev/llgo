package diskcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRemoteNegativeCacheAndCircuitBreaker(t *testing.T) {
	mem, srv := newMemCASServer("")
	t.Cleanup(srv.Close)

	rb, err := OpenRemoteBackend(srv.URL, RemoteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "neg-breaker"), DiskCacheOptions{
		Remote: rb,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dc.Close() })

	// 1. Negative cache suppresses repeated remote GetAction calls on known misses.
	missKey := sha256.Sum256([]byte("known-remote-miss"))
	if _, hit, err := dc.Get(missKey); err != nil || hit {
		t.Fatalf("first Get(missKey) = (%v, %v), want miss", hit, err)
	}
	getsAfterFirst := mem.getCount.Load()
	if getsAfterFirst != 1 {
		t.Fatalf("expected 1 remote GET on first miss, got %d", getsAfterFirst)
	}
	if _, hit, err := dc.Get(missKey); err != nil || hit {
		t.Fatalf("second Get(missKey) = (%v, %v), want miss", hit, err)
	}
	if mem.getCount.Load() != getsAfterFirst {
		t.Fatalf("negative cache failed: remote GET count grew from %d to %d", getsAfterFirst, mem.getCount.Load())
	}

	// Local Put clears the negative cache entry and uploads asynchronously.
	if _, err := dc.PutBytes(missKey, []byte("now-present")); err != nil {
		t.Fatal(err)
	}
	dc.FlushRemote()
	if _, missed := dc.remoteMisses.Load(missKey); missed {
		t.Fatal("local PutBytes did not clear remoteMisses entry")
	}

	// 2. Consecutive error count resets on healthy response (3 errs + 1 ok + 3 errs does NOT trip).
	mem.forceStatus.Store(http.StatusInternalServerError)
	for i := range remoteCircuitBreakerThreshold - 1 {
		k := sha256.Sum256(fmt.Appendf(nil, "err-a-%d", i))
		_, _, _ = dc.Get(k)
	}
	if dc.remoteDisabled.Load() {
		t.Fatal("circuit breaker tripped prematurely before threshold")
	}
	mem.forceStatus.Store(0)
	healthyMiss := sha256.Sum256([]byte("healthy-404-resets-counter"))
	_, _, _ = dc.Get(healthyMiss)
	if got := dc.remoteConsecErrs.Load(); got != 0 {
		t.Fatalf("healthy 404 did not reset consecutive errors: got %d", got)
	}

	// 3. Threshold consecutive errors trip the session breaker; subsequent calls skip remote entirely.
	mem.forceStatus.Store(http.StatusInternalServerError)
	for i := range remoteCircuitBreakerThreshold {
		k := sha256.Sum256(fmt.Appendf(nil, "err-b-%d", i))
		_, _, _ = dc.Get(k)
	}
	if !dc.remoteDisabled.Load() {
		t.Fatal("circuit breaker did not trip after consecutive errors")
	}
	getsAtTrip := mem.getCount.Load()
	putsAtTrip := mem.putCount.Load()
	afterTripKey := sha256.Sum256([]byte("after-breaker-tripped"))
	if _, hit, err := dc.Get(afterTripKey); err != nil || hit {
		t.Fatalf("post-trip Get = (%v, %v), want fail-open miss", hit, err)
	}
	if _, err := dc.PutBytes(afterTripKey, []byte("local-only-post-trip")); err != nil {
		t.Fatalf("post-trip PutBytes failed: %v", err)
	}
	dc.FlushRemote()
	if mem.getCount.Load() != getsAtTrip || mem.putCount.Load() != putsAtTrip {
		t.Fatalf("circuit breaker leaked remote calls after trip: gets %d->%d puts %d->%d",
			getsAtTrip, mem.getCount.Load(), putsAtTrip, mem.putCount.Load())
	}
}

type blockingRemoteBackend struct {
	blockCh  chan struct{}
	putCalls atomic.Int64
	canceled atomic.Int64
}

func (b *blockingRemoteBackend) GetAction(context.Context, [32]byte) (RemoteActionEntry, bool, error) {
	return RemoteActionEntry{}, false, nil
}

func (b *blockingRemoteBackend) PutAction(ctx context.Context, _ [32]byte, _ RemoteActionEntry) error {
	select {
	case <-b.blockCh:
		return nil
	case <-ctx.Done():
		b.canceled.Add(1)
		return ctx.Err()
	}
}

func (b *blockingRemoteBackend) GetBlob(context.Context, [32]byte) (io.ReadCloser, bool, error) {
	return nil, false, nil
}

func (b *blockingRemoteBackend) PutBlob(ctx context.Context, _ [32]byte, _ io.Reader, _ int64) error {
	b.putCalls.Add(1)
	select {
	case <-b.blockCh:
		return nil
	case <-ctx.Done():
		b.canceled.Add(1)
		return ctx.Err()
	}
}

func TestAsyncUploaderNonBlockingDropAndGracefulClose(t *testing.T) {
	br := &blockingRemoteBackend{blockCh: make(chan struct{})}
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "async-upload"), DiskCacheOptions{
		Remote: br,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Replace the default uploader with a small bounded pool so overflowing
	// workers + queue requires minimal disk I/O even on slow NTFS runners.
	_ = dc.Close()
	dc.uploader = newRemoteUploader(dc, 2, 8)
	t.Cleanup(func() { dc.uploader.closeWithTimeout(50 * time.Millisecond) })

	// Enqueue more items than workers + bounded queue while workers are blocked;
	// PutBytes must return immediately without blocking build workers.
	start := time.Now()
	const totalPuts = 24
	for i := range totalPuts {
		k := sha256.Sum256(fmt.Appendf(nil, "nonblock-%d", i))
		if _, err := dc.PutBytes(k, fmt.Appendf(nil, "blob-%d", i)); err != nil {
			t.Fatalf("PutBytes(%d): %v", i, err)
		}
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("PutBytes blocked on slow remote uploader (%s)", elapsed)
	}
	if dc.FlushRemoteTimeout(25 * time.Millisecond) {
		t.Fatal("expected FlushRemoteTimeout to report false while workers are blocked")
	}

	// Close with a short grace timeout cancels wedged uploads and exits cleanly.
	closeStart := time.Now()
	dc.uploader.closeWithTimeout(50 * time.Millisecond)
	if elapsed := time.Since(closeStart); elapsed > 5*time.Second {
		t.Fatalf("uploader closeWithTimeout hung (%s)", elapsed)
	}
	if br.canceled.Load() == 0 {
		t.Fatal("expected closeWithTimeout to cancel blocked remote uploads")
	}
}

func TestRemoteHTTPBearerTokenGuardAndURLRedaction(t *testing.T) {
	// Non-loopback plain HTTP with bearer token must be rejected.
	if _, err := OpenRemoteBackend("http://cache.example.com:8080/cas", RemoteOptions{Token: "tok"}); err == nil {
		t.Fatal("expected error when sending bearer token over non-loopback plain HTTP")
	}
	if _, err := OpenRemoteBackend("http://192.0.2.10/cas", RemoteOptions{Token: "tok"}); err == nil {
		t.Fatal("expected error when sending bearer token to non-loopback IP over plain HTTP")
	}
	// Loopback HTTP and remote HTTPS with bearer token must be allowed.
	for _, allowed := range []string{
		"http://127.0.0.1:9000/cas",
		"http://localhost:9000/cas",
		"http://[::1]:9000/cas",
		"https://cache.example.com/cas",
	} {
		if _, err := OpenRemoteBackend(allowed, RemoteOptions{Token: "tok"}); err != nil {
			t.Fatalf("OpenRemoteBackend(%q) unexpectedly failed: %v", allowed, err)
		}
	}
	// Plain HTTP without token is allowed for unauthenticated endpoints.
	if _, err := OpenRemoteBackend("http://cache.example.com/cas", RemoteOptions{}); err != nil {
		t.Fatalf("OpenRemoteBackend(no token) unexpectedly failed: %v", err)
	}

	// RedactRemoteURL must never leak embedded passwords.
	gotRedacted := RedactRemoteURL("https://ci-user:super-secret@cas.example.com:8443/prefix")
	if strings.Contains(gotRedacted, "super-secret") || !strings.Contains(gotRedacted, "cas.example.com:8443/prefix") {
		t.Fatalf("RedactRemoteURL leaked or mangled URL: %q", gotRedacted)
	}
	if _, err := OpenRemoteBackend("https://ci-user:super-secret@:badport", RemoteOptions{}); err == nil || strings.Contains(err.Error(), "super-secret") {
		t.Fatalf("OpenRemoteBackend error leaked credential: %v", err)
	}
}

func TestReadOnlyLayerVerifiedBlobCacheAndExportCleanDst(t *testing.T) {
	srcDir := filepath.Join(t.TempDir(), "src")
	src, err := OpenDiskCache(srcDir, DiskCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	k := sha256.Sum256([]byte("cached-verify-action"))
	payload := []byte("verified-once-sysroot-blob")
	ref, err := src.PutBytes(k, payload)
	if err != nil {
		t.Fatal(err)
	}

	// ExportSysrootDir refuses non-empty non-cache directories.
	foreignDir := filepath.Join(t.TempDir(), "foreign")
	if err := os.MkdirAll(foreignDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreignDir, "keep.txt"), []byte("user"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExportSysrootDir(srcDir, foreignDir, ExportSysrootOptions{}); err == nil {
		t.Fatal("ExportSysrootDir must reject non-empty non-cache destination")
	}

	// Re-exporting to an existing LLGo cache directory cleans stale locks/tmp/shards.
	dstDir := filepath.Join(t.TempDir(), "sysroot-dst")
	if _, err := OpenDiskCache(dstDir, DiskCacheOptions{}); err != nil {
		t.Fatal(err)
	}
	staleLockDir := filepath.Join(dstDir, "locks")
	if err := os.MkdirAll(staleLockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleLockDir, "stale.lock"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExportSysrootDir(srcDir, dstDir, ExportSysrootOptions{}); err != nil {
		t.Fatalf("ExportSysrootDir re-export failed: %v", err)
	}
	if _, err := os.Stat(staleLockDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("re-export did not clean stale locks dir: stat err=%v", err)
	}

	// Verified blob cache avoids redundant SHA-256 hashing across Has + Get + OutputFile.
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "local"), DiskCacheOptions{
		ReadOnlyLayers: []string{dstDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !dc.Has(k) {
		t.Fatal("expected Has(k) == true from sysroot layer")
	}
	if _, ok := dc.verifiedBlobs.Load(verifiedBlobKey{dir: dstDir, digest: ref.Digest}); !ok {
		t.Fatal("expected verifiedBlobs to cache verified sysroot blob after Has")
	}
	got, hit, err := dc.Get(k)
	if err != nil || !hit || got.Digest != ref.Digest {
		t.Fatalf("Get(k) = (%+v, %v, %v)", got, hit, err)
	}
	gotBytes, hit, err := dc.GetBytes(k)
	if err != nil || !hit || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("GetBytes(k) = (%q, %v, %v)", gotBytes, hit, err)
	}
	if _, hit, err := dc.OutputFile(ref.Digest); err != nil || !hit {
		t.Fatalf("OutputFile = (%v, %v)", hit, err)
	}
}

func TestAsyncUploaderConcurrentEnqueueFlushAndCloseStress(t *testing.T) {
	_, srv := newMemCASServer("")
	t.Cleanup(srv.Close)

	rb, err := OpenRemoteBackend(srv.URL, RemoteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "stress"), DiskCacheOptions{
		Remote: rb,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dc.Close() })

	const writers = 8
	const perWriter = 16
	var wg sync.WaitGroup
	wg.Add(writers + 2)
	for w := range writers {
		go func(id int) {
			defer wg.Done()
			for i := range perWriter {
				k := sha256.Sum256(fmt.Appendf(nil, "stress-%d-%d", id, i))
				if _, err := dc.PutBytes(k, fmt.Appendf(nil, "val-%d-%d", id, i)); err != nil {
					t.Errorf("PutBytes(%d,%d): %v", id, i, err)
					return
				}
			}
		}(w)
	}
	// Concurrent FlushRemote calls interleaved with active enqueues.
	for range 2 {
		go func() {
			defer wg.Done()
			for range 10 {
				dc.FlushRemote()
			}
		}()
	}
	wg.Wait()

	// Concurrent Close calls must both wait cleanly and never race or panic.
	var closeWG sync.WaitGroup
	closeWG.Add(2)
	for range 2 {
		go func() {
			defer closeWG.Done()
			_ = dc.Close()
		}()
	}
	closeWG.Wait()

	// Post-close PutBytes must succeed locally without sending on closed channel.
	afterKey := sha256.Sum256([]byte("post-close-key"))
	if _, err := dc.PutBytes(afterKey, []byte("post-close-val")); err != nil {
		t.Fatalf("post-close PutBytes failed: %v", err)
	}
}
