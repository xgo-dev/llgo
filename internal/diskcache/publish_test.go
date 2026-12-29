package diskcache

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func installRetryTestHooks(t *testing.T) *[]time.Duration {
	t.Helper()
	origRename := renameFileFn
	origRead := readFileFn
	origLstat := lstatFn
	origTransient := transientAccessErrFn
	origSleep := retrySleepFn

	var sleeps []time.Duration
	transientAccessErrFn = func(err error) bool {
		return errors.Is(err, os.ErrPermission)
	}
	retrySleepFn = func(d time.Duration) {
		sleeps = append(sleeps, d)
	}
	t.Cleanup(func() {
		renameFileFn = origRename
		readFileFn = origRead
		lstatFn = origLstat
		transientAccessErrFn = origTransient
		retrySleepFn = origSleep
	})
	return &sleeps
}

func assertNoPublishTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		t.Fatalf("ReadDir(%q): %v", dir, err)
	}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".llgo-pub-") || strings.HasPrefix(ent.Name(), "put-") {
			t.Fatalf("leftover temporary file %q in %q", ent.Name(), dir)
		}
	}
}

func TestPublishFileTransientRenameRecovery(t *testing.T) {
	t.Run("recovers_after_transient_permission_errors", func(t *testing.T) {
		sleeps := installRetryTestHooks(t)
		dir := t.TempDir()
		dst := filepath.Join(dir, "entry.dat")

		var attempts int
		renameFileFn = func(src, target string) error {
			attempts++
			if attempts <= 3 {
				return &os.LinkError{Op: "rename", Old: src, New: target, Err: os.ErrPermission}
			}
			return os.Rename(src, target)
		}

		want := []byte("published-after-retries")
		if err := PublishFile(dst, want, 0o644); err != nil {
			t.Fatalf("PublishFile failed after transient errors: %v", err)
		}
		if attempts != 4 {
			t.Fatalf("rename attempts = %d, want 4", attempts)
		}
		if len(*sleeps) != 3 {
			t.Fatalf("retry sleeps = %d, want 3", len(*sleeps))
		}
		for i, d := range *sleeps {
			if d <= 0 || d > transientMaxDelay*2 {
				t.Fatalf("sleep[%d] = %v, out of expected bounded range", i, d)
			}
		}
		got, err := os.ReadFile(dst)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("destination content = (%q, %v), want %q", got, err, want)
		}
		assertNoPublishTempFiles(t, dir)
	})

	t.Run("does_not_retry_non_transient_error", func(t *testing.T) {
		sleeps := installRetryTestHooks(t)
		dir := t.TempDir()
		dst := filepath.Join(dir, "entry.dat")
		fatalErr := errors.New("simulated non-transient rename failure")

		var attempts int
		renameFileFn = func(src, target string) error {
			attempts++
			return &os.LinkError{Op: "rename", Old: src, New: target, Err: fatalErr}
		}

		err := PublishFile(dst, []byte("payload"), 0o644)
		if !errors.Is(err, fatalErr) {
			t.Fatalf("PublishFile err = %v, want %v", err, fatalErr)
		}
		if attempts != 1 {
			t.Fatalf("rename attempts = %d, want 1", attempts)
		}
		if len(*sleeps) != 0 {
			t.Fatalf("retry sleeps = %d, want 0", len(*sleeps))
		}
		assertNoPublishTempFiles(t, dir)
	})
}

func TestPublishFileFallbackMatchingVsMismatchingContent(t *testing.T) {
	t.Run("matching_content_succeeds", func(t *testing.T) {
		sleeps := installRetryTestHooks(t)
		dir := t.TempDir()
		dst := filepath.Join(dir, "same.dat")
		content := []byte("identical-published-bytes")
		if err := os.WriteFile(dst, content, 0o644); err != nil {
			t.Fatal(err)
		}

		var attempts int
		renameFileFn = func(src, target string) error {
			attempts++
			return &os.LinkError{Op: "rename", Old: src, New: target, Err: os.ErrPermission}
		}

		if err := PublishFile(dst, content, 0o644); err != nil {
			t.Fatalf("PublishFile with identical destination failed: %v", err)
		}
		if attempts != 1+transientRenameRetries {
			t.Fatalf("rename attempts = %d, want %d", attempts, 1+transientRenameRetries)
		}
		if len(*sleeps) != transientRenameRetries {
			t.Fatalf("retry sleeps = %d, want %d", len(*sleeps), transientRenameRetries)
		}
		assertNoPublishTempFiles(t, dir)
	})

	t.Run("mismatching_content_errors", func(t *testing.T) {
		installRetryTestHooks(t)
		dir := t.TempDir()
		dst := filepath.Join(dir, "diff.dat")
		if err := os.WriteFile(dst, []byte("old-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}

		renameFileFn = func(src, target string) error {
			return &os.LinkError{Op: "rename", Old: src, New: target, Err: os.ErrPermission}
		}

		err := PublishFile(dst, []byte("new-bytes"), 0o644)
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("PublishFile mismatching destination err = %v, want os.ErrPermission", err)
		}
		got, rerr := os.ReadFile(dst)
		if rerr != nil || string(got) != "old-bytes" {
			t.Fatalf("destination corrupted: got=%q err=%v", got, rerr)
		}
		assertNoPublishTempFiles(t, dir)
	})

	t.Run("missing_destination_errors", func(t *testing.T) {
		installRetryTestHooks(t)
		dir := t.TempDir()
		dst := filepath.Join(dir, "missing.dat")

		renameFileFn = func(src, target string) error {
			return &os.LinkError{Op: "rename", Old: src, New: target, Err: os.ErrPermission}
		}

		err := PublishFile(dst, []byte("bytes"), 0o644)
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("PublishFile missing destination err = %v, want os.ErrPermission", err)
		}
		assertNoPublishTempFiles(t, dir)
	})

	t.Run("publish_from_file_matching_and_mismatching", func(t *testing.T) {
		installRetryTestHooks(t)
		dir := t.TempDir()
		src := filepath.Join(dir, "src.bin")
		dst := filepath.Join(dir, "dst.bin")
		if err := os.WriteFile(src, []byte("binary-v1"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte("binary-v1"), 0o644); err != nil {
			t.Fatal(err)
		}

		renameFileFn = func(oldPath, newPath string) error {
			return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: os.ErrPermission}
		}

		if err := PublishFromFile(dst, src, 0o755); err != nil {
			t.Fatalf("PublishFromFile matching destination failed: %v", err)
		}
		assertNoPublishTempFiles(t, dir)

		if err := os.WriteFile(src, []byte("binary-v2"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := PublishFromFile(dst, src, 0o755); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("PublishFromFile mismatching destination err = %v, want os.ErrPermission", err)
		}
		assertNoPublishTempFiles(t, dir)
	})
}

func TestDiskCacheActionPublishFallbackAndRecovery(t *testing.T) {
	t.Run("transient_payload_and_action_rename_recovery", func(t *testing.T) {
		sleeps := installRetryTestHooks(t)
		dir := filepath.Join(t.TempDir(), "cache")
		dc, err := OpenDiskCache(dir, DiskCacheOptions{})
		if err != nil {
			t.Fatal(err)
		}

		var dataFails, actionFails int
		renameFileFn = func(src, dst string) error {
			if strings.HasSuffix(dst, "-d") && dataFails < 2 {
				dataFails++
				return &os.LinkError{Op: "rename", Old: src, New: dst, Err: os.ErrPermission}
			}
			if strings.HasSuffix(dst, "-a") && actionFails < 3 {
				actionFails++
				return &os.LinkError{Op: "rename", Old: src, New: dst, Err: os.ErrPermission}
			}
			return os.Rename(src, dst)
		}

		key := sha256.Sum256([]byte("transient-put-key"))
		payload := []byte("compiled-entry-main-object")
		ref, err := dc.PutBytes(key, payload)
		if err != nil {
			t.Fatalf("PutBytes failed after transient rename errors: %v", err)
		}
		if dataFails != 2 || actionFails != 3 {
			t.Fatalf("expected 2 data fails and 3 action fails, got %d and %d", dataFails, actionFails)
		}
		if len(*sleeps) != 5 {
			t.Fatalf("retry sleeps = %d, want 5", len(*sleeps))
		}
		got, hit, err := dc.Get(key)
		if err != nil || !hit || got != ref {
			t.Fatalf("Get = (%+v, %v, %v), want (%+v, true, nil)", got, hit, err, ref)
		}
		assertNoPublishTempFiles(t, filepath.Dir(dc.actionPath(key)))
		assertNoPublishTempFiles(t, filepath.Join(dir, "tmp"))
	})

	t.Run("permanent_permission_error_matching_vs_mismatching_action_record", func(t *testing.T) {
		installRetryTestHooks(t)
		dir := filepath.Join(t.TempDir(), "cache")
		curTime := time.Unix(1_700_000_000, 0)
		dc, err := OpenDiskCache(dir, DiskCacheOptions{
			Now: func() time.Time { return curTime },
		})
		if err != nil {
			t.Fatal(err)
		}

		key := sha256.Sum256([]byte("shared-entry-main-action"))
		payloadV1 := []byte("entry-main-v1")
		refV1, err := dc.PutBytes(key, payloadV1)
		if err != nil {
			t.Fatalf("seed PutBytes(v1): %v", err)
		}

		keyOther := sha256.Sum256([]byte("other-action-v2"))
		payloadV2 := []byte("entry-main-v2-different")
		refV2, err := dc.PutBytes(keyOther, payloadV2)
		if err != nil {
			t.Fatalf("seed PutBytes(v2): %v", err)
		}

		// Advance clock so formatActionRecord produces different bytes for the
		// same (outputID, size) pair, verifying semantic record matching rather
		// than exact byte equality.
		curTime = curTime.Add(5 * time.Second)
		aPath := dc.actionPath(key)
		renameFileFn = func(src, dst string) error {
			if dst == aPath || dst == refV1.Path {
				return &os.LinkError{Op: "rename", Old: src, New: dst, Err: os.ErrPermission}
			}
			return os.Rename(src, dst)
		}

		gotV1, err := dc.PutBytes(key, payloadV1)
		if err != nil {
			t.Fatalf("PutBytes matching (outputID, size) failed under permanent rename error: %v", err)
		}
		if gotV1 != refV1 {
			t.Fatalf("PutBytes ref = %+v, want %+v", gotV1, refV1)
		}
		if _, err := dc.Alias(key, refV1); err != nil {
			t.Fatalf("Alias matching (outputID, size) failed under permanent rename error: %v", err)
		}
		assertNoPublishTempFiles(t, filepath.Dir(aPath))
		assertNoPublishTempFiles(t, filepath.Join(dir, "tmp"))

		// Mismatching payload or alias MUST still report an error.
		if _, err := dc.PutBytes(key, payloadV2); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("PutBytes mismatching action record err = %v, want os.ErrPermission", err)
		}
		if _, err := dc.Alias(key, refV2); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("Alias mismatching action record err = %v, want os.ErrPermission", err)
		}
		assertNoPublishTempFiles(t, filepath.Dir(aPath))
		assertNoPublishTempFiles(t, filepath.Join(dir, "tmp"))
	})
}

func TestDiskCacheGetTransientReadAndLstat(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	dc, err := OpenDiskCache(dir, DiskCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte("get-resilience-key"))
	ref, err := dc.PutBytes(key, []byte("cached-object-bytes"))
	if err != nil {
		t.Fatal(err)
	}
	aPath := dc.actionPath(key)

	t.Run("recovers_transient_read_error", func(t *testing.T) {
		sleeps := installRetryTestHooks(t)
		var reads int
		readFileFn = func(path string) ([]byte, error) {
			if path == aPath {
				reads++
				if reads <= 2 {
					return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrPermission}
				}
			}
			return os.ReadFile(path)
		}

		got, hit, err := dc.Get(key)
		if err != nil || !hit || got != ref {
			t.Fatalf("Get = (%+v, %v, %v), want (%+v, true, nil)", got, hit, err, ref)
		}
		if reads != 3 || len(*sleeps) != 2 {
			t.Fatalf("reads=%d sleeps=%d, want 3 and 2", reads, len(*sleeps))
		}
	})

	t.Run("permanent_transient_read_error_becomes_clean_miss", func(t *testing.T) {
		sleeps := installRetryTestHooks(t)
		readFileFn = func(path string) ([]byte, error) {
			if path == aPath {
				return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrPermission}
			}
			return os.ReadFile(path)
		}

		got, hit, err := dc.Get(key)
		if err != nil || hit || got != (ArtifactRef{}) {
			t.Fatalf("Get = (%+v, %v, %v), want clean miss (zero, false, nil)", got, hit, err)
		}
		if len(*sleeps) != transientReadRetries {
			t.Fatalf("retry sleeps = %d, want %d", len(*sleeps), transientReadRetries)
		}
	})

	t.Run("transient_lstat_recovery_and_clean_miss", func(t *testing.T) {
		installRetryTestHooks(t)
		var aStats int
		lstatFn = func(path string) (os.FileInfo, error) {
			if path == aPath {
				aStats++
				if aStats <= 2 {
					return nil, &os.PathError{Op: "lstat", Path: path, Err: os.ErrPermission}
				}
			}
			return os.Lstat(path)
		}

		got, hit, err := dc.Get(key)
		if err != nil || !hit || got != ref {
			t.Fatalf("Get after transient lstat = (%+v, %v, %v), want (%+v, true, nil)", got, hit, err, ref)
		}

		lstatFn = func(path string) (os.FileInfo, error) {
			if path == ref.Path {
				return nil, &os.PathError{Op: "lstat", Path: path, Err: os.ErrPermission}
			}
			return os.Lstat(path)
		}
		got, hit, err = dc.Get(key)
		if err != nil || hit || got != (ArtifactRef{}) {
			t.Fatalf("Get with inaccessible data file = (%+v, %v, %v), want clean miss", got, hit, err)
		}
	})

	t.Run("non_transient_read_error_propagates", func(t *testing.T) {
		installRetryTestHooks(t)
		ioErr := errors.New("simulated hard i/o error")
		readFileFn = func(path string) ([]byte, error) {
			if path == aPath {
				return nil, ioErr
			}
			return os.ReadFile(path)
		}

		_, hit, err := dc.Get(key)
		if hit || !errors.Is(err, ioErr) {
			t.Fatalf("Get non-transient err = (hit=%v, err=%v), want (false, %v)", hit, err, ioErr)
		}
	})
}

func TestDiskCacheHighConcurrencySameKeyStress(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	dc, err := OpenDiskCache(dir, DiskCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pubDir := t.TempDir()
	pubDst := filepath.Join(pubDir, "shared.txt")

	key := sha256.Sum256([]byte("high-contention-entry-main"))
	aliasKey := sha256.Sum256([]byte("high-contention-alias"))
	payload := bytes.Repeat([]byte("entry-main-object-payload-"), 64)
	wantDigest := sha256.Sum256(payload)
	wantSize := int64(len(payload))

	const (
		workers    = 24
		iterations = 40
	)
	var hits atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(id int) {
			defer wg.Done()
			for i := range iterations {
				switch (id + i) % 4 {
				case 0:
					ref, err := dc.PutBytes(key, payload)
					if err != nil {
						t.Errorf("worker %d iter %d PutBytes: %v", id, i, err)
						return
					}
					if ref.Digest != wantDigest || ref.Size != wantSize {
						t.Errorf("worker %d iter %d unexpected ref %+v", id, i, ref)
						return
					}
				case 1:
					ref, hit, err := dc.Get(key)
					if err != nil {
						t.Errorf("worker %d iter %d Get: %v", id, i, err)
						return
					}
					if hit {
						hits.Add(1)
						if ref.Digest != wantDigest || ref.Size != wantSize {
							t.Errorf("worker %d iter %d corrupt ref %+v", id, i, ref)
							return
						}
						raw, rerr := os.ReadFile(ref.Path)
						if rerr != nil || !bytes.Equal(raw, payload) {
							t.Errorf("worker %d iter %d payload mismatch: err=%v len=%d", id, i, rerr, len(raw))
							return
						}
					}
				case 2:
					ref, err := dc.Put(key, bytes.NewReader(payload))
					if err != nil {
						t.Errorf("worker %d iter %d Put: %v", id, i, err)
						return
					}
					if _, err := dc.Alias(aliasKey, ref); err != nil {
						t.Errorf("worker %d iter %d Alias: %v", id, i, err)
						return
					}
				case 3:
					if err := PublishFile(pubDst, []byte("shared-file-content"), 0o644); err != nil {
						t.Errorf("worker %d iter %d PublishFile: %v", id, i, err)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()

	if hits.Load() == 0 {
		t.Fatal("expected at least one concurrent Get hit")
	}
	for _, k := range [][32]byte{key, aliasKey} {
		ref, hit, err := dc.Get(k)
		if err != nil || !hit || ref.Digest != wantDigest || ref.Size != wantSize {
			t.Fatalf("final Get(%x) = (%+v, %v, %v), want valid hit", k[:4], ref, hit, err)
		}
		assertNoPublishTempFiles(t, filepath.Dir(dc.actionPath(k)))
	}
	assertNoPublishTempFiles(t, filepath.Join(dir, "tmp"))
	assertNoPublishTempFiles(t, pubDir)
}

func TestDiskCacheSkipsRedundantRenamesAndHandlesNoReplaceRace(t *testing.T) {
	t.Run("skips_redundant_renames_for_existing_payload_and_action", func(t *testing.T) {
		installRetryTestHooks(t)
		dir := filepath.Join(t.TempDir(), "cache")
		dc, err := OpenDiskCache(dir, DiskCacheOptions{})
		if err != nil {
			t.Fatal(err)
		}
		key := sha256.Sum256([]byte("skip-redundant-rename"))
		payload := []byte("immutable-payload-bytes")
		ref, err := dc.PutBytes(key, payload)
		if err != nil {
			t.Fatalf("initial PutBytes: %v", err)
		}

		var renameCalls int
		renameFileFn = func(src, dst string) error {
			renameCalls++
			t.Errorf("unexpected rename %q -> %q for already-published entry", src, dst)
			return os.Rename(src, dst)
		}

		ref2, err := dc.PutBytes(key, payload)
		if err != nil {
			t.Fatalf("second PutBytes: %v", err)
		}
		if ref2 != ref {
			t.Fatalf("second PutBytes ref = %+v, want %+v", ref2, ref)
		}
		if _, err := dc.Alias(key, ref); err != nil {
			t.Fatalf("duplicate Alias: %v", err)
		}
		if renameCalls != 0 {
			t.Fatalf("expected 0 redundant renames, got %d", renameCalls)
		}
		assertNoPublishTempFiles(t, filepath.Dir(dc.actionPath(key)))
		assertNoPublishTempFiles(t, filepath.Join(dir, "tmp"))
	})

	t.Run("simultaneous_first_publish_err_exist_and_corrupt_repair", func(t *testing.T) {
		installRetryTestHooks(t)
		dir := filepath.Join(t.TempDir(), "cache")
		dc, err := OpenDiskCache(dir, DiskCacheOptions{})
		if err != nil {
			t.Fatal(err)
		}
		key := sha256.Sum256([]byte("first-publish-race"))
		payload := []byte("racing-first-publish-payload")

		// Simulate a concurrent winner creating dPath right as our no-replace
		// rename runs, causing MoveFileW to return os.ErrExist without locking dPath.
		var dataRenames int
		renameFileFn = func(src, dst string) error {
			if strings.HasSuffix(dst, "-d") {
				dataRenames++
				if err := os.WriteFile(dst, payload, 0o644); err != nil {
					return err
				}
				return &os.LinkError{Op: "rename", Old: src, New: dst, Err: os.ErrExist}
			}
			return os.Rename(src, dst)
		}

		ref, err := dc.PutBytes(key, payload)
		if err != nil {
			t.Fatalf("PutBytes under ErrExist race: %v", err)
		}
		if dataRenames != 1 {
			t.Fatalf("expected 1 no-replace payload rename attempt, got %d", dataRenames)
		}
		assertNoPublishTempFiles(t, filepath.Join(dir, "tmp"))

		// Corrupt existing payload with wrong size; PutBytes must replace and repair it.
		renameFileFn = nil
		if err := os.WriteFile(ref.Path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := dc.PutBytes(key, payload); err != nil {
			t.Fatalf("PutBytes corrupt payload repair: %v", err)
		}
		got, err := os.ReadFile(ref.Path)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("repaired payload = (%q, %v), want %q", got, err, payload)
		}
	})
}
