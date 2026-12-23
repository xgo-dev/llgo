package dag

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDiskCacheTwoTierPublishAndVerify(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	dc, err := OpenDiskCache(dir, DiskCacheOptions{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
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

	got, hit, err := dc.Get(actionA)
	if err != nil || !hit || got != ref {
		t.Fatalf("Get = (%+v, %v, %v), want (%+v, true, nil)", got, hit, err, ref)
	}
	diskBytes, err := os.ReadFile(got.Path)
	if err != nil || !bytes.Equal(diskBytes, payload) {
		t.Fatalf("payload on disk mismatch: err=%v len=%d", err, len(diskBytes))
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
	// Verify mode always forces Get miss.
	if _, hit, err := dcVerify.Get(actionA); err != nil || hit {
		t.Fatalf("Verify Get = (hit=%v, err=%v), want forced miss", hit, err)
	}
	// Identical rebuild succeeds.
	if _, err := dcVerify.PutBytes(actionA, payload); err != nil {
		t.Fatalf("Verify PutBytes identical failed: %v", err)
	}
	// Non-deterministic rebuild returns ErrCacheVerifyMismatch.
	if _, err := dcVerify.PutBytes(actionA, []byte("divergent object bytes")); !errors.Is(err, ErrCacheVerifyMismatch) {
		t.Fatalf("Verify PutBytes divergent err = %v, want ErrCacheVerifyMismatch", err)
	}
}

func TestDiskCacheGetOrBuildSharedInProcess(t *testing.T) {
	dc, err := OpenDiskCache(t.TempDir(), DiskCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte("shared-runtime-archive"))
	var builds atomic.Int32
	const workers = 16
	refs := make([]ArtifactRef, workers)
	hits := make([]bool, workers)

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			ref, hit, err := dc.GetOrBuildShared(key, func(workDir string) ([]byte, error) {
				// Confirm each builder gets a real private writable workDir.
				if err := os.WriteFile(filepath.Join(workDir, "tmp.o"), []byte("ok"), 0o644); err != nil {
					return nil, err
				}
				builds.Add(1)
				time.Sleep(15 * time.Millisecond)
				return []byte("runtime.a payload"), nil
			})
			if err != nil {
				t.Errorf("worker %d failed: %v", idx, err)
				return
			}
			refs[idx] = ref
			hits[idx] = hit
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

func TestDiskCacheCrossProcessSharedLockHelper(t *testing.T) {
	cacheDir := os.Getenv("LLGO_DAG_TEST_SHARED_CACHE")
	counterFile := os.Getenv("LLGO_DAG_TEST_BUILD_COUNTER")
	if cacheDir == "" || counterFile == "" {
		return
	}
	dc, err := OpenDiskCache(cacheDir, DiskCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte("cross-proc-shared-stdlib"))
	ref, _, err := dc.GetOrBuildShared(key, func(workDir string) ([]byte, error) {
		f, err := os.OpenFile(counterFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return nil, err
		}
		_, _ = f.WriteString("1\n")
		_ = f.Close()
		time.Sleep(40 * time.Millisecond)
		return []byte("shared-stdlib-object-bytes"), nil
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
	if runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		t.Skip("multi-process subprocess test requires OS exec support")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Skipf("os.Executable unavailable: %v", err)
	}
	cacheDir := t.TempDir()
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
				"LLGO_DAG_TEST_SHARED_CACHE="+cacheDir,
				"LLGO_DAG_TEST_BUILD_COUNTER="+counterFile,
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
	dir := t.TempDir()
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

	// Simulate an orphaned temp file left by a crashed publisher.
	orphan := filepath.Join(dir, "tmp", "put-orphan")
	if err := os.WriteFile(orphan, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTS := curTime.Add(-10 * 24 * time.Hour)
	_ = os.Chtimes(orphan, oldTS, oldTS)

	// Advance 4 days and touch kActive via Get -> markUsed updates its mtime.
	curTime = curTime.Add(4 * 24 * time.Hour)
	if _, hit, err := dc.Get(kActive); err != nil || !hit {
		t.Fatalf("kActive Get at day 4 failed: hit=%v err=%v", hit, err)
	}

	// Advance another 2 days (day 6: kOld is 6d old > 5d+1h cutoff; kActive is 2d old).
	curTime = curTime.Add(2 * 24 * time.Hour)
	stats, err := dc.Trim()
	if err != nil {
		t.Fatalf("Trim: %v", err)
	}
	if stats.Skipped || stats.RemovedFiles < 3 || stats.RetainedFiles != 2 {
		t.Fatalf("unexpected Trim stats: %+v", stats)
	}
	if _, hit, _ := dc.Get(kOld); hit {
		t.Fatal("expired kOld should have been evicted by Trim")
	}
	if _, hit, err := dc.Get(kActive); err != nil || !hit {
		t.Fatalf("recently used kActive must survive Trim: hit=%v err=%v", hit, err)
	}

	// Second Trim within TrimInterval (24h) must skip cleanly.
	curTime = curTime.Add(2 * time.Hour)
	stats2, err := dc.Trim()
	if err != nil || !stats2.Skipped {
		t.Fatalf("second Trim within TrimInterval = (%+v, %v), want Skipped=true", stats2, err)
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

func TestArtifactFlightDedupAndAbortSafety(t *testing.T) {
	var fl ArtifactFlight
	key := sha256.Sum256([]byte("obj-key"))
	want := ArtifactRef{Path: "/cache/ab/cd-d", Digest: sha256.Sum256([]byte("obj")), Size: 4 << 20}

	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	const waiters = 8
	var wg sync.WaitGroup
	wg.Add(waiters)
	for range waiters {
		go func() {
			defer wg.Done()
			ref, err := fl.Do(key, func() (ArtifactRef, error) {
				calls.Add(1)
				close(started)
				<-release
				return want, nil
			})
			if err != nil || ref != want {
				t.Errorf("ArtifactFlight.Do = (%+v, %v), want (%+v, nil)", ref, err, want)
			}
		}()
	}
	<-started
	for fl.Waiters(key) < waiters-1 {
		runtime.Gosched()
	}
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("ArtifactFlight called build %d times, want 1", calls.Load())
	}

	// Panic (including panic(nil) under GODEBUG=panicnil=1) must wake waiters with
	// an error and clear the slot for retry.
	t.Run("leader_panic_nil_and_retry", func(t *testing.T) {
		t.Setenv("GODEBUG", "panicnil=1")
		pKey := sha256.Sum256([]byte("panic-nil-key"))
		leaderReady := make(chan struct{})
		leaderGo := make(chan struct{})
		waiterDone := make(chan error, 1)

		go func() {
			<-leaderReady
			_, err := fl.Do(pKey, func() (ArtifactRef, error) {
				return ArtifactRef{}, errors.New("follower should not execute")
			})
			waiterDone <- err
		}()

		var recovered any
		didPanic := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					recovered = r
				}
			}()
			_, _ = fl.Do(pKey, func() (ArtifactRef, error) {
				close(leaderReady)
				for fl.Waiters(pKey) == 0 {
					runtime.Gosched()
				}
				close(leaderGo)
				didPanic = true
				panic(nil)
			})
		}()
		<-leaderGo
		_ = recovered
		if !didPanic {
			t.Fatal("leader did not execute panic")
		}
		if err := <-waiterDone; !errors.Is(err, errInFlightAborted) {
			t.Fatalf("waiter error = %v, want errInFlightAborted", err)
		}
		// Retry on the same key must now succeed.
		got, err := fl.Do(pKey, func() (ArtifactRef, error) { return want, nil })
		if err != nil || got != want {
			t.Fatalf("retry after panic = (%+v, %v), want (%+v, nil)", got, err, want)
		}
	})
}
