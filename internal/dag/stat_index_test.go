package dag

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// settleRealStatDigest hashes p through idx and, if the recorded entry is
// still smudged (e.g. when ctime lands on a whole-second boundary), runs one
// settle pass and verifies the entry is no longer smudged.
func settleRealStatDigest(t *testing.T, idx *StatIndex, p string) [32]byte {
	t.Helper()
	d1, rehashed1, err := idx.Digest(p)
	if err != nil || !rehashed1 {
		t.Fatalf("first Digest(%s) = (rehashed=%v, err=%v), want rehashed=true", p, rehashed1, err)
	}
	clean := filepath.Clean(p)
	entrySmudged := func() bool {
		idx.mu.Lock()
		ent, ok := idx.entries[clean]
		idx.mu.Unlock()
		if !ok {
			t.Fatalf("missing stat entry after Digest(%s)", p)
		}
		return ent.smudged
	}
	if entrySmudged() {
		d2, rehashed2, err := idx.Digest(p)
		if err != nil || !rehashed2 || d2 != d1 {
			t.Fatalf("settle Digest(%s) = (rehashed=%v, match=%v, err=%v), want rehashed=true and matching digest", p, rehashed2, d2 == d1, err)
		}
		if entrySmudged() {
			t.Fatalf("stat entry for %s remained smudged after settle Digest", p)
		}
	}
	return d1
}

// waitForCtimeAdvance waits until a newly created inode in dir receives a
// ctime strictly greater than afterNS. Using a fresh probe file per iteration
// avoids Linux 6.13+ multigrain I_CTIME_QUERIED fine-vs-coarse skew and ensures
// the filesystem's coarse timestamp clock has advanced before overwriting p.
func waitForCtimeAdvance(t *testing.T, dir string, afterNS int64) {
	t.Helper()
	probeDir := filepath.Join(dir, "ctime-probe")
	if err := os.MkdirAll(probeDir, 0o755); err != nil {
		t.Fatalf("mkdir ctime probe dir: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for i := 0; ; i++ {
		probePath := filepath.Join(probeDir, "probe-"+strconv.Itoa(i))
		if err := os.WriteFile(probePath, []byte("x"), 0o644); err != nil {
			t.Fatalf("write ctime probe %s: %v", probePath, err)
		}
		info, err := os.Stat(probePath)
		_ = os.Remove(probePath)
		if err != nil {
			t.Fatalf("stat ctime probe %s: %v", probePath, err)
		}
		meta := readFileMeta(info)
		if !meta.hasCtime {
			t.Fatalf("stat ctime probe %s: missing ctime metadata", probePath)
		}
		if meta.ctimeNS > afterNS {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("filesystem ctime did not advance past %d within 3s (last probe=%d)", afterNS, meta.ctimeNS)
		}
		if i < 20 {
			time.Sleep(2 * time.Millisecond)
		} else {
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// TestStatIndexSameLengthWriteRestoredMtime verifies Requirement 1 of Proposal 07:
// replacing a file with same-length bytes and restoring its mtime via os.Chtimes
// MUST still trigger a re-hash (via ctime/inode detection) and never serve a stale digest.
func TestStatIndexSameLengthWriteRestoredMtime(t *testing.T) {
	if !statHasCtime {
		// On platforms without ctime metadata, StatIndex conservatively always re-hashes.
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

	dir := t.TempDir()
	p := filepath.Join(dir, "main.go")
	if err := os.WriteFile(p, []byte("package main // 0001\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldMtime := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	if err := os.Chtimes(p, oldMtime, oldMtime); err != nil {
		t.Fatal(err)
	}

	curTime := time.Now().Add(30 * time.Second)
	idx := NewStatIndex(2*time.Second, func() time.Time { return curTime })

	d1 := settleRealStatDigest(t, idx, p)
	d1Again, rehashed2, err := idx.Digest(p)
	if err != nil || rehashed2 || d1Again != d1 {
		t.Fatalf("second Digest = (rehashed=%v, err=%v), want stat hit", rehashed2, err)
	}

	infoBefore, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	ctimeBefore := readFileMeta(infoBefore).ctimeNS

	// Same-length in-place overwrite followed by restoring mtime to oldMtime.
	waitForCtimeAdvance(t, dir, ctimeBefore)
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

	infoAfter, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if ctimeAfter := readFileMeta(infoAfter).ctimeNS; ctimeAfter == ctimeBefore {
		t.Fatalf("expected ctime to change after overwrite and Chtimes: before=%d after=%d", ctimeBefore, ctimeAfter)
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

	coarseTick := time.Unix(1_700_000_100, 0)
	earlierMtime := coarseTick.Add(-30 * time.Second)
	curTime := coarseTick

	idx := NewStatIndex(2*time.Second, func() time.Time { return curTime })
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

	// Build 1 at coarseTick: hashes "aaaa" and marks smudged=true.
	d1, rehashed1, err := idx.Digest(p)
	if err != nil || !rehashed1 || d1 != sha256.Sum256([]byte("aaaa")) {
		t.Fatalf("build 1 = (%x, rehashed=%v, err=%v)", d1, rehashed1, err)
	}

	// Second same-length write happens INSIDE the exact same coarse ctime tick!
	if err := os.WriteFile(p, []byte("bbbb"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build 2 happens 10s later: smudged forces re-hash and observes "bbbb".
	curTime = coarseTick.Add(10 * time.Second)
	d2, rehashed2, err := idx.Digest(p)
	want2 := sha256.Sum256([]byte("bbbb"))
	if err != nil || !rehashed2 || d2 != want2 {
		t.Fatalf("build 2 (same-tick coarse rewrite): rehashed=%v got=%x want=%x err=%v", rehashed2, d2, want2, err)
	}

	// Build 3 settles and clears smudged; Build 4 hits fast path with zero re-hashing.
	curTime = coarseTick.Add(12 * time.Second)
	d3, rehashed3, err := idx.Digest(p)
	if err != nil || !rehashed3 || d3 != want2 {
		t.Fatalf("build 3 (settle check): rehashed=%v got=%x want=%x err=%v", rehashed3, d3, want2, err)
	}
	curTime = coarseTick.Add(13 * time.Second)
	d4, rehashed4, err := idx.Digest(p)
	if err != nil || rehashed4 || d4 != want2 {
		t.Fatalf("build 4 (settled hit): rehashed=%v got=%x want=%x err=%v", rehashed4, d4, want2, err)
	}
}

// TestStatIndexFutureTimestampDoesNotStayPermanentlyRacy verifies that files
// with future timestamps (archive extraction or modest clock skew beyond
// tickMargin) do not stay smudged forever.
func TestStatIndexFutureTimestampDoesNotStayPermanentlyRacy(t *testing.T) {
	p := filepath.Join(t.TempDir(), "future.go")
	if err := os.WriteFile(p, []byte("package future\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_700_000_100, 500_000_000)
	future := now.Add(10 * time.Minute)

	idx := NewStatIndex(2*time.Second, func() time.Time { return now })
	idx.statMeta = func(path string) (fileMeta, error) {
		info, err := os.Stat(path)
		if err != nil {
			return fileMeta{}, err
		}
		return fileMeta{
			dev:      1,
			ino:      99,
			ctimeNS:  future.UnixNano(),
			mtimeNS:  future.UnixNano(),
			size:     info.Size(),
			hasCtime: true,
		}, nil
	}

	d1, rehashed1, err := idx.Digest(p)
	if err != nil || !rehashed1 {
		t.Fatalf("first Digest = (rehashed=%v, err=%v), want rehashed=true", rehashed1, err)
	}
	d2, rehashed2, err := idx.Digest(p)
	if err != nil || rehashed2 || d2 != d1 {
		t.Fatalf("future-timestamp file must hit stat cache on second lookup: rehashed=%v err=%v", rehashed2, err)
	}
}

func TestStatIndexPersistRoundTripAndInvalidation(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "stable.go")
	if err := os.WriteFile(p, []byte("package stable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	indexPath := filepath.Join(dir, "statindex.bin")

	baseNow := time.Now().Add(10 * time.Minute)
	if !statHasCtime {
		// On hosts without POSIX ctime (e.g. Windows), StatIndex must stay
		// conservative: never persist ctime-less entries and always re-hash.
		idxNoCtime := NewStatIndex(2*time.Second, func() time.Time { return baseNow })
		d1, rehashed1, err := idxNoCtime.Digest(p)
		if err != nil || !rehashed1 {
			t.Fatalf("ctime-less first Digest: rehashed=%v err=%v", rehashed1, err)
		}
		if err := idxNoCtime.SaveFile(indexPath); err != nil {
			t.Fatalf("ctime-less SaveFile: %v", err)
		}
		idxNoCtime2 := NewStatIndex(2*time.Second, func() time.Time { return baseNow })
		if err := idxNoCtime2.LoadFile(indexPath); err != nil {
			t.Fatalf("ctime-less LoadFile: %v", err)
		}
		d2, rehashed2, err := idxNoCtime2.Digest(p)
		if err != nil || !rehashed2 || d2 != d1 {
			t.Fatalf("ctime-less second Digest must re-hash conservatively: rehashed=%v match=%v err=%v", rehashed2, d2 == d1, err)
		}
	}

	// Verify binary SaveFile/LoadFile persistence, hit, edit invalidation, and
	// corrupt-file recovery on all platforms (using real os.Stat on POSIX hosts
	// and a deterministic ctime-bearing stat hook on ctime-less hosts).
	settledTS := baseNow.Add(-5 * time.Minute).UnixNano()
	attachSyntheticStat := func(idx *StatIndex) {
		if statHasCtime {
			return
		}
		idx.statMeta = func(path string) (fileMeta, error) {
			info, err := os.Stat(path)
			if err != nil {
				return fileMeta{}, err
			}
			return fileMeta{
				dev:      1,
				ino:      42,
				ctimeNS:  settledTS + info.Size()*1_000_000,
				mtimeNS:  settledTS + info.Size()*1_000_000,
				size:     info.Size(),
				hasCtime: true,
			}, nil
		}
	}

	idx1 := NewStatIndex(2*time.Second, func() time.Time { return baseNow })
	attachSyntheticStat(idx1)
	d1 := settleRealStatDigest(t, idx1, p)
	if err := idx1.SaveFile(indexPath); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}

	// Fresh StatIndex loads persisted settled entry and hits without re-hashing.
	idx2 := NewStatIndex(2*time.Second, func() time.Time { return baseNow })
	attachSyntheticStat(idx2)
	if err := idx2.LoadFile(indexPath); err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	d2, rehashed2, err := idx2.Digest(p)
	if err != nil || rehashed2 || d2 != d1 {
		t.Fatalf("idx2 persisted hit failed: rehashed=%v match=%v err=%v", rehashed2, d2 == d1, err)
	}

	// Editing the file changes size/ctime and forces immediate re-hash.
	if err := os.WriteFile(p, []byte("package stable // edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d3, rehashed3, err := idx2.Digest(p)
	if err != nil || !rehashed3 || d3 == d1 {
		t.Fatalf("idx2 must re-hash after edit: rehashed=%v same=%v err=%v", rehashed3, d3 == d1, err)
	}

	// Corrupt persisted file is ignored cleanly.
	if err := os.WriteFile(indexPath, []byte("corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	idx3 := NewStatIndex(2*time.Second, func() time.Time { return baseNow })
	if err := idx3.LoadFile(indexPath); err != nil {
		t.Fatalf("LoadFile corrupt should not fail: %v", err)
	}
}
