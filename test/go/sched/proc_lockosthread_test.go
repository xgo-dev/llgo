package sched_test

import (
	"crypto/rand"
	"fmt"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"
)

var lockOSMainTID int

func init() {
	switch os.Getenv(schedSubprocEnv) {
	case "LockOSThreadMain":
		// init runs on the main OS thread.
		lockOSMainTID = gettid()
	case "LockOSThreadAlt", "LockOSThreadAvoidsStatePropagation", "LockOSThreadLockedSpawnClean":
		// Pin the main goroutine to the main OS thread from init.
		runtime.LockOSThread()
	}

	registerSubproc("LockOSThreadMain", subprocLockOSThreadMain)
	registerSubproc("LockOSThreadAlt", subprocLockOSThreadAlt)
	registerSubproc("LockOSThreadAvoidsStatePropagation", subprocLockOSThreadAvoidsStatePropagation)
	registerSubproc("LockOSThreadLockedSpawnClean", subprocLockOSThreadLockedSpawnClean)
	registerSubproc("LockOSThreadTemplateThreadRace", subprocLockOSThreadTemplateThreadRace)
	registerSubproc("LockOSThreadVgetrandom", subprocLockOSThreadVgetrandom)
	registerSubproc("LockOSThreadNestingExit", subprocLockOSThreadNestingExit)
}

func subprocLockOSThreadMain() {
	if runtime.GOMAXPROCS(-1) != 1 {
		fmt.Println("requires GOMAXPROCS=1")
		os.Exit(1)
	}
	// Under GOMAXPROCS=1, a child goroutine that calls LockOSThread and exits
	// without unlocking must terminate its locked OS thread (whether the
	// runtime initially ran it on mainTID as in Go or migrated it off gMainM
	// onto a worker thread as in LLGo) while main continues cleanly on a
	// different thread.
	var lockedTID int
	ready := make(chan bool, 1)
	go func() {
		runtime.LockOSThread()
		lockedTID = gettid()
		ready <- true
		// Exit with the thread locked, which must terminate lockedTID.
	}()
	<-ready
	for range 100 {
		time.Sleep(1 * time.Millisecond)
		if lockedTID != 0 && gettid() == lockedTID {
			fmt.Println("goroutine migrated to locked thread")
			os.Exit(1)
		}
		exists, supported, err := tidExists(lockedTID)
		if err != nil {
			fmt.Println("error:", err.Error())
			os.Exit(1)
		}
		if !supported || !exists {
			fmt.Println("OK")
			return
		}
	}
	fmt.Println("locked thread", lockedTID, "still running")
	os.Exit(1)
}

func subprocLockOSThreadAlt() {
	var subTID int
	ready := make(chan bool, 1)
	go func() {
		runtime.LockOSThread()
		subTID = gettid()
		ready <- true
		// Exit with the thread locked.
	}()
	<-ready
	runtime.UnlockOSThread()
	for range 100 {
		time.Sleep(1 * time.Millisecond)
		if subTID != 0 && gettid() == subTID {
			fmt.Println("locked thread reused")
			os.Exit(1)
		}
		exists, supported, err := tidExists(subTID)
		if err != nil {
			fmt.Println("error:", err.Error())
			return
		}
		if !supported || !exists {
			fmt.Println("OK")
			return
		}
	}
	fmt.Println("sub thread", subTID, "still running")
}

func subprocLockOSThreadAvoidsStatePropagation() {
	if runtime.GOMAXPROCS(-1) != 1 {
		fmt.Println("requires GOMAXPROCS=1")
		os.Exit(1)
	}
	if err := chdir("/"); err != nil {
		fmt.Println("failed to chdir:", err.Error())
		os.Exit(1)
	}
	cwd, err := getcwd()
	if err != nil {
		fmt.Println("failed to get cwd:", err.Error())
		os.Exit(1)
	}
	if cwd != "" && cwd != "/" {
		fmt.Println("unexpected cwd", cwd, "wanted /")
		os.Exit(1)
	}

	ready := make(chan bool, 1)
	go func() {
		runtime.LockOSThread()
		if err := unshareFs(); err != nil {
			if err == errNotPermitted {
				fmt.Println("unshare not permitted")
				os.Exit(0)
			}
			fmt.Println("failed to unshare fs:", err.Error())
			os.Exit(1)
		}
		if err := chdir(os.TempDir()); err != nil {
			fmt.Println("failed to chdir:", err.Error())
			os.Exit(1)
		}
		ready <- true
		// Exit with the thread locked.
	}()
	<-ready

	done := make(chan bool)
	go func() {
		runtime.LockOSThread()
		wd, err := getcwd()
		if err != nil {
			fmt.Println("failed to get cwd:", err.Error())
			os.Exit(1)
		}
		if wd != cwd {
			fmt.Println("bad state from old thread propagated after it should have died")
			os.Exit(1)
		}
		<-done
		runtime.UnlockOSThread()
	}()
	done <- true
	runtime.UnlockOSThread()
	fmt.Println("OK")
}

// subprocLockOSThreadLockedSpawnClean deterministically verifies that a worker
// M spawned while a locked goroutine holds a tainted OS thread (unshare(CLONE_FS)
// + chdir(TempDir)) is cloned from a clean template thread rather than from the
// tainted locked M (both while locked and during locked-M exit).
func subprocLockOSThreadLockedSpawnClean() {
	if err := chdir("/"); err != nil {
		fmt.Println("failed to chdir:", err.Error())
		os.Exit(1)
	}
	cwd, err := getcwd()
	if err != nil {
		fmt.Println("failed to get cwd:", err.Error())
		os.Exit(1)
	}
	if cwd != "" && cwd != "/" {
		fmt.Println("unexpected cwd", cwd, "wanted /")
		os.Exit(1)
	}

	childDone := make(chan string, 1)
	go func() {
		runtime.LockOSThread()
		if err := unshareFs(); err != nil {
			if err == errNotPermitted {
				fmt.Println("unshare not permitted")
				os.Exit(0)
			}
			fmt.Println("failed to unshare fs:", err.Error())
			os.Exit(1)
		}
		if err := chdir(os.TempDir()); err != nil {
			fmt.Println("failed to chdir:", err.Error())
			os.Exit(1)
		}
		// Spawn a new locked goroutine directly from the tainted locked M while
		// holding this thread locked (so a brand-new worker M must be created).
		innerDone := make(chan string, 1)
		go func() {
			runtime.LockOSThread()
			wd, err := getcwd()
			if err != nil {
				innerDone <- "failed to get cwd: " + err.Error()
				return
			}
			if wd != cwd {
				innerDone <- "bad state propagated to child worker spawned from locked thread: " + wd
				return
			}
			runtime.UnlockOSThread()
			innerDone <- "OK"
		}()
		childDone <- <-innerDone
		// Exit with the tainted thread locked so it must terminate cleanly.
	}()
	if res := <-childDone; res != "OK" {
		fmt.Println(res)
		os.Exit(1)
	}
	runtime.UnlockOSThread()
	fmt.Println("OK")
}

func subprocLockOSThreadTemplateThreadRace() {
	runtime.GOMAXPROCS(4)
	go func() {
		var m runtime.MemStats
		for {
			runtime.ReadMemStats(&m)
		}
	}()

	start := time.Now().Add(5 * time.Millisecond)
	var wg sync.WaitGroup
	wg.Add(2)
	for range 2 {
		go func() {
			for time.Now().Before(start) {
			}
			go func() {}()
			runtime.LockOSThread()
			runtime.Gosched()
			wg.Done()
		}()
	}
	wg.Wait()
	fmt.Println("OK")
}

var vgetrandomSink = 1

func subprocLockOSThreadVgetrandom() {
	const parallelism = 32
	ch := make(chan struct{}, parallelism)
	for range parallelism {
		ch <- struct{}{}
	}
	const iterations = 160
	for range iterations {
		<-ch
		go func() {
			defer func() {
				ch <- struct{}{}
			}()
			runtime.LockOSThread()
			var b [1]byte
			if _, err := rand.Read(b[:]); err != nil {
				panic(err)
			}
			acc := 0
			for range 200_000 {
				acc += vgetrandomSink
			}
			if acc == 0 {
				panic("impossible")
			}
		}()
	}
	for range parallelism {
		<-ch
	}
	fmt.Println("OK")
}

// subprocLockOSThreadNestingExit tests LockOSThread nesting count strictly
// through public behavior: double LockOSThread + single UnlockOSThread must
// still leave the thread locked on goroutine exit (so the thread terminates
// on Linux and is never reused).
func subprocLockOSThreadNestingExit() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var subTID int
	ready := make(chan struct{}, 1)
	go func() {
		runtime.LockOSThread()
		runtime.LockOSThread()
		subTID = gettid()
		runtime.UnlockOSThread() // depth must still be 1
		for range 8 {
			runtime.Gosched()
			if subTID != 0 && gettid() != subTID {
				fmt.Println("tid changed while nested lock still held")
				os.Exit(1)
			}
		}
		ready <- struct{}{}
		// Deliberately exit with depth == 1.
	}()
	<-ready

	for range 100 {
		time.Sleep(1 * time.Millisecond)
		if subTID != 0 && gettid() == subTID {
			fmt.Println("nested locked thread reused after exit")
			os.Exit(1)
		}
		exists, supported, err := tidExists(subTID)
		if err != nil {
			fmt.Println("error:", err.Error())
			os.Exit(1)
		}
		if !supported || !exists {
			fmt.Println("OK")
			return
		}
	}
	fmt.Println("nested locked thread", subTID, "still running")
}

func TestLockOSThreadNesting(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no threads on wasm yet")
	}

	// Verify nested Lock/Unlock stays pinned across Gosched/channel/sleep
	// and extra UnlockOSThread calls do not underflow the lock count.
	done := make(chan error, 1)
	go func() {
		runtime.UnlockOSThread() // extra unlock when unlocked must be safe no-op
		runtime.LockOSThread()
		runtime.LockOSThread()
		tid0 := gettid()
		runtime.UnlockOSThread() // count drops 2 -> 1; must stay locked
		ch := make(chan int, 1)
		for i := range 16 {
			runtime.Gosched()
			ch <- i
			<-ch
			if i%4 == 0 {
				time.Sleep(time.Millisecond)
			}
			if tid0 != 0 && gettid() != tid0 {
				done <- fmt.Errorf("tid changed from %d to %d while nested lock held", tid0, gettid())
				runtime.UnlockOSThread()
				return
			}
		}
		runtime.UnlockOSThread() // count drops 1 -> 0
		runtime.UnlockOSThread() // extra unlock must not go negative
		runtime.LockOSThread()   // must re-lock cleanly (depth == 1)
		tid1 := gettid()
		for range 8 {
			runtime.Gosched()
			if tid1 != 0 && gettid() != tid1 {
				done <- fmt.Errorf("tid changed from %d to %d after re-lock", tid1, gettid())
				runtime.UnlockOSThread()
				return
			}
		}
		runtime.UnlockOSThread()
		done <- nil
	}()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	out, err := runSubproc(t, "LockOSThreadNestingExit", 10*time.Second)
	if err != nil {
		t.Fatalf("LockOSThreadNestingExit failed: %v\noutput:\n%s", err, out)
	}
	if out != "OK\n" {
		t.Fatalf("want %q, got %q", "OK\n", out)
	}
}

func TestLockOSThreadExit(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no threads on wasm yet")
	}

	t.Run("Main", func(t *testing.T) {
		out, err := runSubproc(t, "LockOSThreadMain", 10*time.Second, "GOMAXPROCS=1")
		if err != nil {
			t.Fatalf("LockOSThreadMain failed: %v\noutput:\n%s", err, out)
		}
		if out != "OK\n" {
			t.Fatalf("want %q, got %q", "OK\n", out)
		}
	})

	t.Run("Alt", func(t *testing.T) {
		out, err := runSubproc(t, "LockOSThreadAlt", 10*time.Second)
		if err != nil {
			t.Fatalf("LockOSThreadAlt failed: %v\noutput:\n%s", err, out)
		}
		if out != "OK\n" {
			t.Fatalf("want %q, got %q", "OK\n", out)
		}
	})
}

func TestLockOSThreadAvoidsStatePropagation(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no threads on wasm yet")
	}
	t.Run("AfterExit", func(t *testing.T) {
		out, err := runSubproc(t, "LockOSThreadAvoidsStatePropagation", 10*time.Second, "GOMAXPROCS=1")
		if err != nil {
			t.Fatalf("LockOSThreadAvoidsStatePropagation failed: %v\noutput:\n%s", err, out)
		}
		if out == "unshare not permitted\n" {
			t.Skip("unshare syscall not permitted on this system")
		}
		if out != "OK\n" {
			t.Fatalf("want %q, got %q", "OK\n", out)
		}
	})
	t.Run("LockedSpawn", func(t *testing.T) {
		out, err := runSubproc(t, "LockOSThreadLockedSpawnClean", 10*time.Second, "GOMAXPROCS=1")
		if err != nil {
			t.Fatalf("LockOSThreadLockedSpawnClean failed: %v\noutput:\n%s", err, out)
		}
		if out == "unshare not permitted\n" {
			t.Skip("unshare syscall not permitted on this system")
		}
		if out != "OK\n" {
			t.Fatalf("want %q, got %q", "OK\n", out)
		}
	})
}

func TestLockOSThreadTemplateThreadRace(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no threads on wasm yet")
	}
	iterations := 15
	if testing.Short() {
		iterations = 5
	}
	for i := range iterations {
		out, err := runSubproc(t, "LockOSThreadTemplateThreadRace", 10*time.Second)
		if err != nil {
			t.Fatalf("run %d: LockOSThreadTemplateThreadRace failed: %v\noutput:\n%s", i, err, out)
		}
		if out != "OK\n" {
			t.Fatalf("run %d: want %q, got %q", i, "OK\n", out)
		}
	}
}

func TestLockOSThreadVgetrandom(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no threads on wasm yet")
	}
	out, err := runSubproc(t, "LockOSThreadVgetrandom", 15*time.Second)
	if err != nil {
		t.Fatalf("LockOSThreadVgetrandom failed: %v\noutput:\n%s", err, out)
	}
	if out != "OK\n" {
		t.Fatalf("want %q, got %q", "OK\n", out)
	}
}
