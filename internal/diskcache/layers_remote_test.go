package diskcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func makeTreeWritable(root string) {
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o755)
		} else {
			_ = os.Chmod(p, 0o644)
		}
		return nil
	})
}

func TestReadOnlySysrootLayerAndExport(t *testing.T) {
	baseTime := time.Unix(1_700_000_000, 0)
	srcDir := filepath.Join(t.TempDir(), "src-cache")
	src, err := OpenDiskCache(srcDir, DiskCacheOptions{
		Now: func() time.Time { return baseTime },
	})
	if err != nil {
		t.Fatalf("OpenDiskCache(src): %v", err)
	}

	k1 := sha256.Sum256([]byte("sysroot-action-1"))
	k2 := sha256.Sum256([]byte("sysroot-action-2"))
	payloadA := []byte("precompiled-stdlib-object-1")
	payloadB := []byte("precompiled-stdlib-object-2")

	ref1, err := src.PutBytes(k1, payloadA)
	if err != nil {
		t.Fatalf("PutBytes(k1): %v", err)
	}
	if _, err := src.PutBytes(k2, payloadB); err != nil {
		t.Fatalf("PutBytes(k2): %v", err)
	}

	// Export into a read-only (0555/0444) sysroot cache directory.
	roDir := filepath.Join(t.TempDir(), "sysroot-ro")
	t.Cleanup(func() { makeTreeWritable(roDir) })
	expStats, err := src.ExportSysroot(roDir, ExportSysrootOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("ExportSysroot: %v", err)
	}
	if expStats.ActionsExported != 2 || expStats.BlobsExported != 2 || expStats.SkippedCorrupt != 0 {
		t.Fatalf("unexpected ExportSysroot stats: %+v", expStats)
	}
	if !IsDiskCacheDir(roDir) {
		t.Fatalf("exported sysroot %q missing valid marker", roDir)
	}
	dirStats, err := InspectCacheDir(roDir)
	if err != nil || !dirStats.Exists || !dirStats.ValidMarker || dirStats.ActionCount != 2 || dirStats.BlobCount != 2 {
		t.Fatalf("unexpected InspectCacheDir(%q): %+v err=%v", roDir, dirStats, err)
	}

	roActionPath := actionPathIn(roDir, k1)
	roBlobPath := dataPathIn(roDir, ref1.Digest)
	beforeActionInfo, err := os.Lstat(roActionPath)
	if err != nil {
		t.Fatalf("lstat ro action: %v", err)
	}
	beforeBlobInfo, err := os.Lstat(roBlobPath)
	if err != nil {
		t.Fatalf("lstat ro blob: %v", err)
	}

	// Open a fresh empty local cache layered over the read-only sysroot, with
	// clock far ahead of MtimeInterval to confirm zero Chtimes mutations.
	futureTime := baseTime.Add(10 * 24 * time.Hour)
	localDir := filepath.Join(t.TempDir(), "local-cache")
	dc, err := OpenDiskCache(localDir, DiskCacheOptions{
		ReadOnlyLayers: []string{roDir},
		Now:            func() time.Time { return futureTime },
	})
	if err != nil {
		t.Fatalf("OpenDiskCache(local): %v", err)
	}

	if !dc.Has(k1) {
		t.Fatal("Has(k1) = false, want true from read-only layer")
	}
	gotRef, hit, err := dc.Get(k1)
	if err != nil || !hit || gotRef.Digest != ref1.Digest || gotRef.Size != ref1.Size {
		t.Fatalf("Get(k1) = (%+v, %v, %v), want digest %x", gotRef, hit, err, ref1.Digest)
	}
	if gotRef.Path != roBlobPath {
		t.Fatalf("Get(k1).Path = %q, want read-only layer path %q", gotRef.Path, roBlobPath)
	}
	gotBytes, hit, err := dc.GetBytes(k2)
	if err != nil || !hit || !bytes.Equal(gotBytes, payloadB) {
		t.Fatalf("GetBytes(k2) = (%q, %v, %v), want %q", gotBytes, hit, err, payloadB)
	}
	outPath, hit, err := dc.OutputFile(ref1.Digest)
	if err != nil || !hit || outPath != roBlobPath {
		t.Fatalf("OutputFile(k1.Digest) = (%q, %v, %v), want %q", outPath, hit, err, roBlobPath)
	}
	st := dc.Stats()
	if st.SysrootHits != 3 || st.LocalHits != 0 {
		t.Fatalf("unexpected cache stats after sysroot reads: %+v", st)
	}

	// Alias from a read-only layer ref promotes cleanly into local cache without touching roDir.
	aliasKey := sha256.Sum256([]byte("alias-from-sysroot"))
	aliased, err := dc.Alias(aliasKey, gotRef)
	if err != nil {
		t.Fatalf("Alias from read-only layer ref: %v", err)
	}
	if !strings.HasPrefix(aliased.Path, localDir) {
		t.Fatalf("aliased path %q not promoted into local cache %q", aliased.Path, localDir)
	}

	// Confirm zero mutations to the read-only 0555 directory (same mtimes, no locks/tmp).
	afterActionInfo, err := os.Lstat(roActionPath)
	if err != nil || !afterActionInfo.ModTime().Equal(beforeActionInfo.ModTime()) {
		t.Fatalf("ro action mtime mutated: before=%v after=%v err=%v", beforeActionInfo.ModTime(), afterActionInfo.ModTime(), err)
	}
	afterBlobInfo, err := os.Lstat(roBlobPath)
	if err != nil || !afterBlobInfo.ModTime().Equal(beforeBlobInfo.ModTime()) {
		t.Fatalf("ro blob mtime mutated: before=%v after=%v err=%v", beforeBlobInfo.ModTime(), afterBlobInfo.ModTime(), err)
	}
	for _, forbidden := range []string{"locks", "tmp", "work", "trim.txt"} {
		if _, err := os.Stat(filepath.Join(roDir, forbidden)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read-only layer unexpectedly contains %q", forbidden)
		}
	}

	// BypassReads must ignore read-only layers on Get/GetBytes/Has/OutputFile.
	bypassDC, err := OpenDiskCache(filepath.Join(t.TempDir(), "bypass"), DiskCacheOptions{
		BypassReads:    true,
		ReadOnlyLayers: []string{roDir},
	})
	if err != nil {
		t.Fatalf("OpenDiskCache(bypass): %v", err)
	}
	if bypassDC.Has(k1) {
		t.Fatal("BypassReads Has(k1) = true, want false")
	}
	if _, hit, err := bypassDC.Get(k1); err != nil || hit {
		t.Fatalf("BypassReads Get(k1) = (%v, %v), want miss", hit, err)
	}
	if _, hit, err := bypassDC.GetBytes(k1); err != nil || hit {
		t.Fatalf("BypassReads GetBytes(k1) = (%v, %v), want miss", hit, err)
	}
	if _, hit, err := bypassDC.OutputFile(ref1.Digest); err != nil || hit {
		t.Fatalf("BypassReads OutputFile = (%v, %v), want miss", hit, err)
	}
	if bypassDC.Stats().SysrootHits != 0 {
		t.Fatalf("BypassReads unexpectedly counted SysrootHits=%d", bypassDC.Stats().SysrootHits)
	}

	// Verify mode must miss on read-only layers and detect mismatch on divergent Put.
	verifyDC, err := OpenDiskCache(filepath.Join(t.TempDir(), "verify"), DiskCacheOptions{
		Verify:         true,
		ReadOnlyLayers: []string{roDir},
	})
	if err != nil {
		t.Fatalf("OpenDiskCache(verify): %v", err)
	}
	if verifyDC.Has(k1) {
		t.Fatal("Verify Has(k1) = true, want false")
	}
	if _, hit, err := verifyDC.Get(k1); err != nil || hit {
		t.Fatalf("Verify Get(k1) = (%v, %v), want miss", hit, err)
	}
	if _, err := verifyDC.PutBytes(k1, payloadA); err != nil {
		t.Fatalf("Verify PutBytes(identical) failed: %v", err)
	}
	if _, err := verifyDC.PutBytes(k2, []byte("divergent-payload")); !errors.Is(err, ErrCacheVerifyMismatch) {
		t.Fatalf("Verify PutBytes(divergent) err = %v, want ErrCacheVerifyMismatch", err)
	}
}

func TestReadOnlyLayerTamperRejectionAndAutoDetect(t *testing.T) {
	// Layer 1 has a tampered blob (same byte length, 1 byte flipped); layer 2 has valid copy.
	layer1 := filepath.Join(t.TempDir(), "layer1")
	layer2 := filepath.Join(t.TempDir(), "layer2")
	l1, err := OpenDiskCache(layer1, DiskCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	l2, err := OpenDiskCache(layer2, DiskCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	k := sha256.Sum256([]byte("tamper-check-action"))
	payload := []byte("authentic-sysroot-bytes")
	ref, err := l1.PutBytes(k, payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l2.PutBytes(k, payload); err != nil {
		t.Fatal(err)
	}

	// Corrupt layer 1's blob in place while keeping identical byte length.
	corrupted := append([]byte(nil), payload...)
	corrupted[0] ^= 0xff
	if err := os.WriteFile(dataPathIn(layer1, ref.Digest), corrupted, 0o644); err != nil {
		t.Fatal(err)
	}

	// With only tampered layer 1, all read paths must reject it cleanly.
	onlyCorrupt, err := OpenDiskCache(filepath.Join(t.TempDir(), "c1"), DiskCacheOptions{
		ReadOnlyLayers: []string{layer1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if onlyCorrupt.Has(k) {
		t.Fatal("tampered layer Has(k) = true, want false")
	}
	if _, hit, err := onlyCorrupt.Get(k); err != nil || hit {
		t.Fatalf("tampered layer Get(k) = (%v, %v), want miss", hit, err)
	}
	if _, hit, err := onlyCorrupt.GetBytes(k); err != nil || hit {
		t.Fatalf("tampered layer GetBytes(k) = (%v, %v), want miss", hit, err)
	}
	if _, hit, err := onlyCorrupt.OutputFile(ref.Digest); err != nil || hit {
		t.Fatalf("tampered layer OutputFile = (%v, %v), want miss", hit, err)
	}

	// With [layer1, layer2], tampered layer 1 is skipped and valid layer 2 serves the hit.
	layered, err := OpenDiskCache(filepath.Join(t.TempDir(), "c2"), DiskCacheOptions{
		ReadOnlyLayers: []string{layer1, layer2},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, hit, err := layered.Get(k)
	if err != nil || !hit || !strings.HasPrefix(got.Path, layer2) {
		t.Fatalf("layered Get(k) = (%+v, %v, %v), want fallback hit in %q", got, hit, err, layer2)
	}

	// Auto-detect <exe-dir>/../share/llgo/sysroot-cache only when marker exists.
	installRoot := t.TempDir()
	fakeExe := filepath.Join(installRoot, "bin", "llgo")
	if err := os.MkdirAll(filepath.Dir(fakeExe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeExe, []byte("exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := DetectSysrootCacheDir(fakeExe); got != "" {
		t.Fatalf("DetectSysrootCacheDir without dir = %q, want empty", got)
	}
	siblingSysroot := filepath.Join(installRoot, "share", "llgo", "sysroot-cache")
	if _, err := l2.ExportSysroot(siblingSysroot, ExportSysrootOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := DetectSysrootCacheDir(fakeExe); got != siblingSysroot {
		t.Fatalf("DetectSysrootCacheDir = %q, want %q", got, siblingSysroot)
	}
	if layers := ResolveReadOnlyLayers("off", fakeExe); len(layers) != 0 {
		t.Fatalf("ResolveReadOnlyLayers(off) = %v, want empty", layers)
	}
	layers := ResolveReadOnlyLayers(layer2, fakeExe)
	if len(layers) != 2 || layers[0] != layer2 || layers[1] != siblingSysroot {
		t.Fatalf("ResolveReadOnlyLayers = %v, want [%q %q]", layers, layer2, siblingSysroot)
	}
}

type memCASServer struct {
	mu          sync.Mutex
	actions     map[string][]byte
	blobs       map[string][]byte
	wantToken   string
	forceStatus atomic.Int32
	putCount    atomic.Int64
	getCount    atomic.Int64
}

func newMemCASServer(wantToken string) (*memCASServer, *httptest.Server) {
	s := &memCASServer{
		actions:   make(map[string][]byte),
		blobs:     make(map[string][]byte),
		wantToken: wantToken,
	}
	srv := httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	return s, srv
}

func (s *memCASServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if code := int(s.forceStatus.Load()); code != 0 {
		w.WriteHeader(code)
		return
	}
	if s.wantToken != "" && r.Header.Get("Authorization") != "Bearer "+s.wantToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(parts) != 3 || (parts[0] != "ac" && parts[0] != "cas") || len(parts[1]) != 2 || len(parts[2]) != 64 || parts[2][:2] != parts[1] {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	kind, key := parts[0], parts[2]
	switch r.Method {
	case http.MethodGet:
		s.getCount.Add(1)
		s.mu.Lock()
		var data []byte
		var ok bool
		if kind == "ac" {
			data, ok = s.actions[key]
		} else {
			data, ok = s.blobs[key]
		}
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	case http.MethodPut:
		s.putCount.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s.mu.Lock()
		if kind == "ac" {
			s.actions[key] = body
		} else {
			s.blobs[key] = body
		}
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func TestHTTPRemoteCASPopulateHitTamperAndFailOpen(t *testing.T) {
	mem, srv := newMemCASServer("secret-token")
	t.Cleanup(srv.Close)

	remoteA, err := OpenRemoteBackend(srv.URL, RemoteOptions{Token: "secret-token"})
	if err != nil {
		t.Fatalf("OpenRemoteBackend(A): %v", err)
	}
	remoteB, err := OpenRemoteBackend(srv.URL, RemoteOptions{Token: "secret-token"})
	if err != nil {
		t.Fatalf("OpenRemoteBackend(B): %v", err)
	}

	// Machine A (cold) populates the remote CAS asynchronously.
	dcA, err := OpenDiskCache(filepath.Join(t.TempDir(), "machine-a"), DiskCacheOptions{
		Remote: remoteA,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dcA.Close() })
	k1 := sha256.Sum256([]byte("remote-action-1"))
	k2 := sha256.Sum256([]byte("remote-action-2"))
	remotePayload := []byte("remote-compiled-cgu-bytes-v1")
	refA, err := dcA.PutBytes(k1, remotePayload)
	if err != nil {
		t.Fatalf("dcA.PutBytes: %v", err)
	}
	if _, err := dcA.Alias(k2, refA); err != nil {
		t.Fatalf("dcA.Alias: %v", err)
	}
	dcA.FlushRemote()
	if stA := dcA.Stats(); stA.RemotePuts != 2 || stA.RemoteErrors != 0 {
		t.Fatalf("dcA stats = %+v, want RemotePuts=2 RemoteErrors=0", stA)
	}

	// Machine B (brand-new empty local cache) hits the remote CAS and promotes locally.
	dirB := filepath.Join(t.TempDir(), "machine-b")
	dcB, err := OpenDiskCache(dirB, DiskCacheOptions{
		Remote:         remoteB,
		RemoteReadOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dcB.Close() })
	refB, hit, err := dcB.Get(k1)
	if err != nil || !hit || refB.Digest != refA.Digest || refB.Size != refA.Size {
		t.Fatalf("dcB.Get(k1) = (%+v, %v, %v), want remote hit", refB, hit, err)
	}
	gotB, err := os.ReadFile(refB.Path)
	if err != nil || !bytes.Equal(gotB, remotePayload) {
		t.Fatalf("dcB payload mismatch: err=%v got=%q", err, gotB)
	}
	// Second Get on Machine B must hit local cache without another HTTP request.
	getsBeforeLocal := mem.getCount.Load()
	if _, hit, err := dcB.Get(k1); err != nil || !hit {
		t.Fatalf("dcB second Get(k1) failed: hit=%v err=%v", hit, err)
	}
	if mem.getCount.Load() != getsBeforeLocal {
		t.Fatal("expected second Get on Machine B to hit local cache with zero remote GETs")
	}
	// RemoteReadOnly must suppress remote PUTs while writing locally.
	putsBeforeRO := mem.putCount.Load()
	kLocalOnly := sha256.Sum256([]byte("local-only-ro"))
	if _, err := dcB.PutBytes(kLocalOnly, []byte("ro-local")); err != nil {
		t.Fatalf("dcB.PutBytes(ro): %v", err)
	}
	if mem.putCount.Load() != putsBeforeRO {
		t.Fatal("RemoteReadOnly unexpectedly sent remote PUT")
	}
	if stB := dcB.Stats(); stB.RemoteHits != 1 || stB.LocalHits != 1 || stB.RemoteErrors != 0 {
		t.Fatalf("dcB stats = %+v, want RemoteHits=1 LocalHits=1 RemoteErrors=0", stB)
	}

	// SHA-256 corruption rejection: tamper with remote blob in place.
	blobHex := refA.Digest
	mem.mu.Lock()
	for hk, bv := range mem.blobs {
		bad := append([]byte(nil), bv...)
		bad[0] ^= 0x55
		mem.blobs[hk] = bad
	}
	mem.mu.Unlock()

	dirC := filepath.Join(t.TempDir(), "machine-c")
	dcC, err := OpenDiskCache(dirC, DiskCacheOptions{
		Remote: remoteB,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dcC.Close() })
	if _, hit, err := dcC.Get(k1); err != nil || hit {
		t.Fatalf("tampered remote Get(k1) = (%v, %v), want clean miss", hit, err)
	}
	if _, hit, err := dcC.OutputFile(blobHex); err != nil || hit {
		t.Fatalf("tampered remote OutputFile = (%v, %v), want clean miss", hit, err)
	}
	if _, err := os.Stat(dataPathIn(dirC, blobHex)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tampered remote blob must not be published locally, stat err=%v", err)
	}
	if dcC.Stats().RemoteErrors < 2 {
		t.Fatalf("expected RemoteErrors >= 2 after tampered downloads, got %+v", dcC.Stats())
	}

	// Fail-open on HTTP 500: Get misses cleanly and PutBytes still succeeds locally.
	mem.forceStatus.Store(http.StatusInternalServerError)
	dirD := filepath.Join(t.TempDir(), "machine-d")
	dcD, err := OpenDiskCache(dirD, DiskCacheOptions{Remote: remoteA})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dcD.Close() })
	if _, hit, err := dcD.Get(k1); err != nil || hit {
		t.Fatalf("HTTP 500 Get = (%v, %v), want fail-open miss", hit, err)
	}
	if _, err := dcD.PutBytes(k1, []byte("offline-fallback")); err != nil {
		t.Fatalf("HTTP 500 PutBytes must succeed locally: %v", err)
	}
	dcD.FlushRemote()
	if dcD.Stats().RemoteErrors < 2 {
		t.Fatalf("expected RemoteErrors >= 2 on HTTP 500, got %+v", dcD.Stats())
	}

	// Fail-open on unreachable server (bound & immediately closed loopback port).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := ln.Addr().String()
	_ = ln.Close()
	deadRemote, err := OpenRemoteBackend("http://"+deadAddr, RemoteOptions{
		ActionTimeout: 250 * time.Millisecond,
		BlobTimeout:   250 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	dcDead, err := OpenDiskCache(filepath.Join(t.TempDir(), "machine-dead"), DiskCacheOptions{Remote: deadRemote})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dcDead.Close() })
	if _, hit, err := dcDead.Get(k1); err != nil || hit {
		t.Fatalf("unreachable remote Get = (%v, %v), want fail-open miss", hit, err)
	}
	if _, err := dcDead.PutBytes(k1, []byte("still-works-offline")); err != nil {
		t.Fatalf("unreachable remote PutBytes must succeed locally: %v", err)
	}
	dcDead.FlushRemote()
	if dcDead.Stats().RemoteErrors < 2 {
		t.Fatalf("expected RemoteErrors >= 2 on unreachable server, got %+v", dcDead.Stats())
	}
}

func TestFileRemoteCASAndEnvResolution(t *testing.T) {
	sharedDir := filepath.Join(t.TempDir(), "shared-cas")
	fileURL := "file://" + filepath.ToSlash(sharedDir)
	if runtime.GOOS == "windows" {
		fileURL = "file:///" + filepath.ToSlash(sharedDir)
	}

	envMap := map[string]string{
		"LLGO_REMOTE_CACHE":          fileURL,
		"LLGO_REMOTE_CACHE_READONLY": "0",
	}
	rbA, roA, err := ResolveRemoteFromEnv(func(k string) string { return envMap[k] })
	if err != nil || roA || rbA == nil {
		t.Fatalf("ResolveRemoteFromEnv(file) = (%v, %v, %v)", rbA, roA, err)
	}

	dcA, err := OpenDiskCache(filepath.Join(t.TempDir(), "local-a"), DiskCacheOptions{Remote: rbA})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dcA.Close() })
	k := sha256.Sum256([]byte("file-cas-action"))
	want := []byte("shared-file-cas-blob-payload")
	if _, err := dcA.PutBytes(k, want); err != nil {
		t.Fatalf("dcA.PutBytes: %v", err)
	}
	dcA.FlushRemote()

	rbB, err := OpenRemoteBackend(fileURL, RemoteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	dcB, err := OpenDiskCache(filepath.Join(t.TempDir(), "local-b"), DiskCacheOptions{
		Remote:         rbB,
		RemoteReadOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dcB.Close() })
	got, hit, err := dcB.GetBytes(k)
	if err != nil || !hit || !bytes.Equal(got, want) {
		t.Fatalf("dcB.GetBytes = (%q, %v, %v), want %q", got, hit, err, want)
	}
	if dcB.Stats().RemoteHits != 1 {
		t.Fatalf("dcB stats = %+v, want RemoteHits=1", dcB.Stats())
	}

	// Verify context cancellation / unsupported scheme rejection.
	if _, err := OpenRemoteBackend("ftp://example.com/cache", RemoteOptions{}); err == nil {
		t.Fatal("expected unsupported scheme error for ftp://")
	}
	if rb, ro, err := ResolveRemoteFromEnv(func(string) string { return "" }); err != nil || ro || rb != nil {
		t.Fatalf("empty env should disable remote backend, got (%v, %v, %v)", rb, ro, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := rbB.GetAction(ctx, k); err != nil {
		t.Fatalf("file backend GetAction unexpected err: %v", err)
	}
}
