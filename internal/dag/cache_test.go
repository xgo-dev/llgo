package dag

import (
	"crypto/sha256"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

type adapter struct {
	backend.Backend
	name    string
	version byte
}

func (a adapter) ID() string            { return a.name }
func (a adapter) Fingerprint() [32]byte { return [32]byte{a.version} }

func TestObjectReuseAcrossTestBinaries(t *testing.T) {
	be := adapter{name: "llvm", version: 1}
	cgu, config := [32]byte{1}, [32]byte{2}
	dep := &goir.RawSummary{PkgPath: "p", Reach: &goir.ReachSummary{}}
	keys := func(entryID string, uses goir.ReachUses) (depKey, startupKey [32]byte) {
		entry := &goir.RawSummary{PkgPath: entryID, Reach: &goir.ReachSummary{ReachUses: uses}}
		facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{dep, entry}, [32]byte{})
		startupConfig := StartupConfig(config, facts.ProgramCaps().RuntimeInitFlags)
		return ObjectKey(be, cgu, facts.SliceHash("p"), config), ObjectKey(be, cgu, facts.SliceHash(entryID), startupConfig)
	}
	base, startup := keys("a.test", goir.ReachUses{})
	for _, flag := range []goir.RuntimeInitFlags{goir.UsesArgs, goir.UsesConcurrency, goir.UsesPanic} {
		otherDep, _ := keys("b.test", goir.ReachUses{RuntimeInit: flag})
		_, editedStartup := keys("a.test", goir.ReachUses{RuntimeInit: flag})
		if otherDep != base || editedStartup == startup {
			t.Errorf("startup flag %v: shared dependency reused = %t, entry startup invalidated = %t", flag, otherDep == base, editedStartup != startup)
		}
	}
	reflectDep, _ := keys("a.test", goir.ReachUses{UsesReflect: true})
	assertDep, _ := keys("b.test", goir.ReachUses{UsesDynamicIfaceAssert: true})
	bothDep, _ := keys("b.test", goir.ReachUses{UsesReflect: true, UsesDynamicIfaceAssert: true})
	if reflectDep == base || assertDep != reflectDep || bothDep != reflectDep {
		t.Error("shared dependency key must track the effective method-table requirement")
	}
}

func TestArtifactKeys(t *testing.T) {
	a, b, c := [32]byte{1}, [32]byte{2}, [32]byte{3}
	be := adapter{name: "llvm", version: 1}
	key := ObjectKey(be, a, b, c)
	for _, other := range [][32]byte{
		ObjectKey(adapter{name: "shim", version: 1}, a, b, c), ObjectKey(adapter{name: "llvm", version: 2}, a, b, c),
		ObjectKey(be, b, b, c), ObjectKey(be, a, c, c), ObjectKey(be, a, b, a),
	} {
		if key == other {
			t.Fatal("object key ignored changed input")
		}
	}
	if StartupConfig(a, 0) == StartupConfig(a, goir.UsesAlloc) || StartupConfig(a, 0) == StartupConfig(b, 0) {
		t.Fatal("startup configuration must include allocator choice and base codegen configuration")
	}
	k := LinkKey(a, [][32]byte{b, c})
	if k == LinkKey(a, [][32]byte{c, b}) || k == LinkKey(b, [][32]byte{b, c}) || k == LinkKey(a, [][32]byte{b, a}) {
		t.Fatal("link key ignored configuration, order or object content")
	}
}

func TestMemoryAdmission(t *testing.T) {
	b := MemoryBudget{WorkBytes: 128}
	if b.Weight(12) != 12 || b.Weight(1024) != 128 || b.Weight(0) != 128 {
		t.Fatal("large or unestimated tasks must run exclusively")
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

		didPanic := false
		func() {
			defer func() { _ = recover() }()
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
		if !didPanic {
			t.Fatal("leader did not execute panic")
		}
		if err := <-waiterDone; !errors.Is(err, errInFlightAborted) {
			t.Fatalf("waiter error = %v, want errInFlightAborted", err)
		}
		got, err := fl.Do(pKey, func() (ArtifactRef, error) { return want, nil })
		if err != nil || got != want {
			t.Fatalf("retry after panic = (%+v, %v), want (%+v, nil)", got, err, want)
		}
	})
}
