package overlay_test

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
)

type asmArch uint8

const (
	asmArchARM64 asmArch = iota
	asmArchAMD64
)

func (a asmArch) String() string {
	if a == asmArchARM64 {
		return "arm64"
	}
	return "x86_64"
}

type asmInst struct {
	raw          string
	op           string
	operands     string
	isBarrier    bool
	isStrongAtom bool
	isAnyAtom    bool
	isDirectCall bool
	isTailCall   bool
	isIndirCall  bool
	isJumpTable  bool
	isTLVThunk   bool
	isRet        bool
	isCondBranch bool
	isUncondBr   bool
	isOSWake     bool
	isOSWait     bool
	isPopcount   bool
	callee       string
	branchTarget string
}

type asmBlock struct {
	id           int
	label        string
	isLoopHeader bool
	insts        []asmInst
	succs        []int
}

type asmFunc struct {
	name    string
	arch    asmArch
	blocks  []asmBlock
	byLabel map[string]int
}

type instStats struct {
	insts       int
	barriers    int
	strongAtoms int
	anyAtoms    int
	directCalls []string
	tailCalls   []string
	indirCalls  int
	osWakes     int
	osWaits     int
	popcountOps int
}

func (s *instStats) addInst(in asmInst) {
	s.insts++
	if in.isBarrier {
		s.barriers++
	}
	if in.isStrongAtom {
		s.strongAtoms++
	}
	if in.isAnyAtom {
		s.anyAtoms++
	}
	if in.isDirectCall {
		s.directCalls = append(s.directCalls, in.callee)
	}
	if in.isTailCall {
		s.tailCalls = append(s.tailCalls, in.callee)
	}
	if in.isIndirCall && !in.isTLVThunk {
		s.indirCalls++
	}
	if in.isOSWake {
		s.osWakes++
	}
	if in.isOSWait {
		s.osWaits++
	}
	if in.isPopcount {
		s.popcountOps++
	}
}

func (s *instStats) addBlock(blk asmBlock, stopAtIndir bool) {
	for _, in := range blk.insts {
		s.addInst(in)
		if stopAtIndir && in.isIndirCall && !in.isTLVThunk {
			return
		}
	}
}

func normalizeAsmSym(sym string) string {
	sym = strings.TrimSpace(sym)
	sym = strings.TrimSuffix(sym, "@PLT")
	sym = strings.Trim(sym, `"`)
	sym = strings.TrimPrefix(sym, "_")
	return sym
}

func isLocalAsmLabel(tok string) bool {
	return strings.HasPrefix(tok, "LBB") || strings.HasPrefix(tok, ".LBB") ||
		(strings.HasPrefix(tok, "L") && strings.Contains(tok, "_")) ||
		strings.HasPrefix(tok, ".L")
}

func parseAsmFunc(asm, sym string, arch asmArch) (*asmFunc, error) {
	darwin := arch == asmArchARM64
	cmt := ";"
	if !darwin {
		cmt = "#"
	}
	want1, want2 := sym+":", `"`+sym+`":`
	if darwin {
		want1, want2 = "_"+sym+":", `"_`+sym+`":`
	}
	lines := strings.Split(asm, "\n")
	start := -1
	for i, line := range lines {
		tr := strings.TrimSpace(line)
		if strings.HasPrefix(tr, want1) || strings.HasPrefix(tr, want2) {
			start = i
			break
		}
	}
	if start < 0 {
		return nil, fmt.Errorf("missing %s function %s in assembly", arch, sym)
	}

	fn := &asmFunc{name: sym, arch: arch, byLabel: make(map[string]int)}
	newBlock := func(label string) int {
		id := len(fn.blocks)
		fn.blocks = append(fn.blocks, asmBlock{id: id, label: label})
		fn.byLabel[label] = id
		return id
	}
	cur := newBlock("entry")
	pendingTLV := false
	inJumpTableBlk := false

	for i := start + 1; i < len(lines); i++ {
		tr := strings.TrimSpace(lines[i])
		if strings.HasPrefix(tr, cmt+" -- End function") || strings.HasPrefix(tr, ".cfi_endproc") {
			break
		}
		if i > start+1 && (strings.HasPrefix(tr, ".globl") || strings.HasPrefix(tr, ".type\t")) {
			break
		}
		if strings.HasPrefix(tr, cmt+" %bb.") {
			if fields := strings.Fields(tr); len(fields) >= 2 {
				bname := strings.TrimSuffix(fields[1], ":")
				if bname != "%bb.0" && len(fn.blocks[cur].insts) > 0 {
					cur = newBlock(bname)
					pendingTLV, inJumpTableBlk = false, false
				}
			}
			if strings.Contains(tr, "=>This Inner Loop Header:") || strings.Contains(tr, "=>This Loop Header:") {
				fn.blocks[cur].isLoopHeader = true
			}
			continue
		}
		code := tr
		if idx := strings.Index(code, cmt); idx >= 0 {
			code = strings.TrimSpace(code[:idx])
		}
		if code == "" || strings.HasPrefix(code, ".") {
			if strings.HasPrefix(code, ".LBB") && strings.HasSuffix(code, ":") {
				lbl := strings.TrimSuffix(code, ":")
				if len(fn.blocks[cur].insts) == 0 && fn.blocks[cur].label != "entry" && !strings.HasPrefix(fn.blocks[cur].label, ".LBB") {
					fn.blocks[cur].label = lbl
					fn.byLabel[lbl] = cur
				} else {
					cur = newBlock(lbl)
					pendingTLV, inJumpTableBlk = false, false
				}
			}
			if strings.Contains(tr, "=>This Inner Loop Header:") || strings.Contains(tr, "=>This Loop Header:") {
				fn.blocks[cur].isLoopHeader = true
			}
			continue
		}
		if strings.HasSuffix(code, ":") {
			lbl := strings.TrimSuffix(code, ":")
			if strings.HasPrefix(lbl, "LBB") || strings.HasPrefix(lbl, ".LBB") {
				cur = newBlock(lbl)
				pendingTLV, inJumpTableBlk = false, false
			}
			if strings.Contains(tr, "=>This Inner Loop Header:") || strings.Contains(tr, "=>This Loop Header:") {
				fn.blocks[cur].isLoopHeader = true
			}
			continue
		}
		if strings.Contains(code, "LJTI") {
			inJumpTableBlk = true
		}
		fn.blocks[cur].insts = append(fn.blocks[cur].insts, classifyAsmInst(code, arch, &pendingTLV, inJumpTableBlk))
	}

	for i := range fn.blocks {
		blk := &fn.blocks[i]
		fallsThrough := true
		addSucc := func(dst int) {
			if dst >= 0 && dst < len(fn.blocks) && !slices.Contains(blk.succs, dst) {
				blk.succs = append(blk.succs, dst)
			}
		}
		for _, in := range blk.insts {
			if in.branchTarget != "" {
				if dst, ok := fn.byLabel[in.branchTarget]; ok {
					addSucc(dst)
				}
			}
			if in.isUncondBr || in.isRet || in.isTailCall || in.isJumpTable {
				fallsThrough = false
			}
		}
		if fallsThrough && i+1 < len(fn.blocks) {
			addSucc(i + 1)
		}
	}
	return fn, nil
}

func classifyAsmInst(code string, arch asmArch, pendingTLV *bool, inJumpTableBlk bool) asmInst {
	fields := strings.Fields(code)
	if len(fields) == 0 {
		return asmInst{raw: code}
	}
	in := asmInst{raw: code, op: fields[0]}
	if len(fields) > 1 {
		in.operands = strings.TrimSpace(code[len(fields[0]):])
	}
	if arch == asmArchARM64 {
		classifyARM64Inst(&in, fields, pendingTLV, inJumpTableBlk)
	} else {
		classifyAMD64Inst(&in, fields, inJumpTableBlk)
	}
	return in
}

func classifyARM64Inst(in *asmInst, fields []string, pendingTLV *bool, inJumpTableBlk bool) {
	op := in.op
	if strings.Contains(in.operands, "@TLVPPAGE") {
		*pendingTLV = true
	}
	switch op {
	case "dmb", "dsb", "isb":
		in.isBarrier = true
	case "ret", "retaa", "retab":
		in.isRet = true
	case "bl":
		if len(fields) >= 2 {
			in.isDirectCall = true
			in.callee = normalizeAsmSym(fields[1])
		}
	case "blr":
		in.isIndirCall = true
		if *pendingTLV {
			in.isTLVThunk = true
			*pendingTLV = false
		}
	case "br":
		if inJumpTableBlk {
			in.isJumpTable = true
		} else {
			in.isIndirCall = true
			in.isRet = true
		}
	case "b":
		if len(fields) >= 2 {
			if isLocalAsmLabel(fields[1]) {
				in.isUncondBr = true
				in.branchTarget = fields[1]
			} else {
				in.isTailCall = true
				in.callee = normalizeAsmSym(fields[1])
			}
		}
	case "cbz", "cbnz", "tbz", "tbnz":
		in.isCondBranch = true
		parts := strings.Split(in.operands, ",")
		in.branchTarget = strings.TrimSpace(parts[len(parts)-1])
	default:
		if strings.HasPrefix(op, "b.") && len(fields) >= 2 {
			in.isCondBranch = true
			in.branchTarget = fields[1]
		}
	}
	for _, pfx := range []string{"stlr", "stlur", "ldar", "ldaur", "cas", "ldadd", "swp", "ldclr", "ldset", "ldeor", "ldaxr", "stlxr", "ldxr", "stxr"} {
		if strings.HasPrefix(op, pfx) {
			in.isStrongAtom = true
			in.isAnyAtom = true
			break
		}
	}
	if !in.isAnyAtom && (strings.HasPrefix(op, "ldapr") || strings.HasPrefix(op, "ldapur")) {
		in.isAnyAtom = true
	}
	if op == "cnt" || strings.HasPrefix(op, "cnt.") {
		in.isPopcount = true
	}
	markOSWakeWait(in)
}

func classifyAMD64Inst(in *asmInst, fields []string, inJumpTableBlk bool) {
	op := in.op
	if op == "lock" {
		in.isStrongAtom = true
		in.isAnyAtom = true
		if len(fields) >= 2 && (fields[1] == "orl" || fields[1] == "orq" || fields[1] == "addl" || fields[1] == "addq") &&
			strings.Contains(in.raw, "(%rsp)") {
			in.isBarrier = true
		}
		return
	}
	switch op {
	case "mfence", "sfence", "lfence":
		in.isBarrier = true
	case "ret", "retq":
		in.isRet = true
	case "syscall":
		in.isOSWake = true
		in.isOSWait = true
	case "xchg", "xchgb", "xchgw", "xchgl", "xchgq":
		if strings.Contains(in.operands, "(") {
			in.isStrongAtom = true
			in.isAnyAtom = true
		}
	case "popcnt", "popcntw", "popcntl", "popcntq":
		in.isPopcount = true
	case "call", "callq":
		if len(fields) >= 2 {
			if strings.HasPrefix(fields[1], "*") {
				in.isIndirCall = true
			} else {
				in.isDirectCall = true
				in.callee = normalizeAsmSym(fields[1])
			}
		}
	case "jmp", "jmpq":
		if len(fields) >= 2 {
			if strings.HasPrefix(fields[1], "*") {
				if inJumpTableBlk {
					in.isJumpTable = true
				} else {
					in.isIndirCall = true
					in.isRet = true
				}
			} else if isLocalAsmLabel(fields[1]) {
				in.isUncondBr = true
				in.branchTarget = fields[1]
			} else {
				in.isTailCall = true
				in.callee = normalizeAsmSym(fields[1])
			}
		}
	default:
		if strings.HasPrefix(op, "j") && len(fields) >= 2 && isLocalAsmLabel(fields[1]) {
			in.isCondBranch = true
			in.branchTarget = fields[1]
		}
	}
	if strings.Contains(in.raw, "6148914691236517205") || strings.Contains(strings.ToLower(in.raw), "0x5555555555555555") {
		in.isPopcount = true
	}
	markOSWakeWait(in)
}

func markOSWakeWait(in *asmInst) {
	if !in.isDirectCall && !in.isTailCall {
		return
	}
	switch in.callee {
	case "__ulock_wake", "runtime.osFutexWake", "kevent":
		in.isOSWake = true
	case "__ulock_wait", "runtime.osFutexWait":
		in.isOSWait = true
	}
}

func (f *asmFunc) wholeStats() instStats {
	var st instStats
	for _, blk := range f.blocks {
		st.addBlock(blk, false)
	}
	return st
}

func (f *asmFunc) blockHasSym(id int, sym string) bool {
	for _, in := range f.blocks[id].insts {
		if strings.Contains(in.raw, sym) {
			return true
		}
	}
	return false
}

func (f *asmFunc) blockCalls(id int, callee string) bool {
	for _, in := range f.blocks[id].insts {
		if (in.isDirectCall || in.isTailCall) && in.callee == callee {
			return true
		}
	}
	return false
}

func (f *asmFunc) blockHasAnyCall(id int, names ...string) bool {
	for _, in := range f.blocks[id].insts {
		if (in.isDirectCall || in.isTailCall) && slices.Contains(names, in.callee) {
			return true
		}
	}
	return false
}

func (f *asmFunc) blockEndsWithRet(id int) bool {
	for _, in := range f.blocks[id].insts {
		if in.isRet && !in.isIndirCall {
			return true
		}
	}
	return false
}

func (f *asmFunc) blockHasNonTLVIndirCall(id int) bool {
	for _, in := range f.blocks[id].insts {
		if in.isIndirCall && !in.isTLVThunk {
			return true
		}
	}
	return false
}

// findZeroBranchFromSym locates the conditional branch following a load/reference
// of sym and returns (branchBlock, zeroSuccessorBlock, true). Supports both
// direct polarity (cbz/tbz/je/jz -> taken target) and inverted polarity
// (cbnz/tbnz/jne/jnz -> fall-through successor).
func (f *asmFunc) findZeroBranchFromSym(sym string) (int, int, bool) {
	for i := range f.blocks {
		symIdx := -1
		for k, in := range f.blocks[i].insts {
			if strings.Contains(in.raw, sym) {
				symIdx = k
				break
			}
		}
		if symIdx < 0 {
			continue
		}
		for _, in := range f.blocks[i].insts[symIdx+1:] {
			if !in.isCondBranch || in.branchTarget == "" {
				continue
			}
			isZeroBr := (f.arch == asmArchARM64 && (in.op == "cbz" || in.op == "tbz")) ||
				(f.arch == asmArchAMD64 && (in.op == "je" || in.op == "jz"))
			if isZeroBr {
				if dst, ok := f.byLabel[in.branchTarget]; ok {
					return i, dst, true
				}
			}
			isNonZeroBr := (f.arch == asmArchARM64 && (in.op == "cbnz" || in.op == "tbnz")) ||
				(f.arch == asmArchAMD64 && (in.op == "jne" || in.op == "jnz"))
			if isNonZeroBr && i+1 < len(f.blocks) {
				return i, i + 1, true
			}
		}
	}
	return -1, -1, false
}

func (f *asmFunc) shortestPath(start int, goal func(int) bool, allow func(int) bool) ([]int, bool) {
	n := len(f.blocks)
	if start < 0 || start >= n || (allow != nil && !allow(start)) {
		return nil, false
	}
	const inf = int(1e9)
	dist, prev, done := make([]int, n), make([]int, n), make([]bool, n)
	for i := range n {
		dist[i], prev[i] = inf, -1
	}
	dist[start] = len(f.blocks[start].insts)
	for {
		u, best := -1, inf
		for i := range n {
			if !done[i] && dist[i] < best {
				best, u = dist[i], i
			}
		}
		if u < 0 {
			return nil, false
		}
		done[u] = true
		if goal(u) {
			var path []int
			for cur := u; cur >= 0; cur = prev[cur] {
				path = append(path, cur)
			}
			slices.Reverse(path)
			return path, true
		}
		for _, v := range f.blocks[u].succs {
			if done[v] || (allow != nil && !allow(v)) {
				continue
			}
			if nd := dist[u] + len(f.blocks[v].insts); nd < dist[v] {
				dist[v], prev[v] = nd, u
			}
		}
	}
}

func (f *asmFunc) statsForPath(path []int, stopLastAtIndir bool) instStats {
	var st instStats
	for i, id := range path {
		st.addBlock(f.blocks[id], stopLastAtIndir && i == len(path)-1)
	}
	return st
}

func (f *asmFunc) reachableSubgraph(seeds []int, allow func(int) bool) []int {
	seen := make([]bool, len(f.blocks))
	var out, queue []int
	for _, s := range seeds {
		if s >= 0 && s < len(f.blocks) && !seen[s] && (allow == nil || allow(s)) {
			seen[s] = true
			queue = append(queue, s)
		}
	}
	for head := 0; head < len(queue); head++ {
		u := queue[head]
		out = append(out, u)
		for _, v := range f.blocks[u].succs {
			if !seen[v] && (allow == nil || allow(v)) {
				seen[v] = true
				queue = append(queue, v)
			}
		}
	}
	return out
}

func (f *asmFunc) canReach(src, dst int, allow func(int) bool) bool {
	return slices.Contains(f.reachableSubgraph([]int{src}, allow), dst)
}

// findLoopEntryOnPath structurally identifies the loop header along entryPath
// containing target by finding the earliest block on entryPath that target can
// reach back to via a CFG cycle (independent of clang comment annotations).
func (f *asmFunc) findLoopEntryOnPath(entryPath []int, target int) (int, bool) {
	if target < 0 || target >= len(f.blocks) {
		return -1, false
	}
	reachFromTarget := make([]bool, len(f.blocks))
	queue := append([]int(nil), f.blocks[target].succs...)
	for head := 0; head < len(queue); head++ {
		u := queue[head]
		if reachFromTarget[u] {
			continue
		}
		reachFromTarget[u] = true
		queue = append(queue, f.blocks[u].succs...)
	}
	for _, b := range entryPath {
		if reachFromTarget[b] {
			return b, true
		}
	}
	return -1, false
}

func (f *asmFunc) hasCycleContaining(pred func(int) bool) bool {
	for i := range f.blocks {
		if !pred(i) {
			continue
		}
		seen := make([]bool, len(f.blocks))
		queue := append([]int(nil), f.blocks[i].succs...)
		for head := 0; head < len(queue); head++ {
			u := queue[head]
			if u == i {
				return true
			}
			if seen[u] {
				continue
			}
			seen[u] = true
			queue = append(queue, f.blocks[u].succs...)
		}
	}
	return false
}

var reIRFuncFence = regexp.MustCompile(`\bfence\b`)

func auditSchedHotPathsLIRAndIR(t *testing.T, label string, cgu *lir.CGU, ir string) {
	t.Helper()
	for _, sym := range []string{
		"runtime.rtStepG", "runtime.rtStepGResume",
		"runtime.pRunqPut", "runtime.pRunqGet",
		"runtime.rtFindRunnableFast", "runtime.gcAllocObject",
	} {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("%s: missing LIR func %s", label, sym)
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				if blk.Value(vi).Op == lir.OpFence {
					t.Errorf("%s: LIR %s must emit 0 OpFence instructions", label, sym)
				}
			}
		}
		body := llvm.ExtractFuncIR(ir, sym)
		if body == "" {
			t.Fatalf("%s: missing LLVM IR body for %s", label, sym)
		}
		if reIRFuncFence.MatchString(body) {
			t.Errorf("%s: LLVM IR %s contains forbidden fence instruction", label, sym)
		}
	}
	if stepFn := cgu.Func("runtime.rtStepG"); stepFn != nil {
		relaxedStores := 0
		for bi := range stepFn.NumBlocks() {
			blk := stepFn.BlockAt(bi)
			for vi := range blk.NumValues() {
				if v := blk.Value(vi); v.Op == lir.OpAtomicStore && lir.AtomicOrdering(v.AuxInt) == lir.OrderMonotonic {
					relaxedStores++
				}
			}
		}
		if relaxedStores < 3 {
			t.Errorf("%s: LIR runtime.rtStepG has %d monotonic stores, want >= 3 (preemptRunSeq + preemptInStepG)", label, relaxedStores)
		}
	}
	if body := llvm.ExtractFuncIR(ir, "runtime.gcAllocObject"); body != "" {
		for _, bad := range []string{"atomicrmw", "cmpxchg", "store atomic", "load atomic", "runtime.gTLS"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s: LLVM IR runtime.gcAllocObject contains forbidden %q", label, bad)
			}
		}
	}
}
