package overlay_test

import (
	"fmt"
	"maps"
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
	id    int
	label string
	insts []asmInst
	succs []int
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

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *instStats) addInst(in asmInst) {
	s.insts++
	s.barriers += boolInt(in.isBarrier)
	s.strongAtoms += boolInt(in.isStrongAtom)
	s.anyAtoms += boolInt(in.isAnyAtom)
	s.indirCalls += boolInt(in.isIndirCall && !in.isTLVThunk)
	s.osWakes += boolInt(in.isOSWake)
	s.osWaits += boolInt(in.isOSWait)
	s.popcountOps += boolInt(in.isPopcount)
	if in.isDirectCall {
		s.directCalls = append(s.directCalls, in.callee)
	}
	if in.isTailCall {
		s.tailCalls = append(s.tailCalls, in.callee)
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

type asmIndex struct {
	arch   asmArch
	lines  []string
	labels map[string]int
}

// newAsmIndex splits module assembly once and indexes top-level function label
// line offsets so repeated function lookups avoid O(asm size) rescans.
func newAsmIndex(asm string, arch asmArch) *asmIndex {
	lines := strings.Split(asm, "\n")
	idx := &asmIndex{arch: arch, lines: lines, labels: make(map[string]int, 256)}
	for i, line := range lines {
		tr := strings.TrimSpace(line)
		if tr == "" || tr[0] == '.' || tr[0] == ';' || tr[0] == '#' {
			continue
		}
		var lbl, after string
		if tr[0] == '"' {
			endQ := strings.IndexByte(tr[1:], '"')
			if endQ < 0 || endQ+2 >= len(tr) || tr[endQ+2] != ':' {
				continue
			}
			lbl, after = tr[:endQ+2], tr[endQ+3:]
		} else {
			colon := strings.IndexByte(tr, ':')
			if colon <= 0 || strings.ContainsAny(tr[:colon], " \t") {
				continue
			}
			lbl, after = tr[:colon], tr[colon+1:]
		}
		after = strings.TrimSpace(after)
		if after != "" && after[0] != ';' && after[0] != '#' {
			continue
		}
		if _, exists := idx.labels[lbl]; !exists {
			idx.labels[lbl] = i
		}
	}
	return idx
}

func parseAsmFunc(asm, sym string, arch asmArch) (*asmFunc, error) {
	return newAsmIndex(asm, arch).parseFunc(sym)
}

func (idx *asmIndex) parseFunc(sym string) (*asmFunc, error) {
	arch := idx.arch
	darwin := arch == asmArchARM64
	cmt := ";"
	if !darwin {
		cmt = "#"
	}
	want1, want2 := sym, `"`+sym+`"`
	if darwin {
		want1, want2 = "_"+sym, `"_`+sym+`"`
	}
	start, ok := idx.labels[want1]
	if !ok {
		start, ok = idx.labels[want2]
	}
	if !ok {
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
	synthSeq := 0

	for i := start + 1; i < len(idx.lines); i++ {
		tr := strings.TrimSpace(idx.lines[i])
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
					cur, pendingTLV = newBlock(bname), false
				}
			}
			continue
		}
		code := tr
		if cOff := strings.Index(code, cmt); cOff >= 0 {
			code = strings.TrimSpace(code[:cOff])
		}
		if code == "" || strings.HasPrefix(code, ".") {
			if strings.HasPrefix(code, ".LBB") && strings.HasSuffix(code, ":") {
				lbl := strings.TrimSuffix(code, ":")
				if len(fn.blocks[cur].insts) == 0 && fn.blocks[cur].label != "entry" && !strings.HasPrefix(fn.blocks[cur].label, ".LBB") {
					fn.blocks[cur].label, fn.byLabel[lbl] = lbl, cur
				} else {
					cur, pendingTLV = newBlock(lbl), false
				}
			}
			continue
		}
		if strings.HasSuffix(code, ":") {
			if lbl := strings.TrimSuffix(code, ":"); strings.HasPrefix(lbl, "LBB") || strings.HasPrefix(lbl, ".LBB") {
				cur, pendingTLV = newBlock(lbl), false
			}
			continue
		}
		// Start a synthetic fall-through block after a conditional branch so
		// every CFG block has a single branch exit.
		if prevs := fn.blocks[cur].insts; len(prevs) > 0 && prevs[len(prevs)-1].isCondBranch {
			synthSeq++
			cur, pendingTLV = newBlock(fmt.Sprintf("%%ft.%d", synthSeq)), false
		}
		fn.blocks[cur].insts = append(fn.blocks[cur].insts, classifyAsmInst(code, arch, &pendingTLV))
	}

	// Mark LJTI-tainted jump-table branches BEFORE wiring final CFG edges so
	// in.isJumpTable genuinely suppresses fall-through with no hidden reliance
	// on br/jmp* setting isRet.
	fn.markJumpTableBranches()
	succs := fn.computeBlockSuccs(false)
	for i := range fn.blocks {
		fn.blocks[i].succs = succs[i]
	}
	return fn, nil
}

func isRegIndirJump(in asmInst, arch asmArch) bool {
	return (arch == asmArchARM64 && in.op == "br") ||
		(arch == asmArchAMD64 && (in.op == "jmp" || in.op == "jmpq") && strings.HasPrefix(strings.TrimSpace(in.operands), "*"))
}

func (f *asmFunc) computeBlockSuccs(suppressRegIndirJump bool) [][]int {
	succs := make([][]int, len(f.blocks))
	for i := range f.blocks {
		fallsThrough := true
		addSucc := func(dst int) {
			if dst >= 0 && dst < len(f.blocks) && !slices.Contains(succs[i], dst) {
				succs[i] = append(succs[i], dst)
			}
		}
		for _, in := range f.blocks[i].insts {
			if in.branchTarget != "" {
				if dst, ok := f.byLabel[in.branchTarget]; ok {
					addSucc(dst)
				}
			}
			if in.isUncondBr || in.isRet || in.isTailCall || in.isJumpTable || (suppressRegIndirJump && isRegIndirJump(in, f.arch)) {
				fallsThrough = false
			}
		}
		if fallsThrough && i+1 < len(f.blocks) {
			addSucc(i + 1)
		}
	}
	return succs
}

func classifyAsmInst(code string, arch asmArch, pendingTLV *bool) asmInst {
	fields := strings.Fields(code)
	if len(fields) == 0 {
		return asmInst{raw: code}
	}
	in := asmInst{raw: code, op: fields[0]}
	if len(fields) > 1 {
		in.operands = strings.TrimSpace(code[len(fields[0]):])
	}
	if arch == asmArchARM64 {
		classifyARM64Inst(&in, fields, pendingTLV)
	} else {
		classifyAMD64Inst(&in, fields)
	}
	return in
}

func classifyARM64Inst(in *asmInst, fields []string, pendingTLV *bool) {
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
			in.isDirectCall, in.callee = true, normalizeAsmSym(fields[1])
		}
	case "blr":
		in.isIndirCall = true
		if *pendingTLV {
			in.isTLVThunk, *pendingTLV = true, false
		}
	case "br":
		in.isIndirCall, in.isRet = true, true
	case "b":
		if len(fields) >= 2 {
			if isLocalAsmLabel(fields[1]) {
				in.isUncondBr, in.branchTarget = true, fields[1]
			} else {
				in.isTailCall, in.callee = true, normalizeAsmSym(fields[1])
			}
		}
	case "cbz", "cbnz", "tbz", "tbnz":
		parts := strings.Split(in.operands, ",")
		in.isCondBranch, in.branchTarget = true, strings.TrimSpace(parts[len(parts)-1])
	default:
		if strings.HasPrefix(op, "b.") && len(fields) >= 2 {
			in.isCondBranch, in.branchTarget = true, fields[1]
		}
	}
	for _, pfx := range []string{"stlr", "stlur", "ldar", "ldaur", "cas", "ldadd", "swp", "ldclr", "ldset", "ldeor", "ldaxr", "stlxr", "ldxr", "stxr"} {
		if strings.HasPrefix(op, pfx) {
			in.isStrongAtom, in.isAnyAtom = true, true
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

func classifyAMD64Inst(in *asmInst, fields []string) {
	op := in.op
	if op == "lock" {
		in.isStrongAtom, in.isAnyAtom = true, true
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
		in.isOSWake, in.isOSWait = true, true
	case "xchg", "xchgb", "xchgw", "xchgl", "xchgq":
		if strings.Contains(in.operands, "(") {
			in.isStrongAtom, in.isAnyAtom = true, true
		}
	case "popcnt", "popcntw", "popcntl", "popcntq":
		in.isPopcount = true
	case "call", "callq":
		if len(fields) >= 2 {
			if strings.HasPrefix(fields[1], "*") {
				in.isIndirCall = true
			} else {
				in.isDirectCall, in.callee = true, normalizeAsmSym(fields[1])
			}
		}
	case "jmp", "jmpq":
		if len(fields) >= 2 {
			if strings.HasPrefix(fields[1], "*") {
				in.isIndirCall, in.isRet = true, true
			} else if isLocalAsmLabel(fields[1]) {
				in.isUncondBr, in.branchTarget = true, fields[1]
			} else {
				in.isTailCall, in.callee = true, normalizeAsmSym(fields[1])
			}
		}
	default:
		if strings.HasPrefix(op, "j") && len(fields) >= 2 && isLocalAsmLabel(fields[1]) {
			in.isCondBranch, in.branchTarget = true, fields[1]
		}
	}
	if strings.Contains(in.raw, "6148914691236517205") || strings.Contains(strings.ToLower(in.raw), "0x5555555555555555") {
		in.isPopcount = true
	}
	markOSWakeWait(in)
}

var (
	reARM64Reg = regexp.MustCompile(`\b[xw]([0-9]|[12][0-9]|30)\b`)
	reAMD64Reg = regexp.MustCompile(`%(r1[0-5]|r[89][dwb]?|[re]?[abcd]x|[re]?[sd]i|[re]?[sb]p|[abcd][lh])`)
)

func canonReg(tok string, arch asmArch) string {
	if arch == asmArchARM64 {
		if m := reARM64Reg.FindStringSubmatch(tok); m != nil {
			return "r" + m[1]
		}
		return ""
	}
	tok = strings.TrimPrefix(tok, "%")
	switch {
	case strings.HasPrefix(tok, "r1") || strings.HasPrefix(tok, "r8") || strings.HasPrefix(tok, "r9"):
		return strings.TrimRight(tok, "dwb")
	case len(tok) >= 2 && (tok[0] == 'r' || tok[0] == 'e'):
		return tok[1:]
	case len(tok) == 2 && (tok[1] == 'l' || tok[1] == 'h'):
		return tok[:1] + "x"
	}
	return tok
}

func anyTaintedReg(s string, arch asmArch, taint map[string]bool, skip string) bool {
	re := reAMD64Reg
	if arch == asmArchARM64 {
		re = reARM64Reg
	}
	for _, m := range re.FindAllString(s, -1) {
		if r := canonReg(m, arch); r != "" && r != skip && taint[r] {
			return true
		}
	}
	return false
}

func stepJTTaint(in asmInst, arch asmArch, taint map[string]bool) {
	if in.isDirectCall || in.isIndirCall || in.isCondBranch || in.isUncondBr || in.isRet {
		return
	}
	hasLJTI := strings.Contains(in.raw, "LJTI")
	if arch == asmArchARM64 {
		if strings.HasPrefix(in.op, "st") || in.op == "cmp" || in.op == "tst" {
			return
		}
		parts := strings.SplitN(in.operands, ",", 2)
		dst := canonReg(strings.TrimSpace(parts[0]), arch)
		if dst == "" {
			return
		}
		if hasLJTI || (len(parts) == 2 && anyTaintedReg(parts[1], arch, taint, "")) {
			taint[dst] = true
		} else {
			delete(taint, dst)
		}
		return
	}
	parts := strings.Split(in.operands, ",")
	last := strings.TrimSpace(parts[len(parts)-1])
	if strings.Contains(last, "(") {
		return
	}
	dst := canonReg(last, arch)
	if dst == "" {
		return
	}
	if hasLJTI || anyTaintedReg(in.operands, arch, taint, dst) {
		taint[dst] = true
	} else if strings.HasPrefix(in.op, "mov") || strings.HasPrefix(in.op, "lea") || strings.HasPrefix(in.op, "xor") {
		delete(taint, dst)
	}
}

func (f *asmFunc) markJumpTableBranches() {
	n := len(f.blocks)
	succs := f.computeBlockSuccs(true)
	inTaint := make([]map[string]bool, n)
	for i := range n {
		inTaint[i] = make(map[string]bool)
	}
	for changed := true; changed; {
		changed = false
		for i := range n {
			cur := maps.Clone(inTaint[i])
			for _, in := range f.blocks[i].insts {
				stepJTTaint(in, f.arch, cur)
			}
			for _, succ := range succs[i] {
				for r := range cur {
					if !inTaint[succ][r] {
						inTaint[succ][r], changed = true, true
					}
				}
			}
		}
	}
	for i := range n {
		cur := maps.Clone(inTaint[i])
		for k := range f.blocks[i].insts {
			in := &f.blocks[i].insts[k]
			if isRegIndirJump(*in, f.arch) && (strings.Contains(in.operands, "LJTI") || anyTaintedReg(in.operands, f.arch, cur, "")) {
				in.isJumpTable, in.isIndirCall, in.isRet = true, false, false
			}
			stepJTTaint(*in, f.arch, cur)
		}
	}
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

func (f *asmFunc) blockHasInst(id int, pred func(asmInst) bool) bool {
	return slices.ContainsFunc(f.blocks[id].insts, pred)
}
func (f *asmFunc) blockHasSym(id int, sym string) bool {
	return f.blockHasInst(id, func(in asmInst) bool { return strings.Contains(in.raw, sym) })
}
func (f *asmFunc) blockCalls(id int, callee string) bool { return f.blockHasAnyCall(id, callee) }
func (f *asmFunc) blockHasAnyCall(id int, names ...string) bool {
	return f.blockHasInst(id, func(in asmInst) bool { return (in.isDirectCall || in.isTailCall) && slices.Contains(names, in.callee) })
}
func (f *asmFunc) blockEndsWithRet(id int) bool {
	return f.blockHasInst(id, func(in asmInst) bool { return in.isRet && !in.isIndirCall })
}
func (f *asmFunc) blockHasNonTLVIndirCall(id int) bool {
	return f.blockHasInst(id, func(in asmInst) bool { return in.isIndirCall && !in.isTLVThunk })
}

// findZeroBranchFromSym locates the conditional branch consuming a load of sym
// and returns (branchBlock, zeroSuccessorBlock, true). Supports both direct
// polarity (cbz/tbz/je/jz -> taken target) and inverted polarity (cbnz/tbnz/
// jne/jnz -> CFG fall-through successor from blocks[i].succs).
func (f *asmFunc) findZeroBranchFromSym(sym string) (int, int, bool) {
	for i := range f.blocks {
		insts := f.blocks[i].insts
		symIdx := -1
		for k, in := range insts {
			if strings.Contains(in.raw, sym) {
				symIdx = k
			}
		}
		if symIdx < 0 {
			continue
		}
		// Advance past pure address materialization to the load/compare consuming sym.
		scanFrom := symIdx + 1
		if f.arch == asmArchARM64 && insts[symIdx].op == "adrp" && scanFrom < len(insts) && strings.HasPrefix(insts[scanFrom].op, "ldr") {
			scanFrom++
		} else if f.arch == asmArchAMD64 && strings.Contains(insts[symIdx].operands, "@GOTPCREL") && scanFrom < len(insts) &&
			(strings.HasPrefix(insts[scanFrom].op, "cmp") || strings.HasPrefix(insts[scanFrom].op, "mov") || strings.HasPrefix(insts[scanFrom].op, "test")) {
			scanFrom++
		}
		for _, in := range insts[scanFrom:] {
			if !in.isCondBranch || in.branchTarget == "" {
				continue
			}
			takenDst, hasTaken := f.byLabel[in.branchTarget]
			if !hasTaken {
				continue
			}
			isZeroBr := (f.arch == asmArchARM64 && (in.op == "cbz" || in.op == "tbz")) ||
				(f.arch == asmArchAMD64 && (in.op == "je" || in.op == "jz"))
			if isZeroBr {
				return i, takenDst, true
			}
			isNonZeroBr := (f.arch == asmArchARM64 && (in.op == "cbnz" || in.op == "tbnz")) ||
				(f.arch == asmArchAMD64 && (in.op == "jne" || in.op == "jnz"))
			if isNonZeroBr {
				for _, s := range f.blocks[i].succs {
					if s != takenDst {
						return i, s, true
					}
				}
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
	var queue []int
	for _, s := range seeds {
		if s >= 0 && s < len(f.blocks) && !seen[s] && (allow == nil || allow(s)) {
			seen[s] = true
			queue = append(queue, s)
		}
	}
	for head := 0; head < len(queue); head++ {
		for _, v := range f.blocks[queue[head]].succs {
			if !seen[v] && (allow == nil || allow(v)) {
				seen[v] = true
				queue = append(queue, v)
			}
		}
	}
	return queue
}

func (f *asmFunc) canReach(src, dst int, allow func(int) bool) bool {
	return slices.Contains(f.reachableSubgraph([]int{src}, allow), dst)
}

func (f *asmFunc) findLoopEntryOnPath(entryPath []int, target int) (int, bool) {
	if target < 0 || target >= len(f.blocks) {
		return -1, false
	}
	reach := f.reachableSubgraph(f.blocks[target].succs, nil)
	for _, b := range entryPath {
		if slices.Contains(reach, b) {
			return b, true
		}
	}
	return -1, false
}

func (f *asmFunc) hasCycleContaining(pred func(int) bool) bool {
	for i := range f.blocks {
		if pred(i) && slices.Contains(f.reachableSubgraph(f.blocks[i].succs, nil), i) {
			return true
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
		relaxedStores := 0
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op == lir.OpFence {
					t.Errorf("%s: LIR %s must emit 0 OpFence instructions", label, sym)
				}
				if sym == "runtime.rtStepG" && v.Op == lir.OpAtomicStore && lir.AtomicOrdering(v.AuxInt) == lir.OrderMonotonic {
					relaxedStores++
				}
			}
		}
		if sym == "runtime.rtStepG" && relaxedStores < 3 {
			t.Errorf("%s: LIR runtime.rtStepG has %d monotonic stores, want >= 3 (preemptRunSeq + preemptInStepG)", label, relaxedStores)
		}
		body := llvm.ExtractFuncIR(ir, sym)
		if body == "" {
			t.Fatalf("%s: missing LLVM IR body for %s", label, sym)
		}
		if reIRFuncFence.MatchString(body) {
			t.Errorf("%s: LLVM IR %s contains forbidden fence instruction", label, sym)
		}
		if sym == "runtime.gcAllocObject" {
			for _, bad := range []string{"atomicrmw", "cmpxchg", "store atomic", "load atomic", "runtime.gTLS"} {
				if strings.Contains(body, bad) {
					t.Errorf("%s: LLVM IR runtime.gcAllocObject contains forbidden %q", label, bad)
				}
			}
		}
	}
}
