package overlay_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

const (
	rtPoolFastSlowFlagOff = 128 // offsetof(rtPoolFastLine, slowFlag)
	rtPoolFastMaxProcsOff = 132 // offsetof(rtPoolFastLine, maxProcs)
)

// isProcPinForbiddenRMWOp classifies hardware locked/RMW instructions.
// On ARM64, all LSE atomic RMWs (ldadd/ldclr/ldeor/ldset/ldsmax/ldsmin/ldumax/
// ldumin), store-only LSE aliases (stadd/stclr/steor/stset/stsmax/stsmin/
// stumax/stumin), CAS/SWP, and LL/SC exclusive ops are forbidden in
// rtSyncProcPin and rtSyncProcUnpin. On AMD64, all lock-prefixed instructions
// are forbidden, and memory xchg* is checked separately.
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

// lirSymAndOffset traces a pointer SSA value through OpFieldPtr/casts back to
// an OpSymAddr symbol and returns (sym, accumulatedByteOffset, ok).
func lirSymAndOffset(fn *lir.Func, id ssa.ValueID) (string, int64, bool) {
	cur := id
	var off int64
	for step := 0; step < 16 && cur != ssa.NoValue; step++ {
		v := fn.Value(cur)
		if v == nil {
			return "", 0, false
		}
		switch v.Op {
		case lir.OpSymAddr:
			return v.AuxSym, off, true
		case lir.OpFieldPtr:
			if v.NumArgs() == 0 {
				return "", 0, false
			}
			off += v.AuxInt
			cur = v.ArgID(0)
		case lir.OpBitCast, lir.OpIntToPtr, lir.OpPtrToInt:
			if v.NumArgs() == 0 {
				return "", 0, false
			}
			cur = v.ArgID(0)
		default:
			return "", 0, false
		}
	}
	return "", 0, false
}

func lirStripCasts(fn *lir.Func, id ssa.ValueID) *lir.Value {
	cur := id
	for step := 0; step < 8 && cur != ssa.NoValue; step++ {
		v := fn.Value(cur)
		if v == nil {
			return nil
		}
		switch v.Op {
		case lir.OpBitCast, lir.OpIntToPtr, lir.OpPtrToInt:
			if v.NumArgs() == 0 {
				return nil
			}
			cur = v.ArgID(0)
		default:
			return v
		}
	}
	return nil
}

// isTLSMPtr reports whether id is loaded from runtime.gTLS.m (either via
// OpSelectN(2, OpLoad(OpSymAddr("runtime.gTLS"))) or OpLoad(OpFieldPtr("m", runtime.gTLS))).
func isTLSMPtr(fn *lir.Func, id ssa.ValueID) bool {
	v := lirStripCasts(fn, id)
	if v == nil || v.NumArgs() == 0 {
		return false
	}
	if v.Op == lir.OpSelectN && v.AuxInt == 2 {
		ld := lirStripCasts(fn, v.ArgID(0))
		if ld == nil || ld.Op != lir.OpLoad || ld.NumArgs() == 0 {
			return false
		}
		sym, off, ok := lirSymAndOffset(fn, ld.ArgID(0))
		return ok && sym == "runtime.gTLS" && off == 0
	}
	if v.Op == lir.OpLoad {
		sym, off, ok := lirSymAndOffset(fn, v.ArgID(0))
		return ok && sym == "runtime.gTLS" && off > 0
	}
	return false
}

// isOwnerPoolPinnedPtr verifies ptrID is specifically &(*pState)(gTLS.m.p).poolPinned:
// OpFieldPtr("poolPinned", off>0) whose base comes from OpLoad(OpFieldPtr("p", gTLS.m)).
func isOwnerPoolPinnedPtr(fn *lir.Func, ptrID ssa.ValueID) bool {
	pinPtr := lirStripCasts(fn, ptrID)
	if pinPtr == nil || pinPtr.Op != lir.OpFieldPtr || pinPtr.AuxSym != "poolPinned" || pinPtr.AuxInt <= 0 || pinPtr.NumArgs() == 0 {
		return false
	}
	ppVal := lirStripCasts(fn, pinPtr.ArgID(0))
	if ppVal == nil || ppVal.Op != lir.OpLoad || ppVal.NumArgs() == 0 {
		return false
	}
	mpPField := lirStripCasts(fn, ppVal.ArgID(0))
	if mpPField == nil || mpPField.Op != lir.OpFieldPtr || mpPField.AuxSym != "p" || mpPField.AuxInt <= 0 || mpPField.NumArgs() == 0 {
		return false
	}
	return isTLSMPtr(fn, mpPField.ArgID(0))
}

// isNestedPinIncrement reports whether v stores an incremented poolPinDepth
// (mp.poolPinDepth = prev + 1) on the legitimate reentrant pin fast return.
func isNestedPinIncrement(fn *lir.Func, v *lir.Value) bool {
	if v.Op != lir.OpStore || v.NumArgs() < 2 {
		return false
	}
	val := lirStripCasts(fn, v.ArgID(1))
	if val == nil || val.Op != lir.OpIAdd || val.NumArgs() < 2 {
		return false
	}
	dst := lirStripCasts(fn, v.ArgID(0))
	if dst == nil || dst.Op != lir.OpFieldPtr || dst.AuxSym != "poolPinDepth" || dst.AuxInt <= 0 || dst.NumArgs() == 0 {
		return false
	}
	return isTLSMPtr(fn, dst.ArgID(0))
}

func auditProcPinLIR(t *testing.T, label string, cgu *lir.CGU, arch asmArch) {
	t.Helper()

	pinFn := cgu.Func("runtime.rtSyncProcPin")
	if pinFn == nil {
		t.Fatalf("[%s] missing LIR function runtime.rtSyncProcPin", label)
	}
	var sawSlowCall bool
	for bi := range pinFn.NumBlocks() {
		blk := pinFn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			switch v.Op {
			case lir.OpAtomicRMW, lir.OpAtomicCmpXchg:
				t.Errorf("[%s] runtime.rtSyncProcPin emitted forbidden atomic RMW/CAS op %v", label, v.Op)
			case lir.OpFence:
				t.Errorf("[%s] runtime.rtSyncProcPin emitted forbidden fence op", label)
			case lir.OpCall:
				if v.AuxSym == "runtime.rtSyncProcPinSlow" {
					sawSlowCall = true
				} else {
					t.Errorf("[%s] runtime.rtSyncProcPin calls unexpected %s", label, v.AuxSym)
				}
			case lir.OpSymAddr:
				if v.AuxSym == "runtime.syncPinDepth" {
					t.Errorf("[%s] runtime.rtSyncProcPin still references removed global runtime.syncPinDepth", label)
				}
			}
		}
	}
	if !sawSlowCall {
		t.Errorf("[%s] runtime.rtSyncProcPin missing out-of-line call to runtime.rtSyncProcPinSlow", label)
	}

	// Verify on EVERY CFG path reaching a non-slow BlockRet:
	//   - Nested reentrant returns increment mp.poolPinDepth (dkNested).
	//   - EVERY first-time owner return MUST complete the exact 3-step handshake
	//     in order:
	//       1. OrderSeqCst store to &(*pState)(gTLS.m.p).poolPinned (dkStoredP)
	//       2. OrderSeqCst load of runtime.rtPoolFast+128 (slowFlag) (dkLoadedSlow)
	//       3. OrderAcquire/OrderSeqCst load of runtime.rtPoolFast+132 (maxProcs) (dkMaxProcsOK)
	type dekkerState uint8
	const (
		dkInit       dekkerState = iota
		dkNested                 // legitimate nested mp.poolPinDepth++ return
		dkStoredP                // saw SeqCst store to &(*pState)(gTLS.m.p).poolPinned
		dkLoadedSlow             // subsequently saw SeqCst load of rtPoolFast.slowFlag (+128)
		dkMaxProcsOK             // subsequently saw Acquire/SeqCst load of rtPoolFast.maxProcs (+132)
	)
	type qItem struct {
		bid     ssa.BlockID
		pred    ssa.BlockID
		hasPred bool
		st      dekkerState
	}
	visited := make(map[qItem]bool, pinFn.NumBlocks()*2)
	startItem := qItem{bid: 0, st: dkInit}
	queue := []qItem{startItem}
	visited[startItem] = true
	verifiedOwnerReturn := false
	verifiedNestedReturn := false
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		blk := pinFn.Block(cur.bid)
		st := cur.st
		callsSlow := false
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			switch v.Op {
			case lir.OpCall:
				if v.AuxSym == "runtime.rtSyncProcPinSlow" {
					callsSlow = true
				}
			case lir.OpStore:
				if st == dkInit && isNestedPinIncrement(pinFn, v) {
					st = dkNested
				}
			case lir.OpAtomicStore:
				if lir.AtomicOrdering(v.AuxInt) == lir.OrderSeqCst && v.NumArgs() >= 2 {
					val := lirStripCasts(pinFn, v.ArgID(1))
					if !isOwnerPoolPinnedPtr(pinFn, v.ArgID(0)) {
						t.Errorf("[%s] runtime.rtSyncProcPin SeqCst store does not target &(*pState)(gTLS.m.p).poolPinned", label)
					} else if val == nil || val.Op != lir.OpConstInt || val.AuxInt != 1 {
						t.Errorf("[%s] runtime.rtSyncProcPin SeqCst store must publish constant 1, got %v", label, val)
					} else if st == dkInit {
						st = dkStoredP
					}
				}
			case lir.OpAtomicLoad:
				if v.NumArgs() == 0 {
					continue
				}
				sym, off, ok := lirSymAndOffset(pinFn, v.ArgID(0))
				if !ok || sym != "runtime.rtPoolFast" {
					continue
				}
				ord := lir.AtomicOrdering(v.AuxInt)
				switch off {
				case rtPoolFastSlowFlagOff:
					if ord != lir.OrderSeqCst {
						t.Errorf("[%s] runtime.rtSyncProcPin loads rtPoolFast.slowFlag with ordering %v, want OrderSeqCst (ARMv8.3-A RCsc Dekker)", label, ord)
					} else if st == dkInit {
						t.Errorf("[%s] runtime.rtSyncProcPin loads rtPoolFast.slowFlag before publishing pp.poolPinned", label)
					} else if st == dkStoredP {
						st = dkLoadedSlow
					}
				case rtPoolFastMaxProcsOff:
					if ord != lir.OrderAcquire && ord != lir.OrderSeqCst {
						t.Errorf("[%s] runtime.rtSyncProcPin loads rtPoolFast.maxProcs with ordering %v, want Acquire or SeqCst (must acquire rtMaxProcsVal on grow)", label, ord)
					} else if st == dkLoadedSlow {
						st = dkMaxProcsOK
					}
				default:
					t.Errorf("[%s] runtime.rtSyncProcPin atomic load at unexpected rtPoolFast offset %d", label, off)
				}
			}
		}
		if callsSlow {
			continue
		}
		if blk.Kind() == lir.BlockRet {
			switch st {
			case dkMaxProcsOK:
				verifiedOwnerReturn = true
			case dkNested:
				verifiedNestedReturn = true
			default:
				t.Errorf("[%s] runtime.rtSyncProcPin block %v returns without completing owner handshake (state=%d; expected dkMaxProcsOK or dkNested)", label, cur.bid, st)
			}
		}
		// Prune infeasible short-circuit && edges where a BlockIf's OpPhi
		// control evaluates to constant 0 (false) from cur.pred.
		skipSucc := -1
		if blk.Kind() == lir.BlockIf && blk.NumControls() > 0 && blk.NumSuccs() == 2 && cur.hasPred {
			if phi := pinFn.Value(blk.Control(0)); phi != nil && phi.Op == lir.OpPhi {
				for pi := range blk.NumPreds() {
					if blk.Pred(pi) == cur.pred && pi < phi.NumArgs() {
						if cv := pinFn.Value(phi.ArgID(pi)); cv != nil && cv.Op == lir.OpConstInt {
							if cv.AuxInt == 0 {
								skipSucc = 0
							} else {
								skipSucc = 1
							}
						}
						break
					}
				}
			}
		}
		for si := range blk.NumSuccs() {
			if si == skipSucc {
				continue
			}
			next := qItem{bid: blk.Succ(si), pred: cur.bid, hasPred: true, st: st}
			if !visited[next] {
				visited[next] = true
				queue = append(queue, next)
			}
		}
	}
	if !verifiedOwnerReturn || !verifiedNestedReturn {
		t.Errorf("[%s] runtime.rtSyncProcPin return-path audit incomplete: verifiedOwnerReturn=%v verifiedNestedReturn=%v",
			label, verifiedOwnerReturn, verifiedNestedReturn)
	}

	unpinFn := cgu.Func("runtime.rtSyncProcUnpin")
	if unpinFn == nil {
		t.Fatalf("[%s] missing LIR function runtime.rtSyncProcUnpin", label)
	}
	var sawUnpinSlowCall, sawReleaseStore bool
	for bi := range unpinFn.NumBlocks() {
		blk := unpinFn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			switch v.Op {
			case lir.OpAtomicRMW, lir.OpAtomicCmpXchg:
				t.Errorf("[%s] runtime.rtSyncProcUnpin emitted forbidden atomic RMW/CAS op %v", label, v.Op)
			case lir.OpFence:
				t.Errorf("[%s] runtime.rtSyncProcUnpin emitted forbidden fence op", label)
			case lir.OpAtomicStore:
				if lir.AtomicOrdering(v.AuxInt) == lir.OrderRelease && v.NumArgs() >= 2 {
					dst := lirStripCasts(unpinFn, v.ArgID(0))
					val := lirStripCasts(unpinFn, v.ArgID(1))
					if dst != nil && dst.Op == lir.OpFieldPtr && dst.AuxSym == "poolPinned" &&
						val != nil && val.Op == lir.OpConstInt && val.AuxInt == 0 {
						sawReleaseStore = true
					}
				}
			case lir.OpCall:
				if v.AuxSym == "runtime.rtSyncProcUnpinSlow" {
					sawUnpinSlowCall = true
				} else {
					t.Errorf("[%s] runtime.rtSyncProcUnpin calls unexpected %s", label, v.AuxSym)
				}
			case lir.OpSymAddr:
				if v.AuxSym == "runtime.syncPinDepth" {
					t.Errorf("[%s] runtime.rtSyncProcUnpin still references removed global runtime.syncPinDepth", label)
				}
			}
		}
	}
	if !sawUnpinSlowCall || !sawReleaseStore {
		t.Errorf("[%s] runtime.rtSyncProcUnpin LIR shape mismatch: sawUnpinSlowCall=%v sawReleaseStore=%v",
			label, sawUnpinSlowCall, sawReleaseStore)
	}
}

func auditProcPinAsm(fn *asmFunc) (fastInsts int, errs []string) {
	ws := fn.wholeStats()
	if ws.barriers != 0 {
		errs = append(errs, fmt.Sprintf("whole function has %d memory barrier(s), want 0", ws.barriers))
	}
	memXchgs := 0
	for i := range fn.blocks {
		for _, in := range fn.blocks[i].insts {
			if isProcPinForbiddenRMWOp(in, fn.arch) {
				errs = append(errs, fmt.Sprintf("block %d contains forbidden locked/RMW instruction %q", i, in.raw))
			}
			if fn.arch == asmArchAMD64 && isAMD64MemXchg(in) {
				memXchgs++
				if strings.Contains(in.operands, "%rip") {
					errs = append(errs, fmt.Sprintf("block %d contains RIP-relative global xchg %q (only per-P register-indirect SeqCst store allowed)", i, in.raw))
				}
			}
		}
	}
	if fn.arch == asmArchAMD64 && memXchgs > 1 {
		errs = append(errs, fmt.Sprintf("whole function has %d memory xchg instructions, want <= 1 (only per-P SeqCst store)", memXchgs))
	}
	for _, c := range append(ws.directCalls, ws.tailCalls...) {
		if c != "runtime.rtSyncProcPinSlow" {
			errs = append(errs, fmt.Sprintf("calls unexpected %s (only runtime.rtSyncProcPinSlow allowed)", c))
		}
	}

	fastBlk := -1
	for i := range fn.blocks {
		if fn.blockHasSym(i, "rtPoolFast") {
			fastBlk = i
			break
		}
	}
	if fastBlk < 0 {
		errs = append(errs, "missing rtPoolFast check block")
		return 0, errs
	}
	noSlow := func(id int) bool {
		return !fn.blockCalls(id, "runtime.rtSyncProcPinSlow")
	}
	p1, ok1 := fn.shortestPath(0, func(id int) bool { return id == fastBlk }, func(id int) bool {
		return noSlow(id) && (id == fastBlk || !fn.blockEndsWithRet(id))
	})
	p2, ok2 := fn.shortestPath(fastBlk, fn.blockEndsWithRet, noSlow)
	if !ok1 || !ok2 {
		errs = append(errs, "could not trace owner fast path through rtPoolFast to ret without calling rtSyncProcPinSlow")
		return 0, errs
	}
	full := append(append([]int(nil), p1...), p2[1:]...)
	st := fn.statsForPath(full, false)
	fastInsts = st.insts
	if st.barriers != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 || st.osWakes != 0 || st.osWaits != 0 {
		errs = append(errs, fmt.Sprintf("owner fast path has barriers=%d calls=%v tails=%v osWakes=%d osWaits=%d, want all 0",
			st.barriers, st.directCalls, st.tailCalls, st.osWakes, st.osWaits))
	}
	if fastInsts > 36 {
		errs = append(errs, fmt.Sprintf("owner fast path = %d insts, budget <= 36", fastInsts))
	}
	return fastInsts, errs
}

func auditProcUnpinAsm(fn *asmFunc) (fastInsts int, errs []string) {
	ws := fn.wholeStats()
	if ws.barriers != 0 {
		errs = append(errs, fmt.Sprintf("whole function has %d memory barrier(s), want 0", ws.barriers))
	}
	for i := range fn.blocks {
		for _, in := range fn.blocks[i].insts {
			if isProcPinForbiddenRMWOp(in, fn.arch) {
				errs = append(errs, fmt.Sprintf("block %d contains forbidden locked/RMW instruction %q", i, in.raw))
			}
			if fn.arch == asmArchAMD64 && isAMD64MemXchg(in) {
				errs = append(errs, fmt.Sprintf("block %d contains forbidden memory xchg %q (Release store on amd64 must be plain mov)", i, in.raw))
			}
		}
	}
	for _, c := range append(ws.directCalls, ws.tailCalls...) {
		if c != "runtime.rtSyncProcUnpinSlow" {
			errs = append(errs, fmt.Sprintf("calls unexpected %s (only runtime.rtSyncProcUnpinSlow allowed)", c))
		}
	}
	allPBlk := -1
	for i := range fn.blocks {
		if fn.blockHasSym(i, "rtAllP") {
			allPBlk = i
			break
		}
	}
	if allPBlk < 0 {
		errs = append(errs, "missing rtAllP owner-unpin block")
		return 0, errs
	}
	noSlow := func(id int) bool {
		return !fn.blockCalls(id, "runtime.rtSyncProcUnpinSlow")
	}
	p1, ok1 := fn.shortestPath(0, func(id int) bool { return id == allPBlk }, func(id int) bool {
		return noSlow(id) && (id == allPBlk || !fn.blockEndsWithRet(id))
	})
	p2, ok2 := fn.shortestPath(allPBlk, fn.blockEndsWithRet, noSlow)
	if !ok1 || !ok2 {
		errs = append(errs, "could not trace fast owner-unpin path to ret without calling rtSyncProcUnpinSlow")
		return 0, errs
	}
	full := append(append([]int(nil), p1...), p2[1:]...)
	st := fn.statsForPath(full, false)
	fastInsts = st.insts
	if st.barriers != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 {
		errs = append(errs, fmt.Sprintf("fast owner-unpin path has barriers=%d calls=%v tails=%v, want all 0",
			st.barriers, st.directCalls, st.tailCalls))
	}
	if fastInsts > 30 {
		errs = append(errs, fmt.Sprintf("fast owner-unpin path = %d insts, budget <= 30", fastInsts))
	}
	return fastInsts, errs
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

// TestProcPinLockFreeHotPathAudit locks down that rtSyncProcPin and
// rtSyncProcUnpin have zero global RMW contention (no syncPinDepth, no
// ARM64 LSE/LLSC RMWs or AMD64 lock-* ops, at most one register-indirect per-P
// xchg on amd64 pin and zero on unpin), enforce the exact 3-step handshake
// (SeqCst store(pp.poolPinned) -> SeqCst load(rtPoolFast.slowFlag) ->
// Acquire/SeqCst load(rtPoolFast.maxProcs)) on every first-time owner return,
// and keep slow paths out of line on darwin/arm64 and linux/amd64.
func TestProcPinLockFreeHotPathAudit(t *testing.T) {
	// Source-level check: syncPinDepth must be completely removed.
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
		if strings.Contains(string(sf.Src), "syncPinDepth") {
			t.Errorf("%s still references removed global syncPinDepth", sf.Name)
		}
	}

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()

	for _, tc := range []struct {
		goos, goarch string
		triple       string
		arch         asmArch
	}{
		{"darwin", "arm64", "arm64-apple-macosx", asmArchARM64},
		{"linux", "amd64", "x86_64-unknown-linux-gnu", asmArchAMD64},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec := resolveSpec(t, tc.goos, tc.goarch)
			cgu := compileRuntimeOverlayCGU(t, spec)
			auditProcPinLIR(t, tc.triple, cgu, tc.arch)

			out, cerr := be.CompileCGU(cgu, backend.Options{
				Target: spec, OptLevel: backend.OptO2, EmitIR: true,
			})
			if cerr != nil {
				t.Fatalf("CompileCGU(%s): %v", tc.triple, cerr)
			}
			if !be.SupportsIR21Clang() {
				t.Skipf("skipping -O2 asm audit for %s (requires non-Apple LLVM >= 21)", tc.triple)
			}
			ctx, cancel := clangAsmTimeoutContext(t)
			defer cancel()
			asm, asmErr, err := be.CompileIRToAsm(ctx, out.IR, backend.Options{Target: spec, OptLevel: backend.OptO2})
			if err != nil {
				if strings.Contains(asmErr, "unable to create target") || strings.Contains(asmErr, "unknown target") {
					t.Skipf("clang lacks cross-target %s: %s", tc.triple, strings.TrimSpace(asmErr))
				}
				t.Fatalf("clang -O2 -S (%s) failed: %v\n%s", tc.triple, err, asmErr)
			}

			asmIdx := newAsmIndex(asm, tc.arch)
			pinFn, perr := asmIdx.parseFunc("runtime.rtSyncProcPin")
			if perr != nil {
				t.Fatalf("%s: %v", tc.triple, perr)
			}
			pinN, errs := auditProcPinAsm(pinFn)
			for _, e := range errs {
				t.Errorf("[%s] runtime.rtSyncProcPin: %s", tc.triple, e)
			}

			unpinFn, uerr := asmIdx.parseFunc("runtime.rtSyncProcUnpin")
			if uerr != nil {
				t.Fatalf("%s: %v", tc.triple, uerr)
			}
			unpinN, uerrs := auditProcUnpinAsm(unpinFn)
			for _, e := range uerrs {
				t.Errorf("[%s] runtime.rtSyncProcUnpin: %s", tc.triple, e)
			}

			t.Logf("[%s] lock-free procPin inst counts: rtSyncProcPin(fast=%d) rtSyncProcUnpin(fast=%d)",
				tc.triple, pinN, unpinN)
		})
	}
}
