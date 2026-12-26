package dag

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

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
		path:     filepath.Join(dir, "target.go"),
		idxPath:  filepath.Join(dir, "statindex.bin"),
		content:  []byte("aaaa"),
		dev:      1,
		ino:      10,
		ctimeNS:  ctime,
		mtimeNS:  ctime - int64(30*time.Second),
		nowNS:    ctime,
		hasCtime: hasCtime,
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
	return fileMeta{
		dev:      w.dev,
		ino:      w.ino,
		ctimeNS:  w.ctimeNS,
		mtimeNS:  w.mtimeNS,
		size:     int64(len(w.content)),
		hasCtime: w.hasCtime,
	}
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

// classifyEntry distinguishes reversible size mismatches from irreversible
// identity/timestamp mismatches so BFS never merges distinguishable traces.
func classifyEntry(ent statEntry, ok bool, curMeta fileMeta, truth [32]byte) uint8 {
	if !ok {
		return 0
	}
	tag := uint8(1)
	if !ent.smudged {
		tag |= 1 << 1
	}
	if ent.meta.size != curMeta.size {
		tag |= 1 << 2
	}
	if ent.meta.dev != curMeta.dev || ent.meta.ino != curMeta.ino ||
		ent.meta.ctimeNS != curMeta.ctimeNS || ent.meta.mtimeNS != curMeta.mtimeNS ||
		ent.meta.hasCtime != curMeta.hasCtime {
		tag |= 1 << 3
	}
	if ent.digest != truth {
		tag |= 1 << 4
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
		contentKind:     cKind,
		racy:            w.isRacyLocked(2 * time.Second),
		expectedSettled: w.expectedSettled,
		memTag:          classifyEntry(memEnt, memOK, curMeta, truth),
		diskTag:         classifyEntry(diskEnt, diskOK, curMeta, truth),
		memDirty:        idx.dirty.Load(),
		memGenNZ:        memGenNZ,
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

		t.Run("overlapping_same_gen_loser_smudges", func(t *testing.T) {
			w := newFormalStatWorld(t, t.TempDir(), true, false)
			w.nowNS = w.ctimeNS + int64(10*time.Second)
			idx := w.newIndex()

			// Goroutine A hashes "aaaa" and pauses at its post-hash now (call 2);
			// same-tick rewrite writes "bbbb" and Goroutine B enters in the same
			// startGen=0, hashes "bbbb", pauses at its post-hash now (call 4).
			// A commits settled "aaaa" first; B arrives second and must smudge A's
			// conflicting entry so neither fast-path hits nor SaveFile serve "aaaa".
			bReady := make(chan struct{})
			releaseB := make(chan struct{})
			bDone := make(chan struct{})
			var bErr error
			var onceA, onceB sync.Once

			w.onNow = func(call int) {
				if call == 2 {
					onceA.Do(func() {
						w.writeContent(t, []byte("bbbb"))
						go func() {
							defer close(bDone)
							_, _, bErr = idx.Digest(w.path)
						}()
						<-bReady
					})
				} else if call == 4 {
					onceB.Do(func() {
						close(bReady)
						<-releaseB
					})
				}
			}

			if _, _, err := idx.Digest(w.path); err != nil {
				t.Fatalf("goroutine A Digest: %v", err)
			}
			close(releaseB)
			<-bDone
			if bErr != nil {
				t.Fatalf("goroutine B Digest: %v", bErr)
			}
			w.onNow = nil

			w.verifyPersisted(t, idx, false, "overlapping same-gen conflict")
			mustFormalDigest(t, idx, w.path, true, wantB, "post-conflict Digest")
		})

		t.Run("racy_start_stalled_past_margin_stays_smudged", func(t *testing.T) {
			w := newFormalStatWorld(t, t.TempDir(), true, false)
			// Start inside the racy window (nowNS == ctimeNS).
			idx := w.newIndex()
			var once sync.Once
			w.onStat = func(call int) {
				if call == 2 {
					once.Do(func() {
						w.writeContent(t, []byte("bbbb"))
						w.mu.Lock()
						w.nowNS = w.ctimeNS + int64(10*time.Second)
						w.mu.Unlock()
					})
				}
			}
			if _, _, err := idx.Digest(w.path); err != nil {
				t.Fatalf("stalled Digest: %v", err)
			}
			w.onStat = nil
			w.verifyPersisted(t, idx, false, "stalled racy Digest")
			mustFormalDigest(t, idx, w.path, true, wantB, "post-stalled Digest")
		})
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

	t.Run("InvalidateAndLegacyVersionPersistenceGuards", func(t *testing.T) {
		// Case (a): Invalidate before LoadFile on a fresh index blocks loading
		// AND marks dirty so SaveFile removes the stale entry from disk for a
		// third StatIndex without requiring a Digest call first.
		wA := newFormalStatWorld(t, t.TempDir(), true, false)
		wA.nowNS = wA.ctimeNS + int64(10*time.Second)
		idx1 := wA.newIndex()
		mustFormalDigest(t, idx1, wA.path, true, wantA, "idx1 initial")
		if err := idx1.SaveFile(wA.idxPath); err != nil {
			t.Fatalf("idx1 SaveFile: %v", err)
		}

		// Legacy v1 index files must be ignored so old coarse records revalidate.
		raw, err := os.ReadFile(wA.idxPath)
		if err != nil {
			t.Fatalf("read persisted index: %v", err)
		}
		legacyRaw := append([]byte(nil), raw...)
		legacyRaw[len(statIndexMagic)-1] = 1
		legacyPath := filepath.Join(filepath.Dir(wA.idxPath), "legacy-v1.bin")
		if err := os.WriteFile(legacyPath, legacyRaw, 0o644); err != nil {
			t.Fatalf("write legacy index: %v", err)
		}
		idxLegacy := wA.newIndex()
		if err := idxLegacy.LoadFile(legacyPath); err != nil {
			t.Fatalf("legacy LoadFile: %v", err)
		}
		mustFormalDigest(t, idxLegacy, wA.path, true, wantA, "legacy v1 ignored")

		wA.writeContent(t, []byte("bbbb"))
		idx2 := wA.newIndex()
		idx2.Invalidate(wA.path)
		if err := idx2.LoadFile(wA.idxPath); err != nil {
			t.Fatalf("idx2 LoadFile: %v", err)
		}
		// Must clear wA.idxPath on disk before any Digest runs on idx2.
		wA.verifyPersisted(t, idx2, false, "Invalidate+LoadFile+SaveFile")
		mustFormalDigest(t, idx2, wA.path, true, wantB, "Invalidate-before-LoadFile")

		// Case (b): Invalidate + SaveFile on an already-settled index clears
		// the persisted entry on disk.
		wB := newFormalStatWorld(t, t.TempDir(), true, false)
		wB.nowNS = wB.ctimeNS + int64(10*time.Second)
		idxB := wB.newIndex()
		mustFormalDigest(t, idxB, wB.path, true, wantA, "idxB initial")
		if err := idxB.SaveFile(wB.idxPath); err != nil {
			t.Fatalf("idxB SaveFile: %v", err)
		}
		wB.writeContent(t, []byte("bbbb"))
		idxB.Invalidate(wB.path)
		wB.verifyPersisted(t, idxB, false, "Invalidate+SaveFile")
	})
}
