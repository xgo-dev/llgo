package dag

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"strconv"
	"sync"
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

type formalStatWorld struct {
	mu                   sync.Mutex
	path, idxPath        string
	content              []byte
	dev, ino             uint64
	ctimeNS, mtimeNS     int64
	nowNS                int64
	hasCtime, hasPrevObs bool
	lastObsMeta          fileMeta
	lastObsDigest        [32]byte
	expectedSettled      bool
	onStat, onNow        func(call int)
	statN, nowN          int
}

func newFormalStatWorld(t *testing.T, dir string, hasCtime, coarse bool) *formalStatWorld {
	t.Helper()
	ctime := time.Unix(1_700_000_100, 500_000_000).UnixNano()
	if coarse {
		ctime = time.Unix(1_700_000_100, 0).UnixNano()
	}
	w := &formalStatWorld{
		path: filepath.Join(dir, "target.go"), idxPath: filepath.Join(dir, "statindex.bin"),
		content: []byte("aaaa"), dev: 1, ino: 10,
		ctimeNS: ctime, mtimeNS: ctime - int64(30*time.Second), nowNS: ctime, hasCtime: hasCtime,
	}
	if err := os.WriteFile(w.path, w.content, 0o644); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *formalStatWorld) fireHook(counter *int, hook *func(int)) {
	w.mu.Lock()
	*counter++
	call, cb := *counter, *hook
	w.mu.Unlock()
	if cb != nil {
		cb(call)
	}
}

func (w *formalStatWorld) newIndex() *StatIndex {
	idx := NewStatIndex(2*time.Second, nil)
	idx.now = func() time.Time {
		w.fireHook(&w.nowN, &w.onNow)
		w.mu.Lock()
		defer w.mu.Unlock()
		return time.Unix(0, w.nowNS)
	}
	idx.statMeta = func(string) (fileMeta, error) {
		w.fireHook(&w.statN, &w.onStat)
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.metaLocked(), nil
	}
	return idx
}

func (w *formalStatWorld) metaLocked() fileMeta {
	return fileMeta{dev: w.dev, ino: w.ino, ctimeNS: w.ctimeNS, mtimeNS: w.mtimeNS, size: int64(len(w.content)), hasCtime: w.hasCtime}
}

func (w *formalStatWorld) isRacyLocked(margin time.Duration) bool {
	if !w.hasCtime {
		return true
	}
	m := margin.Nanoseconds()
	inWin := func(ts int64) bool { d := w.nowNS - ts; return d < m && d > -m }
	return inWin(w.ctimeNS) || inWin(w.mtimeNS)
}

func (w *formalStatWorld) writeContent(t *testing.T, data []byte) {
	t.Helper()
	if err := os.WriteFile(w.path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.content = append([]byte(nil), data...)
	w.mu.Unlock()
}

func (w *formalStatWorld) verifyPersisted(t *testing.T, idx *StatIndex, expectCanHit bool, label string) {
	t.Helper()
	if err := idx.SaveFile(w.idxPath); err != nil {
		t.Fatalf("%s: SaveFile: %v", label, err)
	}
	// Probe at a non-racy future timestamp so smudged entries that were wrongly
	// persisted are caught even when the world's current clock is racy.
	w.mu.Lock()
	savedNow := w.nowNS
	if w.nowNS < w.ctimeNS+int64(10*time.Second) {
		w.nowNS = w.ctimeNS + int64(10*time.Second)
	}
	want, hasCtime := sha256.Sum256(w.content), w.hasCtime
	w.mu.Unlock()

	probe := w.newIndex()
	if err := probe.LoadFile(w.idxPath); err != nil {
		t.Fatalf("%s: LoadFile: %v", label, err)
	}
	got, rehashed, err := probe.Digest(w.path)
	w.mu.Lock()
	w.nowNS = savedNow
	w.mu.Unlock()
	if err != nil || (!rehashed && got != want) {
		t.Fatalf("%s: persisted probe Digest failed: got=%x want=%x rehashed=%v err=%v", label, got, want, rehashed, err)
	}
	if (!hasCtime || !expectCanHit) && !rehashed {
		t.Fatalf("%s: SaveFile persisted unsettled/racy/invalidated entry (rehashed=false)", label)
	}
}

func mustFormalDigest(t *testing.T, idx *StatIndex, p string, wantRehashed bool, want [32]byte, label string) {
	t.Helper()
	d, rehashed, err := idx.Digest(p)
	if err != nil || rehashed != wantRehashed || d != want {
		t.Fatalf("%s: got=(%x, rehashed=%v, err=%v), want=(%x, rehashed=%v)", label, d, rehashed, err, want, wantRehashed)
	}
}

type statAction uint8

const (
	actDigest statAction = iota
	actWriteSameTickRacy
	actWriteSameTickAndInvalidate
	actWriteNextTickRestoredMtime
	actReplaceCoarseSameBytes
	actWriteDiffSizeSameTick
	actAdvanceClock
	actSaveAndReload
	actInvalidate
	actCount
)

type formalBFSKey struct {
	contentKind, memTag, diskTag uint8
	racy, expectedSettled        bool
	memDirty, memGenNZ           bool
}

func classifyEntry(ent statEntry, ok bool, curMeta fileMeta, truth [32]byte) uint8 {
	if !ok {
		return 0
	}
	tag := uint8(1)
	if !ent.smudged {
		tag = 5
	}
	if ent.meta != curMeta {
		tag += 2
	}
	if ent.digest != truth {
		tag++
	}
	return tag
}

func replayFormalTrace(t *testing.T, dir string, hasCtime, coarse bool, trace []statAction) (formalBFSKey, bool) {
	t.Helper()
	w := newFormalStatWorld(t, dir, hasCtime, coarse)
	_ = os.Remove(w.idxPath)
	idx := w.newIndex()
	tickStep := int64(100 * time.Millisecond)
	if coarse {
		tickStep = int64(time.Second)
	}
	flipSameLen := func() []byte {
		if string(w.content) == "aaaa" {
			return []byte("bbbb")
		}
		return []byte("aaaa")
	}

	for step, act := range trace {
		switch act {
		case actDigest:
			want := sha256.Sum256(w.content)
			got, rehashed, err := idx.Digest(w.path)
			if err != nil || got != want || (!hasCtime && !rehashed) {
				t.Fatalf("trace %v step %d Digest: got=%x want=%x rehashed=%v err=%v", trace, step, got, want, rehashed, err)
			}
			curMeta, racy := w.metaLocked(), w.isRacyLocked(2*time.Second)
			w.expectedSettled = hasCtime && !racy && (!coarse || (w.hasPrevObs && w.lastObsMeta == curMeta && w.lastObsDigest == want))
			w.hasPrevObs, w.lastObsMeta, w.lastObsDigest = true, curMeta, want
		case actWriteSameTickRacy:
			if !w.isRacyLocked(2*time.Second) && !(coarse && !w.expectedSettled) {
				return formalBFSKey{}, false
			}
			w.writeContent(t, flipSameLen())
		case actWriteSameTickAndInvalidate:
			w.writeContent(t, flipSameLen())
			idx.Invalidate(w.path)
			w.hasPrevObs, w.expectedSettled = false, false
		case actWriteNextTickRestoredMtime:
			w.writeContent(t, flipSameLen())
			w.ctimeNS += tickStep
			w.nowNS = max(w.nowNS, w.ctimeNS)
			w.expectedSettled = false
		case actReplaceCoarseSameBytes:
			if !coarse || w.isRacyLocked(2*time.Second) {
				return formalBFSKey{}, false
			}
			w.ino++
			w.ctimeNS = ((w.nowNS - int64(10*time.Second)) / int64(time.Second)) * int64(time.Second)
			w.expectedSettled = false
		case actWriteDiffSizeSameTick:
			if !w.isRacyLocked(2 * time.Second) {
				return formalBFSKey{}, false
			}
			if len(w.content) == 4 {
				w.writeContent(t, []byte("ccccc"))
			} else {
				w.writeContent(t, []byte("aaaa"))
			}
			w.expectedSettled = false
		case actAdvanceClock:
			if !w.isRacyLocked(2 * time.Second) {
				return formalBFSKey{}, false
			}
			w.nowNS = w.ctimeNS + int64(10*time.Second)
		case actSaveAndReload:
			w.verifyPersisted(t, idx, w.expectedSettled, "bfs SaveAndReload")
			reloaded := w.newIndex()
			if err := reloaded.LoadFile(w.idxPath); err != nil {
				t.Fatalf("trace %v step %d LoadFile: %v", trace, step, err)
			}
			idx, w.hasPrevObs = reloaded, w.expectedSettled
		case actInvalidate:
			idx.Invalidate(w.path)
			w.hasPrevObs, w.expectedSettled = false, false
		}
	}

	curMeta, truth, clean := w.metaLocked(), sha256.Sum256(w.content), filepath.Clean(w.path)
	idx.mu.Lock()
	memEnt, memOK := idx.entries[clean]
	memGenNZ := idx.gen[clean] > 0
	idx.mu.Unlock()
	diskProbe := NewStatIndex(2*time.Second, nil)
	_ = diskProbe.LoadFile(w.idxPath)
	diskEnt, diskOK := diskProbe.entries[clean]
	cKind := map[string]uint8{"aaaa": 0, "bbbb": 1, "ccccc": 2}[string(w.content)]
	return formalBFSKey{
		contentKind: cKind, racy: w.isRacyLocked(2 * time.Second), expectedSettled: w.expectedSettled,
		memTag: classifyEntry(memEnt, memOK, curMeta, truth), diskTag: classifyEntry(diskEnt, diskOK, curMeta, truth),
		memDirty: idx.dirty.Load(), memGenNZ: memGenNZ,
	}, true
}

// TestFormalStatIndexStateMachine drives the real production StatIndex through
// bounded exhaustive BFS state exploration and deterministic concurrent
// interleavings, verifying that StatIndex never returns a stale stat hit and
// never persists stale, racy, unsettled, or invalidated entries.
func TestFormalStatIndexStateMachine(t *testing.T) {
	wantA, wantB := sha256.Sum256([]byte("aaaa")), sha256.Sum256([]byte("bbbb"))

	t.Run("BoundedExhaustiveBFS", func(t *testing.T) {
		for _, prof := range []struct {
			name             string
			hasCtime, coarse bool
		}{
			{"fine-ctime", true, false},
			{"coarse-1s-ctime", true, true},
			{"no-ctime", false, false},
		} {
			t.Run(prof.name, func(t *testing.T) {
				dir := t.TempDir()
				initKey, ok := replayFormalTrace(t, dir, prof.hasCtime, prof.coarse, nil)
				if !ok {
					t.Fatal("initial state failed")
				}
				visited, queue, explored := map[formalBFSKey]struct{}{initKey: {}}, [][]statAction{{}}, 0
				for len(queue) > 0 {
					cur := queue[0]
					queue = queue[1:]
					if len(cur) >= 5 {
						continue
					}
					for a := statAction(0); a < actCount; a++ {
						next := append(append([]statAction(nil), cur...), a)
						if key, valid := replayFormalTrace(t, dir, prof.hasCtime, prof.coarse, next); valid {
							explored++
							if _, seen := visited[key]; !seen {
								visited[key] = struct{}{}
								queue = append(queue, next)
							}
						}
					}
				}
				if explored == 0 {
					t.Fatal("no transitions explored")
				}
			})
		}
	})

	t.Run("ConcurrentInvalidateAndDigestRaces", func(t *testing.T) {
		for _, tc := range []struct {
			name, concurrentOp   string
			preSettle, hookOnNow bool
			triggerCall          int
		}{
			{"fastpath_pre_statMeta_invalidate", "invalidate", true, false, 1},
			{"fastpath_pre_hash_now_invalidate", "invalidate", true, true, 1},
			{"slowpath_post_hash_statMeta_invalidate", "invalidate", false, false, 2},
			{"slowpath_pre_commit_now_invalidate", "invalidate", false, true, 2},
			{"slowpath_pre_commit_concurrent_digest", "digest", false, true, 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := newFormalStatWorld(t, t.TempDir(), true, false)
				w.nowNS = w.ctimeNS + int64(10*time.Second)
				idx := w.newIndex()
				if tc.preSettle {
					mustFormalDigest(t, idx, w.path, true, wantA, "preSettle")
					w.statN, w.nowN = 0, 0
				}
				var once sync.Once
				inject := func(call int) {
					if call == tc.triggerCall {
						once.Do(func() {
							done := make(chan struct{})
							go func() {
								defer close(done)
								w.writeContent(t, []byte("bbbb"))
								if tc.concurrentOp == "invalidate" {
									idx.Invalidate(w.path)
								} else if _, _, err := idx.Digest(w.path); err != nil {
									t.Errorf("concurrent Digest err: %v", err)
								}
							}()
							<-done
						})
					}
				}
				if tc.hookOnNow {
					w.onNow = inject
				} else {
					w.onStat = inject
				}
				gotA, rehashedA, err := idx.Digest(w.path)
				if err != nil || (!rehashedA && gotA != wantB) {
					t.Fatalf("interrupted Digest stale hit: got=%x want=%x rehashed=%v err=%v", gotA, wantB, rehashedA, err)
				}
				w.onStat, w.onNow = nil, nil
				w.verifyPersisted(t, idx, tc.concurrentOp == "digest" || (tc.preSettle && gotA == wantB), tc.name)
				if gotAfter, rehashedAfter, err := idx.Digest(w.path); err != nil || gotAfter != wantB {
					t.Fatalf("post-race Digest stale: got=%x want=%x rehashed=%v err=%v", gotAfter, wantB, rehashedAfter, err)
				}
			})
		}
	})

	t.Run("CoarseNewMetaSameBytesNeverSettlesOnFirstDigest", func(t *testing.T) {
		w := newFormalStatWorld(t, t.TempDir(), true, true)
		w.nowNS = w.ctimeNS + int64(10*time.Second)
		idx := w.newIndex()
		mustFormalDigest(t, idx, w.path, true, wantA, "meta1 pass 1")
		mustFormalDigest(t, idx, w.path, true, wantA, "meta1 pass 2")
		// Replace with brand-new coarse file meta2 that has identical bytes.
		w.ino++
		w.ctimeNS += int64(5 * time.Second)
		w.nowNS = w.ctimeNS + int64(10*time.Second)
		mustFormalDigest(t, idx, w.path, true, wantA, "meta2 first obs")
		w.verifyPersisted(t, idx, false, "meta2 first coarse obs")
		w.writeContent(t, []byte("bbbb"))
		mustFormalDigest(t, idx, w.path, true, wantB, "meta2 same-tick rewrite")
		mustFormalDigest(t, idx, w.path, true, wantB, "meta2 settle pass")
		mustFormalDigest(t, idx, w.path, false, wantB, "meta2 settled hit")
	})

	t.Run("InvalidateBlocksPersistedResurrection", func(t *testing.T) {
		w := newFormalStatWorld(t, t.TempDir(), true, false)
		w.nowNS = w.ctimeNS + int64(10*time.Second)
		idx1 := w.newIndex()
		mustFormalDigest(t, idx1, w.path, true, wantA, "idx1 initial")
		if err := idx1.SaveFile(w.idxPath); err != nil {
			t.Fatalf("idx1 SaveFile: %v", err)
		}
		// Invalidate before LoadFile on a fresh index must block resurrection.
		w.writeContent(t, []byte("bbbb"))
		idx2 := w.newIndex()
		idx2.Invalidate(w.path)
		if err := idx2.LoadFile(w.idxPath); err != nil {
			t.Fatalf("idx2 LoadFile: %v", err)
		}
		mustFormalDigest(t, idx2, w.path, true, wantB, "Invalidate-before-LoadFile")
		// Invalidate + SaveFile on idx1 must clear persisted entry on disk.
		idx1.Invalidate(w.path)
		w.verifyPersisted(t, idx1, false, "Invalidate+SaveFile")
	})
}
