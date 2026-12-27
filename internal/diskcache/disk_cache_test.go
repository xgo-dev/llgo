package diskcache

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDiskCacheTwoTierPublishAndVerify(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	now := time.Unix(1_700_000_000, 0)
	dc, err := OpenDiskCache(dir, DiskCacheOptions{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	if dc.Verify() {
		t.Fatal("default DiskCache.Verify() = true, want false")
	}

	actionA := sha256.Sum256([]byte("action-A"))
	if _, hit, err := dc.Get(actionA); err != nil || hit {
		t.Fatalf("empty Get = (hit=%v, err=%v), want miss", hit, err)
	}

	payload := []byte("compiled object bytes v1")
	ref, err := dc.PutBytes(actionA, payload)
	if err != nil {
		t.Fatalf("PutBytes: %v", err)
	}
	wantDigest := sha256.Sum256(payload)
	if ref.Digest != wantDigest || ref.Size != int64(len(payload)) {
		t.Fatalf("PutBytes ref = %+v, want digest %x size %d", ref, wantDigest, len(payload))
	}

	// Verify consistent 0644 permissions on payload and action files on Unix.
	if runtime.GOOS != "windows" && runtime.GOOS != "wasip1" && runtime.GOOS != "js" {
		dInfo, err := os.Lstat(ref.Path)
		if err != nil {
			t.Fatal(err)
		}
		if dInfo.Mode().Perm()&0o444 != 0o444 {
			t.Fatalf("payload perm = %04o, expected world-readable consistent with action entry", dInfo.Mode().Perm())
		}
	}

	got, hit, err := dc.Get(actionA)
	if err != nil || !hit || got != ref {
		t.Fatalf("Get = (%+v, %v, %v), want (%+v, true, nil)", got, hit, err, ref)
	}
	diskBytes, err := os.ReadFile(got.Path)
	if err != nil || !bytes.Equal(diskBytes, payload) {
		t.Fatalf("payload on disk mismatch: err=%v len=%d", err, len(diskBytes))
	}

	// Symlink payload must be rejected as a miss (not followed as a cache hit).
	if runtime.GOOS != "windows" && runtime.GOOS != "wasip1" && runtime.GOOS != "js" {
		symTarget := filepath.Join(t.TempDir(), "fake-payload")
		if err := os.WriteFile(symTarget, payload, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(ref.Path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(symTarget, ref.Path); err != nil {
			t.Fatal(err)
		}
		if _, hit, err := dc.Get(actionA); err != nil || hit {
			t.Fatalf("symlink payload Get = (hit=%v, err=%v), want miss", hit, err)
		}
		_ = os.Remove(ref.Path)
	}

	// Corrupting the action entry must degrade gracefully to a miss (never panic).
	if err := os.WriteFile(dc.actionPath(actionA), []byte("corrupted"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, hit, err := dc.Get(actionA); err != nil || hit {
		t.Fatalf("corrupted action entry Get = (hit=%v, err=%v), want miss", hit, err)
	}

	// Restore valid entry and test Verify mode (LLGODEBUG=cacheverify=1).
	if _, err := dc.PutBytes(actionA, payload); err != nil {
		t.Fatal(err)
	}
	dcVerify, err := OpenDiskCache(dir, DiskCacheOptions{
		Verify: true,
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !dcVerify.Verify() {
		t.Fatal("verify DiskCache.Verify() = false, want true")
	}
	if _, hit, err := dcVerify.Get(actionA); err != nil || hit {
		t.Fatalf("Verify Get = (hit=%v, err=%v), want forced miss", hit, err)
	}
	if _, err := dcVerify.PutBytes(actionA, payload); err != nil {
		t.Fatalf("Verify PutBytes identical failed: %v", err)
	}
	if _, err := dcVerify.PutBytes(actionA, []byte("divergent object bytes")); !errors.Is(err, ErrCacheVerifyMismatch) {
		t.Fatalf("Verify PutBytes divergent err = %v, want ErrCacheVerifyMismatch", err)
	}
}

func TestDiskCacheGetOrBuildSharedInProcess(t *testing.T) {
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte("shared-runtime-archive"))
	var builds atomic.Int32
	const workers = 16
	refs := make([]ArtifactRef, workers)

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			ref, _, err := dc.GetOrBuildShared(key, func(workDir string, out io.Writer) error {
				if err := os.WriteFile(filepath.Join(workDir, "tmp.o"), []byte("ok"), 0o644); err != nil {
					return err
				}
				builds.Add(1)
				time.Sleep(15 * time.Millisecond)
				_, err := out.Write([]byte("runtime.a payload"))
				return err
			})
			if err != nil {
				t.Errorf("worker %d failed: %v", idx, err)
				return
			}
			refs[idx] = ref
		}(i)
	}
	wg.Wait()

	if got := builds.Load(); got != 1 {
		t.Fatalf("shared artifact built %d times across %d concurrent callers, want 1", got, workers)
	}
	for i := 1; i < workers; i++ {
		if refs[i] != refs[0] {
			t.Fatalf("worker %d ref %+v != worker 0 ref %+v", i, refs[i], refs[0])
		}
	}
}

func TestDiskCacheLockKeyMutualExclusion(t *testing.T) {
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte("lock-key-test"))

	var active atomic.Int32
	var maxActive atomic.Int32
	const workers = 8
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			unlock, err := dc.LockKey(key)
			if err != nil {
				t.Errorf("LockKey: %v", err)
				return
			}
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			active.Add(-1)
			if err := unlock(); err != nil {
				t.Errorf("unlock: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := maxActive.Load(); got != 1 {
		t.Fatalf("LockKey allowed %d concurrent holders, want 1", got)
	}

	var nilCache *DiskCache
	if nilCache.Verify() {
		t.Fatal("nil DiskCache.Verify() = true, want false")
	}
	unlock, err := nilCache.LockKey(key)
	if err != nil || unlock() != nil {
		t.Fatalf("nil DiskCache.LockKey failed: err=%v", err)
	}
}

func TestDiskCacheCrossProcessSharedLockHelper(t *testing.T) {
	cacheDir := os.Getenv("LLGO_DISKCACHE_TEST_SHARED_CACHE")
	counterFile := os.Getenv("LLGO_DISKCACHE_TEST_BUILD_COUNTER")
	if cacheDir == "" || counterFile == "" {
		return
	}
	dc, err := OpenDiskCache(cacheDir, DiskCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte("cross-proc-shared-stdlib"))
	ref, _, err := dc.GetOrBuildShared(key, func(workDir string, out io.Writer) error {
		f, err := os.OpenFile(counterFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		_, _ = f.WriteString("1\n")
		_ = f.Close()
		time.Sleep(40 * time.Millisecond)
		_, err = out.Write([]byte("shared-stdlib-object-bytes"))
		return err
	})
	if err != nil {
		t.Fatalf("child GetOrBuildShared failed: %v", err)
	}
	data, err := os.ReadFile(ref.Path)
	if err != nil || string(data) != "shared-stdlib-object-bytes" {
		t.Fatalf("child read corrupt payload: %q err=%v", data, err)
	}
}

func TestDiskCacheCrossProcessSharedLock(t *testing.T) {
	if !hasCrossProcessLock || runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		t.Skip("cross-process OS file locking not supported on this target")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Skipf("os.Executable unavailable: %v", err)
	}
	cacheDir := filepath.Join(t.TempDir(), "cache")
	counterFile := filepath.Join(t.TempDir(), "builds.log")

	const procs = 4
	var wg sync.WaitGroup
	errs := make([]error, procs)
	wg.Add(procs)
	for i := range procs {
		go func(idx int) {
			defer wg.Done()
			cmd := exec.Command(exe, "-test.run=^TestDiskCacheCrossProcessSharedLockHelper$")
			cmd.Env = append(os.Environ(),
				"LLGO_DISKCACHE_TEST_SHARED_CACHE="+cacheDir,
				"LLGO_DISKCACHE_TEST_BUILD_COUNTER="+counterFile,
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				errs[idx] = errors.New(string(out) + ": " + err.Error())
			}
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("child process %d failed: %v", i, e)
		}
	}
	raw, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read counter file: %v", err)
	}
	if lines := bytes.Count(raw, []byte("\n")); lines != 1 {
		t.Fatalf("expected cross-process shared build to run strictly once across %d processes, ran %d times", procs, lines)
	}
}

func TestDiskCacheTrimAndPublishFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	curTime := time.Unix(1_700_000_000, 0)
	dc, err := OpenDiskCache(dir, DiskCacheOptions{
		MtimeInterval: 1 * time.Hour,
		TrimInterval:  24 * time.Hour,
		TrimLimit:     5 * 24 * time.Hour,
		Now:           func() time.Time { return curTime },
	})
	if err != nil {
		t.Fatal(err)
	}

	kOld := sha256.Sum256([]byte("old-action"))
	kActive := sha256.Sum256([]byte("active-action"))
	if _, err := dc.PutBytes(kOld, []byte("old-payload")); err != nil {
		t.Fatal(err)
	}
	if _, err := dc.PutBytes(kActive, []byte("active-payload")); err != nil {
		t.Fatal(err)
	}

	oldTS := curTime.Add(-10 * 24 * time.Hour)
	// Orphaned put-* (old -> removed) and fresh put-* (young -> preserved!).
	oldPut := filepath.Join(dir, "tmp", "put-orphan")
	if err := os.WriteFile(oldPut, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(oldPut, oldTS, oldTS)

	freshPut := filepath.Join(dir, "tmp", "put-active")
	if err := os.WriteFile(freshPut, []byte("in-flight"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Orphaned .llgo-pub-* in cache root and shard, plus orphaned work/build-* dir.
	rootPub := filepath.Join(dir, ".llgo-pub-crashed")
	if err := os.WriteFile(rootPub, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(rootPub, oldTS, oldTS)

	shardPub := filepath.Join(filepath.Dir(dc.actionPath(kOld)), ".llgo-pub-shard")
	if err := os.WriteFile(shardPub, []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(shardPub, oldTS, oldTS)

	orphanWork := filepath.Join(dir, "work", "build-crashed")
	if err := os.MkdirAll(orphanWork, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphanWork, "a.o"), []byte("obj"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(orphanWork, oldTS, oldTS)

	// Advance 4 days, touch kActive via Get, and refresh freshPut at day 5 so it's within cutoff.
	curTime = curTime.Add(4 * 24 * time.Hour)
	if _, hit, err := dc.Get(kActive); err != nil || !hit {
		t.Fatalf("kActive Get at day 4 failed: hit=%v err=%v", hit, err)
	}
	curTime = curTime.Add(2 * 24 * time.Hour) // day 6
	recentTS := curTime.Add(-2 * time.Hour)
	_ = os.Chtimes(freshPut, recentTS, recentTS)

	stats, err := dc.Trim()
	if err != nil {
		t.Fatalf("Trim: %v", err)
	}
	if stats.Skipped || stats.RemovedFiles < 6 || stats.RetainedFiles != 2 {
		t.Fatalf("unexpected Trim stats: %+v", stats)
	}
	if _, hit, _ := dc.Get(kOld); hit {
		t.Fatal("expired kOld should have been evicted by Trim")
	}
	if _, hit, err := dc.Get(kActive); err != nil || !hit {
		t.Fatalf("recently used kActive must survive Trim: hit=%v err=%v", hit, err)
	}
	if _, err := os.Stat(freshPut); err != nil {
		t.Fatalf("recent in-flight tmp/put-active must NOT be deleted by Trim: %v", err)
	}
	for _, gone := range []string{oldPut, rootPub, shardPub, orphanWork} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected stale orphan %q to be removed by Trim, stat err=%v", gone, err)
		}
	}

	// Second Trim within TrimInterval (24h) must skip cleanly.
	curTime = curTime.Add(2 * time.Hour)
	stats2, err := dc.Trim()
	if err != nil || !stats2.Skipped {
		t.Fatalf("second Trim within TrimInterval = (%+v, %v), want Skipped=true", stats2, err)
	}

	// A far-future trim.txt timestamp (clock skew) MUST NOT disable trimming forever.
	futureTS := fmt.Appendf(nil, "%d\n", curTime.Add(48*time.Hour).Unix())
	if err := PublishFile(filepath.Join(dir, "trim.txt"), futureTS, 0o644); err != nil {
		t.Fatal(err)
	}
	stats3, err := dc.Trim()
	if err != nil || stats3.Skipped {
		t.Fatalf("Trim with far-future trim.txt = (%+v, %v), want Skipped=false", stats3, err)
	}

	// Verify PublishFile and PublishFromFile atomic replacement with zero leftover temp files.
	outDir := t.TempDir()
	dst := filepath.Join(outDir, "app.bin")
	if err := PublishFile(dst, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := PublishFile(dst, []byte("v2-longer"), 0o755); err != nil {
		t.Fatal(err)
	}
	gotBytes, err := os.ReadFile(dst)
	if err != nil || string(gotBytes) != "v2-longer" {
		t.Fatalf("PublishFile content = %q err=%v", gotBytes, err)
	}
	src := filepath.Join(t.TempDir(), "src.bin")
	if err := os.WriteFile(src, []byte("v3-streamed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := PublishFromFile(dst, src, 0o755); err != nil {
		t.Fatal(err)
	}
	gotBytes, err = os.ReadFile(dst)
	if err != nil || string(gotBytes) != "v3-streamed" {
		t.Fatalf("PublishFromFile content = %q err=%v", gotBytes, err)
	}
	entries, err := os.ReadDir(outDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected zero leftover temp files in %s, got %d entries", outDir, len(entries))
	}
}

func TestDiskCacheRecoversWhenTmpOrShardDirsRemoved(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	dc, err := OpenDiskCache(dir, DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}

	k1 := sha256.Sum256([]byte("recover-action-1"))
	k2 := sha256.Sum256([]byte("recover-action-2"))
	payload := []byte("recoverable-cache-payload")

	ref1, err := dc.PutBytes(k1, payload)
	if err != nil {
		t.Fatalf("initial PutBytes: %v", err)
	}

	// Simulate external cache cleanup removing both tmp/ and the data shard dir
	// after tmpCreated and shardCreated[outputID[0]] were memoized.
	if err := os.RemoveAll(filepath.Join(dir, "tmp")); err != nil {
		t.Fatalf("remove tmp dir: %v", err)
	}
	if err := os.RemoveAll(filepath.Dir(ref1.Path)); err != nil {
		t.Fatalf("remove shard dir: %v", err)
	}

	ref2, err := dc.PutBytes(k2, payload)
	if err != nil {
		t.Fatalf("PutBytes after external dir removal failed: %v", err)
	}
	got, hit, err := dc.Get(k2)
	if err != nil || !hit || got != ref2 {
		t.Fatalf("Get(k2) = (%+v, %v, %v), want (%+v, true, nil)", got, hit, err, ref2)
	}
	raw, err := os.ReadFile(got.Path)
	if err != nil || !bytes.Equal(raw, payload) {
		t.Fatalf("payload readback mismatch: err=%v got=%q", err, raw)
	}
}

func TestDiskCacheAlias(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	dc, err := OpenDiskCache(dir, DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}

	k1 := sha256.Sum256([]byte("alias-src-key"))
	k2 := sha256.Sum256([]byte("alias-dst-key"))
	payload := []byte("shared-object-bytes")

	ref1, err := dc.PutBytes(k1, payload)
	if err != nil {
		t.Fatalf("PutBytes(k1): %v", err)
	}
	aliased, err := dc.Alias(k2, ref1)
	if err != nil {
		t.Fatalf("Alias(k2): %v", err)
	}
	if aliased != ref1 {
		t.Fatalf("Alias ref = %+v, want %+v", aliased, ref1)
	}
	got, hit, err := dc.Get(k2)
	if err != nil || !hit || got != ref1 {
		t.Fatalf("Get(k2) = (%+v, %v, %v), want (%+v, true, nil)", got, hit, err, ref1)
	}

	// Alias must reject missing or size-mismatched payloads.
	if _, err := dc.Alias(k2, ArtifactRef{Digest: sha256.Sum256([]byte("missing")), Size: 10}); err == nil {
		t.Fatal("Alias accepted missing payload")
	}
	if _, err := dc.Alias(k2, ArtifactRef{Digest: ref1.Digest, Size: ref1.Size + 1}); err == nil {
		t.Fatal("Alias accepted size-mismatched payload")
	}

	// Verify mode enforces determinism on Alias as well.
	dcVerify, err := OpenDiskCache(dir, DiskCacheOptions{Verify: true})
	if err != nil {
		t.Fatalf("OpenDiskCache(verify): %v", err)
	}
	k3 := sha256.Sum256([]byte("alias-other-payload"))
	refOther, err := dc.PutBytes(k3, []byte("different-object-bytes"))
	if err != nil {
		t.Fatalf("PutBytes(k3): %v", err)
	}
	if _, err := dcVerify.Alias(k2, ref1); err != nil {
		t.Fatalf("Alias verify matching digest failed: %v", err)
	}
	if _, err := dcVerify.Alias(k2, refOther); !errors.Is(err, ErrCacheVerifyMismatch) {
		t.Fatalf("Alias verify mismatch err = %v, want ErrCacheVerifyMismatch", err)
	}
}

func TestOpenDiskCacheSecurityAndDefaultCacheDir(t *testing.T) {
	t.Run("missing_user_cache_dir_returns_error", func(t *testing.T) {
		t.Setenv("HOME", "")
		t.Setenv("XDG_CACHE_HOME", "")
		t.Setenv("LOCALAPPDATA", "")
		t.Setenv("APPDATA", "")
		if dir, err := DefaultCacheDir(); err == nil {
			t.Fatalf("expected DefaultCacheDir to fail when user cache env is unset, got %q", dir)
		}
	})

	t.Run("marker_and_rejects_regular_file", func(t *testing.T) {
		cacheDir := filepath.Join(t.TempDir(), "llgo-cache")
		if IsDiskCacheDir(cacheDir) {
			t.Fatal("non-existent dir must not report IsDiskCacheDir=true")
		}
		dc, err := OpenDiskCache(cacheDir, DiskCacheOptions{})
		if err != nil {
			t.Fatalf("OpenDiskCache: %v", err)
		}
		if dc.Dir() != cacheDir || !IsDiskCacheDir(cacheDir) {
			t.Fatalf("expected IsDiskCacheDir(%q) == true after OpenDiskCache", cacheDir)
		}
		regFile := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(regFile, []byte("file"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenDiskCache(regFile, DiskCacheOptions{}); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("expected OpenDiskCache on regular file to fail with not a directory, got %v", err)
		}
	})

	if runtime.GOOS == "windows" || runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		return
	}

	t.Run("created_with_0700", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "fresh-cache")
		if _, err := OpenDiskCache(dir, DiskCacheOptions{}); err != nil {
			t.Fatalf("OpenDiskCache(fresh): %v", err)
		}
		info, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o700 {
			t.Fatalf("fresh cache dir perm = %04o, want 0700", perm)
		}
	})

	t.Run("rejects_symlink", func(t *testing.T) {
		realDir := filepath.Join(t.TempDir(), "real")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		symDir := filepath.Join(t.TempDir(), "sym-cache")
		if err := os.Symlink(realDir, symDir); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenDiskCache(symDir, DiskCacheOptions{}); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected OpenDiskCache to reject symlink, got %v", err)
		}
	})

	t.Run("rejects_group_or_world_writable", func(t *testing.T) {
		for _, mode := range []os.FileMode{0o777, 0o775, 0o702} {
			dir := filepath.Join(t.TempDir(), fmt.Sprintf("mode-%04o", mode))
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			if _, err := OpenDiskCache(dir, DiskCacheOptions{}); err == nil || !strings.Contains(err.Error(), "insecure permissions") {
				t.Fatalf("expected OpenDiskCache to reject mode %04o dir, got %v", mode, err)
			}
		}
	})
}

func TestDiskCacheBypassReads(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "bypass-cache")
	dc, err := OpenDiskCache(cacheDir, DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	key := sha256.Sum256([]byte("bypass-action"))
	if _, err := dc.PutBytes(key, []byte("initial-value")); err != nil {
		t.Fatalf("PutBytes(initial): %v", err)
	}
	if !dc.Has(key) {
		t.Fatal("expected normal cache Has(key) == true")
	}

	bypass, err := OpenDiskCache(cacheDir, DiskCacheOptions{BypassReads: true})
	if err != nil {
		t.Fatalf("OpenDiskCache(BypassReads): %v", err)
	}
	if bypass.Has(key) {
		t.Fatal("expected BypassReads Has(key) == false")
	}
	if _, hit, err := bypass.Get(key); err != nil || hit {
		t.Fatalf("BypassReads Get(key) = (hit=%v, err=%v), want (false, nil)", hit, err)
	}
	if _, err := bypass.PutBytes(key, []byte("rebuilt-value")); err != nil {
		t.Fatalf("BypassReads PutBytes(rebuilt): %v", err)
	}

	ref, hit, err := dc.Get(key)
	if err != nil || !hit {
		t.Fatalf("normal cache Get after BypassReads Put = (hit=%v, err=%v), want (true, nil)", hit, err)
	}
	got, err := os.ReadFile(ref.Path)
	if err != nil || string(got) != "rebuilt-value" {
		t.Fatalf("cached payload = (%q, %v), want %q", got, err, "rebuilt-value")
	}
}
