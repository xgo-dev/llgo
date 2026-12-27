package overlay_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

// isProcPinForbiddenRMWOp classifies hardware locked/RMW instructions.
// On ARM64, all LSE atomic RMWs, store-only LSE aliases, CAS/SWP, and LL/SC
// exclusive ops are forbidden in rtSyncProcPin and rtSyncProcUnpin. On AMD64,
// all lock-prefixed instructions are forbidden, and memory xchg* is checked
// separately.
func isProcPinForbiddenRMWOp(in asmInst, arch asmArch) bool {
	op := in.op
	if arch == asmArchARM64 {
		for _, pfx := range []string{
			"ldadd", "ldclr", "ldeor", "ldset", "ldsmax", "ldsmin", "ldumax", "ldumin",
			"stadd", "stclr", "steor", "stset", "stsmax", "stsmin", "stumax", "stumin",
			"cas", "swp", "ldaxr", "stlxr", "ldxr", "stxr",
		} {
			if strings.HasPrefix(op, pfx) {
				return true
			}
		}
		return false
	}
	return op == "lock"
}

func isAMD64MemXchg(in asmInst) bool {
	return strings.HasPrefix(in.op, "xchg") && strings.Contains(in.operands, "(")
}

func auditProcPinLIR(t *testing.T, label string, cgu *lir.CGU) {
	t.Helper()

	removedSyms := map[string]bool{
		"runtime.syncPinDepth":     true,
		"runtime.rtPoolFast":       true,
		"runtime.rtProcsShrinking": true,
		"runtime.rtPoolSlowPins":   true,
		"runtime.rtPoolBorrow":     true,
	}

	auditOne := func(fnName, wantSlow string) {
		fn := cgu.Func(fnName)
		if fn == nil {
			t.Fatalf("[%s] missing LIR function %s", label, fnName)
		}
		var sawSlowCall, sawLocksField bool
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				switch v.Op {
				case lir.OpAtomicRMW, lir.OpAtomicCmpXchg, lir.OpAtomicStore:
					t.Errorf("[%s] %s emitted forbidden atomic op %v", label, fnName, v.Op)
				case lir.OpAtomicLoad:
					if ord := lir.AtomicOrdering(v.AuxInt); ord != lir.OrderMonotonic {
						t.Errorf("[%s] %s emitted strong atomic load %v, want only relaxed rtSingleMainM check", label, fnName, ord)
					}
				case lir.OpFence:
					t.Errorf("[%s] %s emitted forbidden fence op", label, fnName)
				case lir.OpCall:
					if v.AuxSym == wantSlow {
						sawSlowCall = true
					} else {
						t.Errorf("[%s] %s calls unexpected %s", label, fnName, v.AuxSym)
					}
				case lir.OpSymAddr:
					if removedSyms[v.AuxSym] {
						t.Errorf("[%s] %s still references removed global %s", label, fnName, v.AuxSym)
					}
				case lir.OpFieldPtr:
					if v.AuxSym == "locks" {
						sawLocksField = true
					}
					if v.AuxSym == "poolPinned" {
						t.Errorf("[%s] %s still references removed pState.poolPinned", label, fnName)
					}
				}
			}
		}
		if !sawSlowCall {
			t.Errorf("[%s] %s missing out-of-line call to %s", label, fnName, wantSlow)
		}
		if !sawLocksField {
			t.Errorf("[%s] %s missing plain mState.locks update", label, fnName)
		}
	}

	auditOne("runtime.rtSyncProcPin", "runtime.rtSyncProcPinSlow")
	auditOne("runtime.rtSyncProcUnpin", "runtime.rtSyncProcUnpinSlow")
}

func auditProcPinZeroAtomicAsm(fn *asmFunc, slowSym string, maxSingleInsts, maxMultiInsts int) (singleInsts, multiInsts int, errs []string) {
	ws := fn.wholeStats()
	if ws.barriers != 0 {
		errs = append(errs, fmt.Sprintf("whole function has %d memory barrier(s), want 0", ws.barriers))
	}
	if ws.strongAtoms != 0 || ws.anyAtoms != 0 {
		errs = append(errs, fmt.Sprintf("whole function has atomics strong=%d any=%d, want 0 (STW-shrink zero-atomic path)",
			ws.strongAtoms, ws.anyAtoms))
	}
	for i := range fn.blocks {
		for _, in := range fn.blocks[i].insts {
			if isProcPinForbiddenRMWOp(in, fn.arch) {
				errs = append(errs, fmt.Sprintf("block %d contains forbidden locked/RMW instruction %q", i, in.raw))
			}
			if fn.arch == asmArchAMD64 && isAMD64MemXchg(in) {
				errs = append(errs, fmt.Sprintf("block %d contains forbidden memory xchg %q", i, in.raw))
			}
		}
		if fn.blockHasSym(i, "rtPoolFast") || fn.blockHasSym(i, "rtPoolBorrow") || fn.blockHasSym(i, "rtProcsShrinking") {
			errs = append(errs, fmt.Sprintf("block %d references removed slow-flag/borrow global", i))
		}
	}
	for _, c := range append(ws.directCalls, ws.tailCalls...) {
		if c != slowSym {
			errs = append(errs, fmt.Sprintf("calls unexpected %s (only %s allowed)", c, slowSym))
		}
	}

	noSlow := func(id int) bool { return !fn.blockCalls(id, slowSym) }
	// Single-M fast path passes through gMainM without calling slowSym.
	mainBlk := -1
	for i := range fn.blocks {
		if fn.blockHasSym(i, "gMainM") {
			mainBlk = i
			break
		}
	}
	if mainBlk < 0 {
		errs = append(errs, "missing single-M gMainM fast-path block")
	} else {
		p1, ok1 := fn.shortestPath(0, func(id int) bool { return id == mainBlk }, func(id int) bool {
			return noSlow(id) && (id == mainBlk || !fn.blockEndsWithRet(id))
		})
		p2, ok2 := fn.shortestPath(mainBlk, fn.blockEndsWithRet, noSlow)
		if !ok1 || !ok2 {
			errs = append(errs, "could not trace single-M fast path through gMainM to ret")
		} else {
			full := append(append([]int(nil), p1...), p2[1:]...)
			st := fn.statsForPath(full, false)
			singleInsts = st.insts
			if st.barriers != 0 || st.anyAtoms != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 {
				errs = append(errs, fmt.Sprintf("single-M fast path has barriers=%d atoms=%d calls=%v tails=%v, want all 0",
					st.barriers, st.anyAtoms, st.directCalls, st.tailCalls))
			}
			if singleInsts > maxSingleInsts {
				errs = append(errs, fmt.Sprintf("single-M fast path = %d insts, budget <= %d", singleInsts, maxSingleInsts))
			}
		}
	}

	// Multi-M owner fast path goes through gTLS (avoiding gMainM and slowSym) to ret.
	tlsBlk := -1
	for i := range fn.blocks {
		if fn.blockHasSym(i, "gTLS") {
			tlsBlk = i
			break
		}
	}
	if tlsBlk < 0 {
		errs = append(errs, "missing multi-M gTLS owner fast-path block")
	} else {
		noMainOrSlow := func(id int) bool { return noSlow(id) && id != mainBlk }
		p1, ok1 := fn.shortestPath(0, func(id int) bool { return id == tlsBlk }, func(id int) bool {
			return noMainOrSlow(id) && (id == tlsBlk || !fn.blockEndsWithRet(id))
		})
		p2, ok2 := fn.shortestPath(tlsBlk, fn.blockEndsWithRet, noMainOrSlow)
		if !ok1 || !ok2 {
			errs = append(errs, "could not trace multi-M owner fast path through gTLS to ret without slow call")
		} else {
			full := append(append([]int(nil), p1...), p2[1:]...)
			st := fn.statsForPath(full, false)
			multiInsts = st.insts
			if st.barriers != 0 || st.anyAtoms != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 {
				errs = append(errs, fmt.Sprintf("multi-M owner fast path has barriers=%d atoms=%d calls=%v tails=%v, want all 0",
					st.barriers, st.anyAtoms, st.directCalls, st.tailCalls))
			}
			if multiInsts > maxMultiInsts {
				errs = append(errs, fmt.Sprintf("multi-M owner fast path = %d insts, budget <= %d", multiInsts, maxMultiInsts))
			}
		}
	}

	return singleInsts, multiInsts, errs
}

func TestProcPinForbiddenRMWClassifier(t *testing.T) {
	armForbidden := []string{
		"ldaddal w8, w9, [x10]",
		"ldsetl w8, w9, [x10]",
		"ldclra w8, w9, [x10]",
		"ldeor w8, w9, [x10]",
		"ldsmaxal w8, w9, [x10]",
		"lduminal w8, w9, [x10]",
		"staddl w8, [x10]",
		"stsetl w8, [x10]",
		"stclr w8, [x10]",
		"steorl w8, [x10]",
		"casal w8, w9, [x10]",
		"swpal w8, w9, [x10]",
		"ldaxr w8, [x10]",
		"stlxr w9, w8, [x10]",
	}
	for _, raw := range armForbidden {
		var pendingTLV bool
		in := classifyAsmInst(raw, asmArchARM64, &pendingTLV)
		if !isProcPinForbiddenRMWOp(in, asmArchARM64) {
			t.Errorf("ARM64 RMW %q was NOT flagged forbidden", raw)
		}
	}
	for _, okRaw := range []string{"stlr w8, [x9]", "ldar w8, [x9]", "ldapr w8, [x9]", "ldr w8, [x9]", "str w8, [x9]"} {
		var pendingTLV bool
		in := classifyAsmInst(okRaw, asmArchARM64, &pendingTLV)
		if isProcPinForbiddenRMWOp(in, asmArchARM64) {
			t.Errorf("ARM64 non-RMW %q was falsely flagged forbidden", okRaw)
		}
	}

	amdForbidden := []string{
		"lock xaddl %eax, (%rdi)",
		"lock cmpxchgl %ecx, (%rdi)",
		"lock incl (%rdi)",
		"lock addl $1, (%rdi)",
		"lock orl $0, (%rsp)",
	}
	for _, raw := range amdForbidden {
		var pendingTLV bool
		in := classifyAsmInst(raw, asmArchAMD64, &pendingTLV)
		if !isProcPinForbiddenRMWOp(in, asmArchAMD64) {
			t.Errorf("AMD64 locked op %q was NOT flagged forbidden", raw)
		}
	}
	var pendingTLV bool
	if !isAMD64MemXchg(classifyAsmInst("xchgl %eax, 2448(%rcx)", asmArchAMD64, &pendingTLV)) {
		t.Error("AMD64 memory xchgl not detected")
	}
	if !isAMD64MemXchg(classifyAsmInst("xchgl %eax, runtime.syncPinDepth(%rip)", asmArchAMD64, &pendingTLV)) {
		t.Error("AMD64 RIP-relative memory xchgl not detected")
	}
	if isAMD64MemXchg(classifyAsmInst("xchgl %eax, %ebx", asmArchAMD64, &pendingTLV)) {
		t.Error("AMD64 register-register xchgl falsely classified as memory xchg")
	}
}

// TestProcPinLockFreeHotPathAudit locks down that STW-coordinated GOMAXPROCS
// shrink collapses rtSyncProcPin and rtSyncProcUnpin to a zero-atomic,
// zero-barrier fast path (plain mState.locks++/-- and pp.id load) with all
// removed slow-flag/borrow machinery deleted and strict instruction budgets
// enforced on both darwin/arm64 and linux/amd64.
func TestProcPinLockFreeHotPathAudit(t *testing.T) {
	t.Parallel()
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:  &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		GoMinor: 27,
	})
	if err != nil {
		t.Fatalf("overlay.Resolve: %v", err)
	}
	for _, sf := range ps.Sources {
		if sf.FromGOROOT {
			continue
		}
		src := string(sf.Src)
		for _, removed := range []string{"syncPinDepth", "rtPoolFast", "rtProcsShrinking", "rtPoolSlowPins", "rtPoolBorrow", "poolPinned"} {
			if strings.Contains(src, removed) {
				t.Errorf("%s still references removed symbol %s", sf.Name, removed)
			}
		}
	}

	for _, tc := range []struct {
		goos, goarch string
		triple       string
		arch         asmArch
	}{
		{"darwin", "arm64", "arm64-apple-macosx", asmArchARM64},
		{"linux", "amd64", "x86_64-unknown-linux-gnu", asmArchAMD64},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			art := getSharedRuntimeAsmFixture(t, spec, tc.arch)
			auditProcPinLIR(t, tc.triple, art.cgu)
			if art.skipReason != "" {
				t.Skip(art.skipReason)
			}

			pinFn, perr := art.index.parseFunc("runtime.rtSyncProcPin")
			if perr != nil {
				t.Fatalf("%s: %v", tc.triple, perr)
			}
			pinSingle, pinMulti, errs := auditProcPinZeroAtomicAsm(pinFn, "runtime.rtSyncProcPinSlow", 14, 24)
			for _, e := range errs {
				t.Errorf("[%s] runtime.rtSyncProcPin: %s", tc.triple, e)
			}

			unpinFn, uerr := art.index.parseFunc("runtime.rtSyncProcUnpin")
			if uerr != nil {
				t.Fatalf("%s: %v", tc.triple, uerr)
			}
			unpinSingle, unpinMulti, uerrs := auditProcPinZeroAtomicAsm(unpinFn, "runtime.rtSyncProcUnpinSlow", 16, 22)
			for _, e := range uerrs {
				t.Errorf("[%s] runtime.rtSyncProcUnpin: %s", tc.triple, e)
			}

			t.Logf("[%s] STW-shrink zero-atomic procPin inst counts: rtSyncProcPin(single=%d multi=%d) rtSyncProcUnpin(single=%d multi=%d)",
				tc.triple, pinSingle, pinMulti, unpinSingle, unpinMulti)
		})
	}
}

// --- Exhaustive BFS Formal Model: STW-Shrink + Zero-Atomic procPin + Foreign C Thread ---

type stwPinMutant uint8

const (
	stwPinMutantNone stwPinMutant = iota
	stwPinMutantShrinkWithoutSTW
	stwPinMutantForeignSkipsPAcquire
	stwPinMutantSTWBreaksPinLock
	stwPinMutantShrinkSkipsDetachP
)

type stwShPC uint8

const (
	ssInit stwShPC = iota
	ssReqSTW
	ssInSTW
	ssDone
)

type stwM1PC uint8

const (
	smRun stwM1PC = iota
	smIdle
	smPinned
	smPinned2
	smSTWParked
	smDone
)

type stwFPC uint8

const (
	sfInit stwFPC = iota
	sfNeedP
	sfPinned
	sfPinned2
	sfSTWParked
	sfDone
)

// stwPinState models:
//   - Shrinker M0 calling GOMAXPROCS(1) from maxProcs=2 under STW (gcStopTheWorld).
//   - Go worker M1 initially owning P1 (p=1), doing zero-atomic procPin/procUnpin,
//     sync.Pool.pinSlow (reading GOMAXPROCS(0) while pinned), and STW parking when locks==0.
//   - Foreign C thread F (mp.id < 0, initially p=-1) calling sync.Pool.Get() via
//     rtSyncProcPinSlow -> rtAcquirePForForeignPin (acquiring a real idle P in
//     [0, maxProcs)) and releasing P in rtSyncProcUnpinSlow.
type stwPinState struct {
	shPC     stwShPC
	m1PC     stwM1PC
	fPC      stwFPC
	maxProcs uint8 // 2 or 1
	stwReq   bool
	m1P      int8 // -1 = none, 0 or 1
	fP       int8 // -1 = none, 0 or 1
	m1PinID  int8 // -1 = unpinned, else pinned pid
	fPinID   int8 // -1 = unpinned, else pinned pid
	m1Locks  uint8
	fLocks   uint8
	p0Busy   bool // P0 held by M0/M1/F
	p1Busy   bool // P1 held by M1/F
	m0Holds0 bool // M0 holds P0 (releases transiently when F requests P if needed)
}

func (s stwPinState) checkSafety() string {
	// Invariant 1 (Per-P Shard Exclusivity): M1 and F never hold active pins on the same pid.
	if s.m1PinID >= 0 && s.fPinID >= 0 && s.m1PinID == s.fPinID {
		return fmt.Sprintf("Invariant 1 (Shard Exclusivity): M1 and foreign F both pinned pid=%d", s.m1PinID)
	}
	// Invariant 2 (Bounds Safety): every active pin satisfies pid < maxProcs.
	if s.m1PinID >= 0 && uint8(s.m1PinID) >= s.maxProcs {
		return fmt.Sprintf("Invariant 2 (Bounds Safety): M1 pinned retired pid=%d >= maxProcs=%d", s.m1PinID, s.maxProcs)
	}
	if s.fPinID >= 0 && uint8(s.fPinID) >= s.maxProcs {
		return fmt.Sprintf("Invariant 2 (Bounds Safety): foreign F pinned retired pid=%d >= maxProcs=%d", s.fPinID, s.maxProcs)
	}
	return ""
}

func (s stwPinState) isTerminal() bool {
	return s.shPC == ssDone && s.m1PC == smDone && s.fPC == sfDone &&
		s.m1PinID < 0 && s.fPinID < 0 && !s.stwReq && s.maxProcs == 1 && !s.p1Busy
}

func stwPinNextStates(s stwPinState, mut stwPinMutant) []struct {
	label string
	next  stwPinState
} {
	type edge = struct {
		label string
		next  stwPinState
	}
	var out []edge
	add := func(lbl string, ns stwPinState) { out = append(out, edge{lbl, ns}) }

	// --- Shrinker M0 (GOMAXPROCS 2 -> 1) ---
	switch s.shPC {
	case ssInit:
		if s.m0Holds0 {
			// M0 may yield P0 before shrink so M1 or foreign F can exercise P0 prior to STW.
			ny := s
			ny.m0Holds0 = false
			ny.p0Busy = false
			add("M0:yieldP0BeforeShrink", ny)
			if mut == stwPinMutantShrinkWithoutSTW {
				ns := s
				ns.maxProcs = 1
				ns.shPC = ssDone
				add("M0:mutantShrinkWithoutSTW", ns)
			} else {
				ns := s
				ns.stwReq = true
				ns.shPC = ssReqSTW
				add("M0:gcStopTheWorld_request", ns)
			}
		} else if !s.p0Busy {
			nr := s
			nr.m0Holds0 = true
			nr.p0Busy = true
			add("M0:reacquireP0ForShrink", nr)
		}
	case ssReqSTW:
		m1Stopped := s.m1PC == smIdle || s.m1PC == smSTWParked || s.m1PC == smDone
		fStopped := s.fPC == sfInit || s.fPC == sfNeedP || s.fPC == sfSTWParked || s.fPC == sfDone
		if m1Stopped && fStopped {
			ns := s
			ns.shPC = ssInSTW
			add("M0:gcStopTheWorld_allStopped", ns)
		}
	case ssInSTW:
		ns := s
		ns.maxProcs = 1
		if mut != stwPinMutantShrinkSkipsDetachP {
			if ns.m1P >= 1 {
				ns.m1P = -1
				ns.p1Busy = false
			}
			if ns.fP >= 1 {
				ns.fP = -1
				ns.p1Busy = false
			}
		}
		ns.stwReq = false
		ns.shPC = ssDone
		add("M0:shrinkCommit_detachRetiredP_startTheWorld", ns)
	}

	// M0 yields P0 outside STW when done shrinking so foreign F or M1 can acquire P0.
	if s.shPC == ssDone && s.m0Holds0 && s.p0Busy && (s.fPC == sfNeedP || (s.m1PC == smRun && s.m1P < 0) || s.m1PC == smIdle) {
		ns := s
		ns.m0Holds0 = false
		ns.p0Busy = false
		add("M0:yieldP0ForWaiter", ns)
	}

	// --- Go Worker M1 ---
	switch s.m1PC {
	case smRun:
		// If STW requested and locks == 0, park at gcSTWCheck.
		if s.stwReq && s.m1Locks == 0 {
			ns := s
			ns.m1PC = smSTWParked
			add("M1:gcSTWPark", ns)
		}
		// M1 may release its P (entersyscall / idle) so foreign F can compete for P1 before shrink.
		if !s.stwReq && s.m1P >= 0 && s.m1Locks == 0 {
			ns := s
			if ns.m1P == 1 {
				ns.p1Busy = false
			} else if ns.m1P == 0 {
				ns.p0Busy = false
			}
			ns.m1P = -1
			ns.m1PC = smIdle
			add("M1:releaseP_idle", ns)
		}
		// Zero-atomic rtSyncProcPin fast path when mp.p != nil.
		if s.m1P >= 0 {
			ns := s
			ns.m1Locks++
			ns.m1PinID = s.m1P
			ns.m1PC = smPinned
			add("M1:procPinFast", ns)
		} else if !s.stwReq {
			// Slow path: mp.p == nil (detached during STW shrink) -> rtEnsurePForGo acquires valid P < maxProcs.
			if !s.p0Busy {
				ns := s
				ns.p0Busy = true
				ns.m1P = 0
				ns.m1Locks++
				ns.m1PinID = 0
				ns.m1PC = smPinned
				add("M1:procPinSlow_acquireP0", ns)
			}
		}
		// M1 may finish and release its P once shrink is done.
		if !s.stwReq && s.shPC == ssDone {
			ns := s
			if ns.m1P == 1 {
				ns.p1Busy = false
			} else if ns.m1P == 0 {
				ns.p0Busy = false
			}
			ns.m1P = -1
			ns.m1PC = smDone
			add("M1:releaseP_done", ns)
		}
	case smIdle:
		if !s.stwReq {
			if !s.p0Busy {
				ns := s
				ns.p0Busy = true
				ns.m1P = 0
				ns.m1PC = smRun
				add("M1:reacquireP0", ns)
			}
			if s.maxProcs > 1 && !s.p1Busy {
				ns := s
				ns.p1Busy = true
				ns.m1P = 1
				ns.m1PC = smRun
				add("M1:reacquireP1", ns)
			}
			if s.shPC == ssDone {
				ns := s
				ns.m1PC = smDone
				add("M1:idleDone", ns)
			}
		}
	case smPinned:
		if mut == stwPinMutantSTWBreaksPinLock && s.stwReq {
			// Mutant: M1 illegally parks for STW while pinned (ignoring mp.locks > 0).
			ns := s
			ns.m1PC = smSTWParked
			add("M1:mutantParkWhilePinned", ns)
		}
		// Nested pin (mp.locks 1 -> 2) stays on the same P.
		nsNested := s
		nsNested.m1Locks++
		nsNested.m1PC = smPinned2
		add("M1:procPinFast_nested", nsNested)
		// Unpin (mp.locks 1 -> 0).
		ns := s
		ns.m1Locks--
		ns.m1PinID = -1
		ns.m1PC = smRun
		add("M1:procUnpinFast", ns)
	case smPinned2:
		ns := s
		ns.m1Locks--
		ns.m1PC = smPinned
		add("M1:procUnpinFast_nested", ns)
	case smSTWParked:
		if !s.stwReq {
			ns := s
			ns.m1PC = smRun
			add("M1:gcSTWWake", ns)
		}
	}

	// --- Foreign C Thread F (mp.id < 0, mp.p == nil) ---
	switch s.fPC {
	case sfInit:
		if !s.stwReq {
			ns := s
			ns.fPC = sfNeedP
			add("F:enterCallback_procPinSlow", ns)
		}
	case sfNeedP:
		if mut == stwPinMutantForeignSkipsPAcquire {
			// Mutant: foreign C thread hashes onto pid=1 without acquiring rtRunningPMask.
			ns := s
			ns.fLocks++
			ns.fPinID = 1
			ns.fPC = sfPinned
			add("F:mutantBorrowBusyP1WithoutMask", ns)
		} else if !s.stwReq {
			if !s.p0Busy {
				ns := s
				ns.p0Busy = true
				ns.fP = 0
				ns.fLocks++
				ns.fPinID = 0
				ns.fPC = sfPinned
				add("F:rtAcquirePForForeignPin_P0", ns)
			} else if s.maxProcs > 1 && !s.p1Busy {
				ns := s
				ns.p1Busy = true
				ns.fP = 1
				ns.fLocks++
				ns.fPinID = 1
				ns.fPC = sfPinned
				add("F:rtAcquirePForForeignPin_P1", ns)
			}
		}
	case sfPinned:
		// Nested pin on foreign C thread (uses fast path since mp.p != nil; poolPinP preserves outer release).
		nsNested := s
		nsNested.fLocks++
		nsNested.fPC = sfPinned2
		add("F:procPinFast_nestedOnForeignP", nsNested)
		// Outermost unpin releases the acquired P.
		ns := s
		ns.fLocks--
		ns.fPinID = -1
		if ns.fP == 0 {
			ns.p0Busy = false
		} else if ns.fP == 1 {
			ns.p1Busy = false
		}
		ns.fP = -1
		if ns.stwReq {
			ns.fPC = sfSTWParked
		} else {
			ns.fPC = sfDone
		}
		add("F:procUnpinSlow_releaseP", ns)
	case sfPinned2:
		// Inner nested unpin keeps mp.p held (locks > poolPinP).
		ns := s
		ns.fLocks--
		ns.fPC = sfPinned
		add("F:procUnpinFast_nestedOnForeignP", ns)
	case sfSTWParked:
		if !s.stwReq {
			ns := s
			ns.fPC = sfDone
			add("F:gcSTWWake_done", ns)
		}
	}

	return out
}

func exploreSTWShrinkPinModel(mut stwPinMutant) (states int, violation string, deadlock bool) {
	init := stwPinState{
		maxProcs: 2,
		m1P:      1,
		fP:       -1,
		m1PinID:  -1,
		fPinID:   -1,
		p0Busy:   true,
		p1Busy:   true,
		m0Holds0: true,
	}
	visited := map[stwPinState]bool{init: true}
	queue := []stwPinState{init}
	revAdj := make(map[stwPinState][]stwPinState)
	var terminals []stwPinState

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if v := cur.checkSafety(); v != "" {
			return len(visited), v, false
		}
		if cur.isTerminal() {
			terminals = append(terminals, cur)
			continue
		}
		for _, e := range stwPinNextStates(cur, mut) {
			revAdj[e.next] = append(revAdj[e.next], cur)
			if !visited[e.next] {
				visited[e.next] = true
				queue = append(queue, e.next)
			}
		}
	}
	canFinish := make(map[stwPinState]bool, len(visited))
	rq := append([]stwPinState(nil), terminals...)
	for _, ts := range terminals {
		canFinish[ts] = true
	}
	for head := 0; head < len(rq); head++ {
		for _, p := range revAdj[rq[head]] {
			if !canFinish[p] {
				canFinish[p] = true
				rq = append(rq, p)
			}
		}
	}
	for _, st := range queue {
		if !canFinish[st] {
			return len(visited), "", true
		}
	}
	return len(visited), "", false
}

// TestFormalModel_STWShrinkZeroAtomicProcPin exhaustively verifies the
// STW-shrink + zero-atomic rtSyncProcPin/rtSyncProcUnpin + foreign C thread
// P-acquisition protocol and confirms all 4 negative mutants are caught.
func TestFormalModel_STWShrinkZeroAtomicProcPin(t *testing.T) {
	states, viol, dl := exploreSTWShrinkPinModel(stwPinMutantNone)
	if viol != "" || dl {
		t.Fatalf("reference STW-shrink procPin model failed (%d states): viol=%q deadlock=%v", states, viol, dl)
	}
	if states < 100 {
		t.Fatalf("state space unexpectedly small: %d", states)
	}
	t.Logf("STW-shrink zero-atomic procPin BFS model PASSED: %d reachable states, 0 violations, 0 deadlocks", states)

	for _, tc := range []struct {
		name      string
		mut       stwPinMutant
		wantMatch string
	}{
		{"Mutant1_ShrinkWithoutSTW", stwPinMutantShrinkWithoutSTW, "Invariant 2"},
		{"Mutant2_ForeignSkipsPAcquire", stwPinMutantForeignSkipsPAcquire, "Invariant 1"},
		{"Mutant3_STWBreaksPinLock", stwPinMutantSTWBreaksPinLock, "Invariant 2"},
		{"Mutant4_ShrinkSkipsDetachP", stwPinMutantShrinkSkipsDetachP, "Invariant 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms, mv, mdl := exploreSTWShrinkPinModel(tc.mut)
			if mv == "" && !mdl {
				t.Fatalf("mutant %s unexpectedly passed (%d states)", tc.name, ms)
			}
			if !strings.Contains(mv, tc.wantMatch) {
				t.Fatalf("mutant %s failed with %q (dl=%v), want match %q", tc.name, mv, mdl, tc.wantMatch)
			}
			t.Logf("mutant %s rejected cleanly (%d states): %s", tc.name, ms, mv)
		})
	}
}
