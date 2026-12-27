package dag_test

import (
	"crypto/sha256"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/xgo-dev/llgo/internal/dag"
)

func runFormalObjectFlightDedupTest(t *testing.T) {
	var flight dag.ObjectFlight
	be := modelBackend{id: "llvm-cgo"}
	cgu := sha256.Sum256([]byte("shared-dep-cgu"))
	sliceA := sha256.Sum256([]byte("slice-assumptions-A"))
	sliceB := sha256.Sum256([]byte("slice-assumptions-B"))
	cfg := sha256.Sum256([]byte("cfg-v1"))

	keySame := dag.ObjectKey(be, cgu, sliceA, cfg)
	keyDiff := dag.ObjectKey(be, cgu, sliceB, cfg)

	// Sub-case 1: 8 concurrent cold-start callers requesting the SAME ObjectKey
	// (e.g. two test binaries cold-starting simultaneously) execute CompileCGU strictly ONCE.
	const nCallers = 8
	var sameCalls atomic.Int32
	allReady := make(chan struct{})
	var readyCount atomic.Int32
	releaseCompile := make(chan struct{})
	compileStarted := make(chan struct{})

	var wg sync.WaitGroup
	results := make([][]byte, nCallers)
	errs := make([]error, nCallers)
	for i := range nCallers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if readyCount.Add(1) == nCallers {
				close(allReady)
			}
			<-allReady
			results[idx], errs[idx] = flight.Do(keySame, func() ([]byte, error) {
				if sameCalls.Add(1) == 1 {
					close(compileStarted)
				}
				<-releaseCompile
				return []byte("compiled-obj-A"), nil
			})
		}(i)
	}
	<-compileStarted
	// Deterministically wait until all remaining 7 callers are queued in-flight
	// on the single active CompileCGU before releasing it (zero race/flakiness).
	for flight.Waiters(keySame) < nCallers-1 {
		runtime.Gosched()
	}
	close(releaseCompile)
	wg.Wait()

	if got := sameCalls.Load(); got != 1 {
		t.Fatalf("concurrent identical ObjectKey compiled %d times, want strictly 1", got)
	}
	for i := range nCallers {
		if errs[i] != nil || string(results[i]) != "compiled-obj-A" {
			t.Fatalf("caller %d got (%q, %v), want (%q, nil)", i, results[i], errs[i], "compiled-obj-A")
		}
	}

	// Sub-case 2: 2 concurrent entries with DIFFERENT SliceHash assumptions (different
	// ObjectKeys) MUST execute concurrently in parallel (strict two-way barrier:
	// would deadlock if serialized by a coarse global lock).
	var diffCalls atomic.Int32
	inA := make(chan struct{})
	inB := make(chan struct{})
	var wg2 sync.WaitGroup
	wg2.Add(2)
	go func() {
		defer wg2.Done()
		got, err := flight.Do(keySame, func() ([]byte, error) {
			diffCalls.Add(1)
			close(inA)
			<-inB
			return []byte("obj-slice-A"), nil
		})
		if err != nil || string(got) != "obj-slice-A" {
			t.Errorf("keySame got (%q, %v), want (%q, nil)", got, err, "obj-slice-A")
		}
	}()
	go func() {
		defer wg2.Done()
		got, err := flight.Do(keyDiff, func() ([]byte, error) {
			diffCalls.Add(1)
			close(inB)
			<-inA
			return []byte("obj-slice-B"), nil
		})
		if err != nil || string(got) != "obj-slice-B" {
			t.Errorf("keyDiff got (%q, %v), want (%q, nil)", got, err, "obj-slice-B")
		}
	}()
	wg2.Wait()
	if got := diffCalls.Load(); got != 2 {
		t.Fatalf("concurrent distinct ObjectKeys compiled %d times, want 2", got)
	}
}

func runFormalObjectFlightPanicAndGoexitTest(t *testing.T) {
	var flight dag.ObjectFlight
	key := sha256.Sum256([]byte("panic-flight-key"))

	// Sub-case 1: Leader panics while a follower is queued on the same key.
	//   - Leader caller still observes the original panic value;
	//   - Follower wakes with a non-nil error (NEVER (nil, nil));
	//   - Subsequent retry on the same key succeeds cleanly.
	leaderStarted := make(chan struct{})
	releaseLeader := make(chan struct{})
	var recovered any
	var followerBytes []byte
	var followerErr error

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer func() { recovered = recover() }()
		_, _ = flight.Do(key, func() ([]byte, error) {
			close(leaderStarted)
			<-releaseLeader
			panic("boom-compile")
		})
	}()
	<-leaderStarted
	go func() {
		defer wg.Done()
		followerBytes, followerErr = flight.Do(key, func() ([]byte, error) {
			return []byte("should-not-run"), nil
		})
	}()
	for flight.Waiters(key) < 1 {
		runtime.Gosched()
	}
	close(releaseLeader)
	wg.Wait()

	if recovered != "boom-compile" {
		t.Fatalf("leader recovered = %v, want %q", recovered, "boom-compile")
	}
	if followerErr == nil {
		t.Fatalf("waiter received (bytes=%q, err=nil) after leader panic; must fail with non-nil error", followerBytes)
	}
	if followerBytes != nil {
		t.Fatalf("waiter received non-nil bytes %q on leader panic", followerBytes)
	}

	// Retry on the exact same key MUST succeed cleanly (in-flight entry cleared).
	got, err := flight.Do(key, func() ([]byte, error) {
		return []byte("retry-ok"), nil
	})
	if err != nil || string(got) != "retry-ok" {
		t.Fatalf("retry after leader panic got (%q, %v), want (%q, nil)", got, err, "retry-ok")
	}

	// Sub-case 2: Leader terminates via runtime.Goexit() while a follower waits.
	keyExit := sha256.Sum256([]byte("goexit-flight-key"))
	exitStarted := make(chan struct{})
	releaseExit := make(chan struct{})
	var exitFollowerBytes []byte
	var exitFollowerErr error

	var wgExit sync.WaitGroup
	wgExit.Add(2)
	go func() {
		defer wgExit.Done()
		_, _ = flight.Do(keyExit, func() ([]byte, error) {
			close(exitStarted)
			<-releaseExit
			runtime.Goexit()
			return nil, nil
		})
	}()
	<-exitStarted
	go func() {
		defer wgExit.Done()
		exitFollowerBytes, exitFollowerErr = flight.Do(keyExit, func() ([]byte, error) {
			return []byte("should-not-run"), nil
		})
	}()
	for flight.Waiters(keyExit) < 1 {
		runtime.Gosched()
	}
	close(releaseExit)
	wgExit.Wait()

	if exitFollowerErr == nil || exitFollowerBytes != nil {
		t.Fatalf("waiter after leader Goexit got (%q, %v), want (nil, non-nil err)", exitFollowerBytes, exitFollowerErr)
	}
	got2, err2 := flight.Do(keyExit, func() ([]byte, error) {
		return []byte("retry-after-goexit-ok"), nil
	})
	if err2 != nil || string(got2) != "retry-after-goexit-ok" {
		t.Fatalf("retry after leader Goexit got (%q, %v), want (%q, nil)", got2, err2, "retry-after-goexit-ok")
	}

	// Sub-case 3: Leader calls panic(nil) under GODEBUG=panicnil=1.
	// Uses in-process t.Setenv (portable across host AND wasip1/wasm Wasmtime)
	// so Go's runtime live-updates panicnil without spawning a subprocess.
	t.Run("PanicNilUnderGODEBUG", func(t *testing.T) {
		if prev := os.Getenv("GODEBUG"); prev == "" {
			t.Setenv("GODEBUG", "panicnil=1")
		} else {
			t.Setenv("GODEBUG", prev+",panicnil=1")
		}
		keyNil := sha256.Sum256([]byte("panicnil-flight-key"))
		nilStarted := make(chan struct{})
		releaseNil := make(chan struct{})
		returnedNormally := false
		var nilRecovered any = "sentinel-not-recovered"
		var nilFollowerBytes []byte
		var nilFollowerErr error

		var wgNil sync.WaitGroup
		wgNil.Add(2)
		go func() {
			defer wgNil.Done()
			defer func() { nilRecovered = recover() }()
			_, _ = flight.Do(keyNil, func() ([]byte, error) {
				close(nilStarted)
				<-releaseNil
				panic(nil)
			})
			returnedNormally = true
		}()
		<-nilStarted
		go func() {
			defer wgNil.Done()
			nilFollowerBytes, nilFollowerErr = flight.Do(keyNil, func() ([]byte, error) {
				return []byte("should-not-run"), nil
			})
		}()
		for flight.Waiters(keyNil) < 1 {
			runtime.Gosched()
		}
		close(releaseNil)
		wgNil.Wait()

		if returnedNormally {
			t.Fatal("ObjectFlight.Do swallowed leader panic(nil) under GODEBUG=panicnil=1")
		}
		if nilRecovered != nil {
			t.Fatalf("leader recover() under GODEBUG=panicnil=1 = %T(%v), want nil", nilRecovered, nilRecovered)
		}
		if nilFollowerErr == nil || nilFollowerBytes != nil {
			t.Fatalf("waiter under GODEBUG=panicnil=1 got (%q, %v), want (nil, non-nil err)", nilFollowerBytes, nilFollowerErr)
		}
		got3, err3 := flight.Do(keyNil, func() ([]byte, error) {
			return []byte("retry-after-panicnil-ok"), nil
		})
		if err3 != nil || string(got3) != "retry-after-panicnil-ok" {
			t.Fatalf("retry after panic(nil) got (%q, %v), want (%q, nil)", got3, err3, "retry-after-panicnil-ok")
		}
	})
}
