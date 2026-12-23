package dag

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// TestStatIndexSameLengthWriteRestoredMtime verifies Requirement 1 of Proposal 07:
// replacing a file with same-length bytes and restoring its mtime via os.Chtimes
// MUST still trigger a re-hash (via ctime/inode detection) and never serve a stale digest.
func TestStatIndexSameLengthWriteRestoredMtime(t *testing.T) {
	if runtime.GOOS == "wasip1" || runtime.GOOS == "js" || runtime.GOOS == "windows" {
		// On platforms without Unix ctime, StatIndex conservatively always re-hashes;
		// verify that conservative safety holds there too.
		p := filepath.Join(t.TempDir(), "f.go")
		if err := os.WriteFile(p, []byte("aaaa"), 0o644); err != nil {
			t.Fatal(err)
		}
		idx := NewStatIndex(2*time.Second, nil)
		d1, _, err := idx.Digest(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("bbbb"), 0o644); err != nil {
			t.Fatal(err)
		}
		d2, rehashed, err := idx.Digest(p)
		if err != nil || !rehashed || d2 == d1 {
			t.Fatalf("expected rehash on content change: rehashed=%v d1=%x d2=%x err=%v", rehashed, d1, d2, err)
		}
		return
	}

	p := filepath.Join(t.TempDir(), "main.go")
	if err := os.WriteFile(p, []byte("package main // 0001\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldMtime := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	if err := os.Chtimes(p, oldMtime, oldMtime); err != nil {
		t.Fatal(err)
	}

	// Clock is well past the racy tick margin relative to the initial ctime.
	curTime := time.Now().Add(30 * time.Second)
	idx := NewStatIndex(2*time.Second, func() time.Time { return curTime })

	d1, rehashed1, err := idx.Digest(p)
	if err != nil || !rehashed1 {
		t.Fatalf("first Digest = (rehashed=%v, err=%v), want rehashed=true", rehashed1, err)
	}
	// Second read with unchanged metadata must hit fast path without re-hashing.
	d1Again, rehashed2, err := idx.Digest(p)
	if err != nil || rehashed2 || d1Again != d1 {
		t.Fatalf("second Digest = (rehashed=%v, err=%v), want stat hit", rehashed2, err)
	}

	// Same-length in-place overwrite followed by restoring mtime to oldMtime!
	time.Sleep(5 * time.Millisecond)
	f, err := os.OpenFile(p, os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("package main // 0002\n")); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, oldMtime, oldMtime); err != nil {
		t.Fatal(err)
	}

	curTime = time.Now().Add(60 * time.Second)
	d2, rehashed3, err := idx.Digest(p)
	wantD2 := sha256.Sum256([]byte("package main // 0002\n"))
	if err != nil || !rehashed3 || d2 != wantD2 {
		t.Fatalf("same-length write + restored mtime: rehashed=%v got=%x want=%x err=%v", rehashed3, d2, wantD2, err)
	}
}

// TestStatIndexSameTickCoarseTimestampRewrite verifies Requirement 2 of Proposal 07:
// two same-length writes inside the exact same coarse ctime tick (with mtime restored
// earlier), followed by a later build after advancing past tickMargin, MUST force a
// re-hash via the write-time `smudged` flag and never serve a stale digest.
func TestStatIndexSameTickCoarseTimestampRewrite(t *testing.T) {
	p := filepath.Join(t.TempDir(), "coarse.go")
	if err := os.WriteFile(p, []byte("aaaa"), 0o644); err != nil {
		t.Fatal(err)
	}

	coarseTick := time.Unix(1_700_000_100, 0) // Whole-second coarse tick (nsec == 0)
	earlierMtime := coarseTick.Add(-30 * time.Second)
	curTime := coarseTick

	idx := NewStatIndex(2*time.Second, func() time.Time { return curTime })
	// Inject a deterministic coarse-tick filesystem stat returning identical (dev, ino, ctime, mtime, size).
	idx.statMeta = func(path string) (fileMeta, error) {
		info, err := os.Stat(path)
		if err != nil {
			return fileMeta{}, err
		}
		return fileMeta{
			dev:      1,
			ino:      42,
			ctimeNS:  coarseTick.UnixNano(),
			mtimeNS:  earlierMtime.UnixNano(),
			size:     info.Size(),
			hasCtime: true,
		}, nil
	}

	// Build 1 at coarseTick: hashes "aaaa" and marks smudged=true (recordTime - ctime == 0 < tickMargin).
	d1, rehashed1, err := idx.Digest(p)
	if err != nil || !rehashed1 || d1 != sha256.Sum256([]byte("aaaa")) {
		t.Fatalf("build 1 = (%x, rehashed=%v, err=%v)", d1, rehashed1, err)
	}

	// Second same-length write happens INSIDE the exact same coarse ctime tick with restored mtime!
	if err := os.WriteFile(p, []byte("bbbb"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build 2 happens 10 seconds later (well past tickMargin). Because build 1 set smudged=true,
	// build 2 MUST re-hash content bytes and observe "bbbb" (never stale "aaaa").
	curTime = coarseTick.Add(10 * time.Second)
	d2, rehashed2, err := idx.Digest(p)
	want2 := sha256.Sum256([]byte("bbbb"))
	if err != nil || !rehashed2 || d2 != want2 {
		t.Fatalf("build 2 (same-tick coarse rewrite): rehashed=%v got=%x want=%x err=%v", rehashed2, d2, want2, err)
	}

	// Build 3 at +12s re-hashes once more to confirm content settled outside racy window and clears smudged.
	curTime = coarseTick.Add(12 * time.Second)
	d3, rehashed3, err := idx.Digest(p)
	if err != nil || !rehashed3 || d3 != want2 {
		t.Fatalf("build 3 (settle check): rehashed=%v got=%x want=%x err=%v", rehashed3, d3, want2, err)
	}

	// Build 4 at +13s hits the clean non-smudged stat index with zero re-hashing!
	curTime = coarseTick.Add(13 * time.Second)
	d4, rehashed4, err := idx.Digest(p)
	if err != nil || rehashed4 || d4 != want2 {
		t.Fatalf("build 4 (settled hit): rehashed=%v got=%x want=%x err=%v", rehashed4, d4, want2, err)
	}
}
