package dsim_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/dsim"
)

const workloadEnv = "LLGO_DSIM_TEST_WORKLOAD"

func TestMain(m *testing.M) {
	mode := os.Getenv(workloadEnv)
	if mode != "" {
		if !dsim.Enabled() {
			fmt.Fprintln(os.Stderr, "workload requires -tags=llgo_dsim under llgo")
			os.Exit(3)
		}
		var err error
		var hash uint64
		switch mode {
		case "gmp_resize":
			hash, err = runGMPWorkStealHandoffResizeWorkload()
		case "conc_gc_full":
			hash, err = runConcurrentGCInterleavingWorkload()
		case "oracle_selftest":
			hash, err = runOracleSelfTestWorkload()
		default:
			fmt.Fprintf(os.Stderr, "unknown workload mode: %s\n", mode)
			os.Exit(2)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "WORKLOAD_ERR=%v\n", err)
			os.Exit(1)
		}
		st := dsim.Snapshot()
		fmt.Printf("WORKLOAD_HASH=0x%016x CONC_GC=%d CF_ALLOC=%d CF_FREE=%d\n",
			hash, st.ConcGCCycles, st.CFrameAllocs, st.CFrameFrees)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type subprocResult struct {
	stdout       string
	stats        dsim.Stats
	workloadHash uint64
	concGCCycles uint64
	cfAllocs     uint64
	cfFrees      uint64
}

func runWorkloadSubproc(t *testing.T, mode string, seed uint64, extraEnv ...string) subprocResult {
	t.Helper()
	if !dsim.Enabled() {
		t.Skip("requires LLGo build with -tags=llgo_dsim")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, exe)
	overrides := map[string]bool{
		workloadEnv:          true,
		dsim.EnvSeed:         true,
		dsim.EnvTraceSummary: true,
		"GOMAXPROCS":         true,
	}
	for _, kv := range extraEnv {
		if k, _, ok := strings.Cut(kv, "="); ok {
			overrides[k] = true
		}
	}
	env := make([]string, 0, len(os.Environ())+len(extraEnv)+4)
	for _, kv := range os.Environ() {
		if k, _, ok := strings.Cut(kv, "="); ok && overrides[k] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"GOMAXPROCS=4",
		workloadEnv+"="+mode,
		fmt.Sprintf("%s=%d", dsim.EnvSeed, seed),
		dsim.EnvTraceSummary+"=1",
	)
	env = append(env, extraEnv...)
	cmd.Env = env

	outBytes, runErr := cmd.CombinedOutput()
	out := string(outBytes)
	if runErr != nil {
		t.Fatalf("workload=%s seed=%d failed (%v):\n%s", mode, seed, runErr, out)
	}
	st, ok := dsim.ParseSummaryLine(out)
	if !ok {
		t.Fatalf("workload=%s seed=%d missing LLGO_DSIM_SUMMARY line:\n%s", mode, seed, out)
	}
	res := subprocResult{stdout: out, stats: st}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "WORKLOAD_HASH=") {
			continue
		}
		for _, f := range strings.Fields(line) {
			k, v, has := strings.Cut(f, "=")
			if !has {
				continue
			}
			u, perr := strconv.ParseUint(v, 0, 64)
			if perr != nil {
				continue
			}
			switch k {
			case "WORKLOAD_HASH":
				res.workloadHash = u
			case "CONC_GC":
				res.concGCCycles = u
				res.stats.ConcGCCycles = u
			case "CF_ALLOC":
				res.cfAllocs = u
				res.stats.CFrameAllocs = u
			case "CF_FREE":
				res.cfFrees = u
				res.stats.CFrameFrees = u
			}
		}
	}
	return res
}

// --- Workload 1: Multi-M Work Stealing, Direct-Wake, Handoff, Preemption, GOMAXPROCS Resize ---

func runGMPWorkStealHandoffResizeWorkload() (uint64, error) {
	runtime.GOMAXPROCS(4)

	const numWorkers = 8
	const rounds = 24
	workCh := make(chan uint64, 4)
	ackCh := make(chan uint64, numWorkers)
	var doneCount atomic.Int64
	var accSum atomic.Uint64

	var wg sync.WaitGroup
	// 1. Producer feeding buffered/unbuffered handoff channels + Gosched.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for r := uint64(1); r <= numWorkers*rounds; r++ {
			workCh <- dsim.Mix64(r * 0x9e3779b97f4a7c15)
			if (r & 3) == 0 {
				runtime.Gosched()
			}
		}
		close(workCh)
	}()

	// 2. Worker pool exercising work stealing, direct wake, and cooperative preemption.
	for w := 0; w < numWorkers; w++ {
		wid := uint64(w + 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			var local uint64
			for item := range workCh {
				// Short CPU spin exercises cooperative preemption backedge without wall delay.
				spin := item ^ wid
				for k := 0; k < 256; k++ {
					spin = spin*6364136223846793005 + 1442695040888963407
				}
				local ^= dsim.Mix64(spin ^ wid)
				doneCount.Add(1)
				if (doneCount.Load() & 7) == 0 {
					runtime.Gosched()
				}
			}
			ackCh <- local
		}()
	}

	// 3. Direct-wake LockOSThread migration goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		ping := make(chan uint64)
		pong := make(chan uint64)
		go func() {
			for i := uint64(1); i <= 8; i++ {
				v := <-ping
				pong <- dsim.Mix64(v ^ i)
			}
		}()
		var h uint64
		for i := uint64(1); i <= 8; i++ {
			ping <- i * 17
			h ^= <-pong
		}
		accSum.Add(h)
	}()

	// 4. Adversarial GOMAXPROCS resize driver (shrink + grow conservation).
	wg.Add(1)
	go func() {
		defer wg.Done()
		seq := []int{2, 1, 4, 2, 3, 1, 4}
		for _, np := range seq {
			runtime.GOMAXPROCS(np)
			runtime.Gosched()
		}
	}()

	wg.Wait()
	close(ackCh)
	var total uint64 = accSum.Load()
	for v := range ackCh {
		total ^= v
	}
	if got, want := doneCount.Load(), int64(numWorkers*rounds); got != want {
		return 0, fmt.Errorf("completed items=%d want=%d", got, want)
	}
	if viols := dsim.CheckNow(true); viols != 0 {
		return 0, fmt.Errorf("runtime invariant oracle reported %d violation(s)", viols)
	}
	return total, nil
}

// --- Workload 2: Concurrent GC + Allocations + Channels + Select + Timers + Panic/Recover + Finalizers ---

func recursiveShadowCheck(depth int, node *dsim.CheckNode, ch chan *dsim.CheckNode) error {
	local := dsim.NewCheckNode(node.ID+uint64(depth)*1000, uint64(depth), 77)
	local.Peer = node
	if depth == 0 {
		runtime.Gosched()
		ch <- local
		got := <-ch
		if err := got.Verify(1); err != nil {
			return err
		}
		return local.Verify(1)
	}
	if err := recursiveShadowCheck(depth-1, local, ch); err != nil {
		return err
	}
	return local.Verify(1)
}

func panicRecoverWithLiveFrame(node *dsim.CheckNode) (err error) {
	kept := dsim.NewCheckNode(node.ID+90000, node.Generation+1, 55)
	kept.Peer = node
	defer func() {
		r := recover()
		if r == nil {
			err = fmt.Errorf("expected recovered panic")
			return
		}
		if rNode, ok := r.(*dsim.CheckNode); !ok {
			err = fmt.Errorf("unexpected panic payload type %T", r)
			return
		} else if verr := rNode.Verify(1); verr != nil {
			err = fmt.Errorf("panic payload corrupted: %w", verr)
			return
		}
		if verr := kept.Verify(1); verr != nil {
			err = fmt.Errorf("live defer frame node corrupted: %w", verr)
		}
	}()
	runtime.Gosched()
	panic(kept)
}

func runConcurrentGCInterleavingWorkload() (uint64, error) {
	runtime.GOMAXPROCS(4)

	const numRoots = 32
	roots := make([]*dsim.CheckNode, numRoots)
	for i := 0; i < numRoots; i++ {
		roots[i] = dsim.NewCheckNode(uint64(i+1), 0, 10)
	}
	for i := 0; i < numRoots; i++ {
		roots[i].Peer = roots[(i+1)%numRoots]
		roots[i].Next = roots[(i+7)%numRoots]
	}

	var finFired atomic.Int32
	var cleanFired atomic.Int32
	for i := 0; i < 16; i++ {
		obj := dsim.NewCheckNode(uint64(5000+i), 0, 99)
		runtime.SetFinalizer(obj, func(n *dsim.CheckNode) {
			if n != nil && n.Verify(0) == nil {
				finFired.Add(1)
			}
		})
		cobj := dsim.NewCheckNode(uint64(6000+i), 0, 88)
		tag := cobj.Checksum
		runtime.AddCleanup(cobj, func(v uint64) {
			if v != 0 {
				cleanFired.Add(1)
			}
		}, tag)
	}

	chanA := make(chan *dsim.CheckNode, 4)
	chanB := make(chan *dsim.CheckNode, 4)
	errCh := make(chan error, 16)
	var wg sync.WaitGroup

	// 1. Mutator goroutines allocating garbage + mutating rooted graphs + hammering hybrid WB.
	for g := 0; g < 4; g++ {
		gid := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := dsim.Mix64(uint64(gid+1) * 0x517cc1b727220a95)
			held := dsim.NewCheckNode(uint64(100+gid), 0, 20)
			for iter := 0; iter < 40; iter++ {
				// Allocate pointer-rich and noscan transient objects to pressure TLAB & concurrent mark.
				junk := make([]*dsim.CheckNode, 8)
				for j := range junk {
					junk[j] = dsim.NewCheckNode(uint64(2000+iter*8+j), uint64(iter), uint64(gid))
				}
				_ = make([]byte, 4096)

				idx := (gid*8 + (iter & 7)) % numRoots
				peer := roots[(idx+3)%numRoots]
				next := roots[(idx+5)%numRoots]
				held.Mutate(peer, next)
				if (iter & 1) == 0 {
					chanA <- dsim.NewCheckNode(uint64(300+gid*64+iter), uint64(iter), 30)
				} else {
					chanB <- dsim.NewCheckNode(uint64(400+gid*64+iter), uint64(iter), 40)
				}
				if (iter & 7) == 7 {
					// Exercise shadow stack + panic/recover across live frames.
					if perr := panicRecoverWithLiveFrame(held); perr != nil {
						errCh <- perr
						return
					}
					runtime.GC()
				}
				if (dsim.NextRand(&rng) & 3) == 0 {
					runtime.Gosched()
				}
			}
			if verr := held.Verify(1); verr != nil {
				errCh <- verr
			}
		}()
	}

	// 2. Select + virtual timer consumer (exercises instant virtual clock jumps!).
	wg.Add(1)
	go func() {
		defer wg.Done()
		shadowCh := make(chan *dsim.CheckNode, 1)
		received := 0
		for received < 160 {
			timer := time.NewTimer(50 * time.Millisecond)
			select {
			case n := <-chanA:
				timer.Stop()
				if err := n.Verify(0); err != nil {
					errCh <- err
					return
				}
				received++
			case n := <-chanB:
				timer.Stop()
				if err := n.Verify(0); err != nil {
					errCh <- err
					return
				}
				received++
			case <-timer.C:
				// Virtual timeout fired cleanly; verify shadow stack across recursion.
				if err := recursiveShadowCheck(4, roots[received%numRoots], shadowCh); err != nil {
					errCh <- err
					return
				}
			}
			if received == 40 || received == 120 {
				if err := recursiveShadowCheck(4, roots[received%numRoots], shadowCh); err != nil {
					errCh <- err
					return
				}
			}
		}
	}()

	// 3. Dedicated virtual-timer sleeper verifying long virtual sleeps finish in <1ms wall time.
	wg.Add(1)
	go func() {
		defer wg.Done()
		local := dsim.NewCheckNode(777, 1, 77)
		time.Sleep(150 * time.Millisecond)
		if err := local.Verify(0); err != nil {
			errCh <- err
			return
		}
		time.Sleep(150 * time.Millisecond)
		if err := local.Verify(0); err != nil {
			errCh <- err
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			return 0, err
		}
	}

	// Force final GC cycles to drain finalizers and verify every rooted live object.
	for i := 0; i < 3; i++ {
		runtime.GC()
		runtime.Gosched()
	}
	var digest uint64 = 14695981039346656037
	for i, n := range roots {
		if err := n.Verify(2); err != nil {
			return 0, fmt.Errorf("root[%d]: %w", i, err)
		}
		digest = (digest ^ n.Checksum) * 1099511628211
	}
	if finFired.Load() == 0 && cleanFired.Load() == 0 {
		return 0, fmt.Errorf("expected finalizers or cleanups to drain across GC cycles")
	}
	digest = (digest ^ uint64(finFired.Load())) * 1099511628211
	digest = (digest ^ uint64(cleanFired.Load())) * 1099511628211
	if viols := dsim.CheckNow(true); viols != 0 {
		return 0, fmt.Errorf("runtime invariant oracle reported %d violation(s)", viols)
	}
	return digest, nil
}

func runOracleSelfTestWorkload() (uint64, error) {
	runtime.GOMAXPROCS(2)
	done := make(chan struct{})
	go func() {
		runtime.Gosched()
		close(done)
	}()
	<-done
	v := dsim.TriggerOracleSelfTest(77)
	if v != 1 {
		return 0, fmt.Errorf("TriggerOracleSelfTest returned %d, want 1", v)
	}
	return uint64(v), nil
}

// --- Core Adversarial Property Suite & Determinism Gate ---

func seedsForRun(t *testing.T, defaults []uint64) []uint64 {
	t.Helper()
	seed, explicit, err := dsim.SeedFromEnv(0)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if explicit {
		return []uint64{seed}
	}
	return defaults
}

func TestDSimGMPWorkStealHandoffResize(t *testing.T) {
	seeds := seedsForRun(t, []uint64{101, 202, 303, 404, 505, 606, 707, 808, 909, 1010, 1111, 1212})
	for _, seed := range seeds {
		res := runWorkloadSubproc(t, "gmp_resize", seed)
		if res.stats.Seed != seed {
			t.Fatalf("seed=%d: summary reported seed=%d", seed, res.stats.Seed)
		}
		if res.stats.Steps == 0 || res.stats.Switches == 0 || res.stats.OracleChecks == 0 {
			t.Fatalf("seed=%d: insufficient simulation activity: %s", seed, res.stats.FormatSummary())
		}
		if res.cfFrees > res.cfAllocs {
			t.Fatalf("seed=%d: cframe free underflow allocs=%d frees=%d", seed, res.cfAllocs, res.cfFrees)
		}
		t.Logf("gmp_resize %s", res.stats.FormatSummary())
	}
}

func TestDSimConcurrentGCInterleavingChecksums(t *testing.T) {
	seeds := seedsForRun(t, []uint64{1001, 2002, 3003, 4004, 5005, 6006, 7007, 8008, 9009, 10010, 11011, 12012})
	startWall := time.Now()
	for _, seed := range seeds {
		res := runWorkloadSubproc(t, "conc_gc_full", seed)
		if res.stats.Seed != seed {
			t.Fatalf("seed=%d: summary reported seed=%d", seed, res.stats.Seed)
		}
		if res.stats.OracleChecks == 0 || res.stats.Switches == 0 {
			t.Fatalf("seed=%d: insufficient simulation activity: %s", seed, res.stats.FormatSummary())
		}
		if res.stats.VirtualNs < uint64(250*time.Millisecond) {
			t.Fatalf("seed=%d: virtual clock did not advance across sleeps: vns=%d", seed, res.stats.VirtualNs)
		}
		if !dsim.SanitizerEnabled() && res.concGCCycles == 0 {
			t.Fatalf("seed=%d: expected real concurrent GC cycles > 0 (got 0): %s", seed, res.stats.FormatSummary())
		}
		t.Logf("conc_gc_full %s", res.stats.FormatSummary())
	}
	t.Logf("completed %d concurrent GC seeds in %v wall time", len(seeds), time.Since(startWall))
}

func TestDSimSameSeedByteIdenticalDeterminism(t *testing.T) {
	for _, mode := range []string{"gmp_resize", "conc_gc_full"} {
		t.Run(mode, func(t *testing.T) {
			const seedA uint64 = 77777
			const seedB uint64 = 88888
			runA1 := runWorkloadSubproc(t, mode, seedA)
			runA2 := runWorkloadSubproc(t, mode, seedA)
			if runA1.stats.TraceDigest != runA2.stats.TraceDigest ||
				runA1.stats.Steps != runA2.stats.Steps ||
				runA1.stats.Switches != runA2.stats.Switches ||
				runA1.stats.ClockJumps != runA2.stats.ClockJumps ||
				runA1.stats.VirtualNs != runA2.stats.VirtualNs ||
				runA1.workloadHash != runA2.workloadHash {
				t.Fatalf("%s seed=%d nondeterministic replay:\n  run1: %s wh=0x%016x\n  run2: %s wh=0x%016x",
					mode, seedA,
					runA1.stats.FormatSummary(), runA1.workloadHash,
					runA2.stats.FormatSummary(), runA2.workloadHash)
			}
			runB := runWorkloadSubproc(t, mode, seedB)
			if runA1.stats.TraceDigest == runB.stats.TraceDigest {
				t.Fatalf("%s distinct seeds %d and %d produced identical trace digest 0x%016x",
					mode, seedA, seedB, runA1.stats.TraceDigest)
			}
			t.Logf("%s byte-identical replay verified: seed=%d digest=0x%016x (seed=%d digest=0x%016x)",
				mode, seedA, runA1.stats.TraceDigest, seedB, runB.stats.TraceDigest)
		})
	}
}

func TestDSimReplayCLIEnvAndOracleDump(t *testing.T) {
	const replaySeed uint64 = 424242
	res := runWorkloadSubproc(t, "oracle_selftest", replaySeed)
	for _, want := range []string{
		"=== LLGO DSIM INVARIANT FAILURE ===",
		fmt.Sprintf("LLGO_DSIM_SEED=%d", replaySeed),
		"invariant: synthetic oracle self-test violation",
		"recent events:",
		"=== END LLGO DSIM FAILURE ===",
	} {
		if !strings.Contains(res.stdout, want) {
			t.Fatalf("oracle failure dump missing %q:\n%s", want, res.stdout)
		}
	}
}
