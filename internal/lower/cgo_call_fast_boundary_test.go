package lower_test

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func countFieldSym(fn *lir.Func, sym string) int {
	n := 0
	for bi := range fn.NumBlocks() {
		blk := fn.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpFieldPtr && v.AuxSym == sym {
				n++
			}
		}
	}
	return n
}

func countSingleThreadFences(fn *lir.Func) int {
	n := 0
	for bi := range fn.NumBlocks() {
		blk := fn.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpFence && (v.Flags&lir.FlagSingleThread) != 0 {
				n++
			}
		}
	}
	return n
}

func countAtomicOpOrder(fn *lir.Func, op lir.Op, ord int64) int {
	n := 0
	for bi := range fn.NumBlocks() {
		blk := fn.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == op && (v.AuxInt&0xFF) == ord {
				n++
			}
		}
	}
	return n
}

// TestCCallSingleGoroutineStaticElision verifies closed-world IPA static
// elision of m.cState enter/exit barriers when !UsesGoSpawn && !HasCCallback &&
// !PluginHostOpenWorld && !IsSharedStdPkg, and verifies that enabling any
// concurrency, callback, plugin, shared-stdlib, runtime-pkg, or explicit
// disable condition restores full m.cState isolation.
func TestCCallSingleGoroutineStaticElision(t *testing.T) {
	baseSrc := `package main

import "unsafe"

//llgo:link extWork C.ext_work
func extWork(x int32) int32 { return 0 }

//llgo:link extWorkPtr C.ext_work_ptr
func extWorkPtr(p unsafe.Pointer) int32 { return 0 }

var sink int32

func cleanup(v int32) { sink += v }

func CallWork(x int32) int32 {
	return extWork(x)
}

func CallWorkPtr(p *int32) int32 {
	return extWorkPtr(unsafe.Pointer(p))
}

func CallWorkWithDefer(x int32) int32 {
	defer cleanup(x)
	return extWork(x)
}

func CallFuncVal() func(int32) int32 {
	return extWork
}

func main() {
	v := int32(7)
	sink = CallWork(v) + CallWorkPtr(&v) + CallWorkWithDefer(v) + CallFuncVal()(v)
}
`

	goSpawnSrc := strings.Replace(baseSrc, "func main() {", `func main() {
	go func() { sink++ }()
`, 1)

	callbackSrc := strings.Replace(baseSrc, "func main() {", `//export GoExportedCB
func GoExportedCB(x int32) int32 { return x + 1 }

func main() {
`, 1)

	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	assertElided := func(t *testing.T, cgu *lir.CGU) {
		t.Helper()
		fn := cgu.Func("main.CallWork")
		if fn == nil {
			t.Fatal("missing main.CallWork")
		}
		if got := countCallSym(fn, "ext_work"); got != 1 {
			t.Fatalf("CallWork: expected 1 call to ext_work, got %d", got)
		}
		if got := countOp(fn, lir.OpAtomicStore); got != 0 {
			t.Fatalf("CallWork: expected 0 OpAtomicStore, got %d", got)
		}
		if got := countOp(fn, lir.OpAtomicCmpXchg); got != 0 {
			t.Fatalf("CallWork: expected 0 OpAtomicCmpXchg, got %d", got)
		}
		if got := countOp(fn, lir.OpAtomicLoad); got != 0 {
			t.Fatalf("CallWork: expected 0 OpAtomicLoad, got %d", got)
		}
		if got := countCallSym(fn, "runtime.exitsyscall"); got != 0 {
			t.Fatalf("CallWork: expected 0 runtime.exitsyscall calls, got %d", got)
		}
		if got := countFieldSym(fn, "m.cState"); got != 0 {
			t.Fatalf("CallWork: expected 0 m.cState field refs, got %d", got)
		}
		if got := countBlockKind(fn, lir.BlockInvoke); got != 0 {
			t.Fatalf("CallWork (no defer): expected 0 BlockInvoke, got %d", got)
		}

		// With defer in !HasCCallback single-goroutine build: 0 m.cState/exitsyscall
		// AND 0 BlockInvoke/OpLandingPad (Tier-3 boundary emitted only when callbacks
		// or open-world plugins exist).
		fnDef := cgu.Func("main.CallWorkWithDefer")
		if fnDef == nil {
			t.Fatal("missing main.CallWorkWithDefer")
		}
		if got := countOp(fnDef, lir.OpAtomicStore) + countOp(fnDef, lir.OpAtomicCmpXchg); got != 0 {
			t.Fatalf("CallWorkWithDefer: expected 0 cState atomics, got %d", got)
		}
		if got := countCallSym(fnDef, "runtime.exitsyscall"); got != 0 {
			t.Fatalf("CallWorkWithDefer: expected 0 exitsyscall calls, got %d", got)
		}
		if got := countBlockKind(fnDef, lir.BlockInvoke); got != 0 {
			t.Fatalf("CallWorkWithDefer (!HasCCallback): expected 0 BlockInvoke, got %d", got)
		}

		// Native C funcval wrapper ($gowrap): also elides m.cState atomics.
		wFn := cgu.Func("ext_work$gowrap")
		if wFn == nil {
			t.Fatal("missing ext_work$gowrap")
		}
		if got := countOp(wFn, lir.OpAtomicStore) + countOp(wFn, lir.OpAtomicCmpXchg); got != 0 {
			t.Fatalf("ext_work$gowrap: expected 0 cState atomics, got %d", got)
		}
		if got := countCallSym(wFn, "runtime.exitsyscall"); got != 0 {
			t.Fatalf("ext_work$gowrap: expected 0 exitsyscall calls, got %d", got)
		}
	}

	assertProtected := func(t *testing.T, cgu *lir.CGU, pkgPrefix string) {
		t.Helper()
		fn := cgu.Func(pkgPrefix + ".CallWork")
		if fn == nil {
			t.Fatalf("missing %s.CallWork", pkgPrefix)
		}
		if got := countFieldSym(fn, "m.cState"); got == 0 {
			t.Fatalf("%s.CallWork: expected m.cState barrier to be restored", pkgPrefix)
		}
		if got := countOp(fn, lir.OpAtomicStore); got == 0 {
			t.Fatalf("%s.CallWork: expected OpAtomicStore enter barrier", pkgPrefix)
		}
		if got := countCallSym(fn, "runtime.exitsyscall"); got == 0 {
			t.Fatalf("%s.CallWork: expected runtime.exitsyscall slow path", pkgPrefix)
		}
		wFn := cgu.Func("ext_work$gowrap")
		if wFn == nil {
			t.Fatal("missing ext_work$gowrap")
		}
		if got := countFieldSym(wFn, "m.cState"); got == 0 || countCallSym(wFn, "runtime.exitsyscall") == 0 {
			t.Fatalf("ext_work$gowrap: expected m.cState and exitsyscall to be restored")
		}
	}

	t.Run("single_goroutine_elided", func(t *testing.T) {
		pkg := buildGoIRFromSource(t, "main", baseSrc, spec, directive.ScopeUser)
		facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{
			EntryID:           "main",
			EnableLoopPreempt: true,
		})
		if (facts.ProgramCaps().RuntimeInitFlags & goir.UsesGoSpawn) != 0 {
			t.Fatal("unexpected UsesGoSpawn in single-goroutine program")
		}
		cgu, err := lower.Run(pkg, facts, lower.Options{
			Target: spec,
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		assertElided(t, cgu)

		ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2, EmitIR: true})
		if err != nil {
			t.Fatalf("llvm.EmitIR: %v", err)
		}
		callWorkIR := extractIRFunc(ir, `"main.CallWork"`)
		if callWorkIR == "" {
			t.Fatalf("missing main.CallWork in LLVM IR")
		}
		for _, bad := range []string{"cmpxchg", "store atomic", "load atomic", "runtime.exitsyscall"} {
			if strings.Contains(callWorkIR, bad) {
				t.Fatalf("elided main.CallWork IR unexpectedly contains %q:\n%s", bad, callWorkIR)
			}
		}
	})

	t.Run("go_spawn_restores_barriers", func(t *testing.T) {
		pkg := buildGoIRFromSource(t, "main", goSpawnSrc, spec, directive.ScopeUser)
		facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{
			EntryID:           "main",
			EnableLoopPreempt: true,
		})
		if (facts.ProgramCaps().RuntimeInitFlags & goir.UsesGoSpawn) == 0 {
			t.Fatal("expected UsesGoSpawn to be set when `go` statement is reachable")
		}
		cgu, err := lower.Run(pkg, facts, lower.Options{
			Target: spec,
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		assertProtected(t, cgu, "main")
	})

	t.Run("c_callback_restores_barriers", func(t *testing.T) {
		pkg := buildGoIRFromSource(t, "main", callbackSrc, spec, directive.ScopeUser)
		facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{
			EntryID:           "main",
			EnableLoopPreempt: true,
		})
		if !facts.HasCCallback() {
			t.Fatal("expected HasCCallback() == true")
		}
		cgu, err := lower.Run(pkg, facts, lower.Options{
			Target: spec,
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		assertProtected(t, cgu, "main")
	})

	t.Run("plugin_open_world_restores_barriers", func(t *testing.T) {
		pkg := buildGoIRFromSource(t, "main", baseSrc, spec, directive.ScopeUser)
		facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{
			EntryID:             "main",
			EnableLoopPreempt:   true,
			PluginHostOpenWorld: true,
		})
		cgu, err := lower.Run(pkg, facts, lower.Options{
			Target: spec,
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		assertProtected(t, cgu, "main")
	})

	t.Run("shared_std_pkg_restores_barriers", func(t *testing.T) {
		pkg := buildGoIRFromSource(t, "main", baseSrc, spec, directive.ScopeUser)
		facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{
			EntryID:           "main",
			EnableLoopPreempt: true,
			KeepAllSafeStd:    []string{"main"},
		})
		if !facts.IsSharedStdPkg("main") {
			t.Fatal("expected IsSharedStdPkg(main) == true")
		}
		cgu, err := lower.Run(pkg, facts, lower.Options{
			Target: spec,
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		assertProtected(t, cgu, "main")
	})

	t.Run("disabled_option_restores_barriers", func(t *testing.T) {
		pkg := buildGoIRFromSource(t, "main", baseSrc, spec, directive.ScopeUser)
		facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{
			EntryID:           "main",
			EnableLoopPreempt: true,
		})
		cgu, err := lower.Run(pkg, facts, lower.Options{
			Target:                          spec,
			GCCaps:                          gc.ProfilePrecise.Caps(),
			DisableSingleThreadCCallElision: true,
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		assertProtected(t, cgu, "main")
	})

	t.Run("runtime_pkg_never_elides", func(t *testing.T) {
		rtSrc := strings.Replace(baseSrc, "package main", "package runtime", 1)
		pkg := buildGoIRFromSource(t, "runtime", rtSrc, spec, directive.ScopeRuntime)
		facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{
			EntryID:           "runtime",
			EnableLoopPreempt: true,
		})
		cgu, err := lower.Run(pkg, facts, lower.Options{
			Target: spec,
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		assertProtected(t, cgu, "runtime")
	})
}

func extractIRFunc(ir, quotedName string) string {
	idx := strings.Index(ir, "define ")
	for idx >= 0 {
		nl := strings.IndexByte(ir[idx:], '\n')
		if nl < 0 {
			break
		}
		header := ir[idx : idx+nl]
		if strings.Contains(header, "@"+quotedName+"(") {
			end := strings.Index(ir[idx:], "\n}\n")
			if end < 0 {
				return ir[idx:]
			}
			return ir[idx : idx+end+3]
		}
		next := strings.Index(ir[idx+nl:], "\ndefine ")
		if next < 0 {
			break
		}
		idx += nl + next + 1
	}
	return ""
}

// asmBlock represents one labeled basic block in clang -S output for a function.
type asmBlock struct {
	label string
	insts []string
}

func extractAsmFuncBlocks(asm, fnSubstr, goarch string) []asmBlock {
	lines := strings.Split(asm, "\n")
	inFn := false
	var blocks []asmBlock
	cur := asmBlock{label: "<entry>"}
	for _, raw := range lines {
		line := raw
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		if goarch != "arm64" {
			if i := strings.Index(line, "#"); i >= 0 {
				line = line[:i]
			}
		}
		if i := strings.Index(line, ";"); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !inFn {
			if strings.HasSuffix(line, ":") && strings.Contains(line, fnSubstr) && !strings.HasPrefix(line, ".") && !strings.HasPrefix(line, "L") {
				inFn = true
				cur = asmBlock{label: strings.TrimSuffix(line, ":")}
			}
			continue
		}
		if strings.HasPrefix(line, ".cfi_") || strings.HasPrefix(line, ".seh_") || strings.HasPrefix(line, ".p2align") || strings.HasPrefix(line, ".loc") {
			continue
		}
		if strings.HasPrefix(line, ".Lfunc_end") || strings.HasPrefix(line, "Lfunc_end") || strings.HasPrefix(line, ".size") || strings.HasPrefix(line, ".section") || strings.HasPrefix(line, ".text") {
			break
		}
		// New global function label terminates current function.
		if strings.HasSuffix(line, ":") && !strings.HasPrefix(line, ".") && !strings.HasPrefix(line, "LBB") && !strings.HasPrefix(line, "Ltmp") && !strings.HasPrefix(line, "Lfunc_") {
			break
		}
		if strings.HasSuffix(line, ":") {
			lbl := strings.TrimSuffix(line, ":")
			if strings.HasPrefix(lbl, ".Ltmp") || strings.HasPrefix(lbl, "Ltmp") || strings.HasPrefix(lbl, ".Lfunc_begin") || strings.HasPrefix(lbl, "Lfunc_begin") {
				continue
			}
			blocks = append(blocks, cur)
			cur = asmBlock{label: lbl}
			continue
		}
		cur.insts = append(cur.insts, line)
	}
	if inFn && (len(cur.insts) > 0 || len(blocks) == 0) {
		blocks = append(blocks, cur)
	}
	return blocks
}

func isAtomicOrBarrierAsm(inst, goarch string) bool {
	lo := strings.ToLower(inst)
	switch goarch {
	case "amd64", "386":
		return strings.Contains(lo, "lock ") ||
			strings.HasPrefix(lo, "lock\t") ||
			strings.HasPrefix(lo, "xchg") ||
			strings.Contains(lo, "cmpxchg") ||
			strings.HasPrefix(lo, "mfence")
	case "arm64":
		fields := strings.Fields(lo)
		if len(fields) == 0 {
			return false
		}
		op := fields[0]
		return strings.HasPrefix(op, "cas") ||
			strings.HasPrefix(op, "stlr") ||
			strings.HasPrefix(op, "ldar") ||
			strings.HasPrefix(op, "ldaxr") ||
			strings.HasPrefix(op, "stlxr") ||
			strings.HasPrefix(op, "swp") ||
			strings.HasPrefix(op, "ldadd") ||
			op == "dmb" || op == "dsb"
	}
	return false
}

// hasAtomicFreeCallToRetPath performs a CFG reachability search over clang -O2
// assembly basic blocks to prove whether there exists a path from entry
// through the C call to ret executing ZERO hardware atomics/barriers and ZERO
// runtime.exitsyscall calls.
func hasAtomicFreeCallToRetPath(blocks []asmBlock, goarch, callSym string) (bool, int) {
	labelIdx := make(map[string]int, len(blocks))
	for i, b := range blocks {
		labelIdx[b.label] = i
	}
	isCallTo := func(inst, sym string) bool {
		lo := strings.ToLower(inst)
		return (strings.HasPrefix(lo, "call") || strings.HasPrefix(lo, "bl ") || strings.HasPrefix(lo, "bl\t")) &&
			strings.Contains(inst, sym)
	}
	isRet := func(inst string) bool {
		fields := strings.Fields(strings.ToLower(inst))
		return len(fields) > 0 && (fields[0] == "ret" || fields[0] == "retq" || fields[0] == "retl")
	}
	isUncondJump := func(inst string) (string, bool) {
		fields := strings.Fields(inst)
		if len(fields) < 2 {
			return "", false
		}
		op := strings.ToLower(fields[0])
		if op == "jmp" || op == "jmpq" || op == "b" {
			return strings.TrimPrefix(fields[1], "*"), true
		}
		return "", false
	}
	condJumpTarget := func(inst string) (string, bool) {
		fields := strings.Fields(inst)
		if len(fields) < 2 {
			return "", false
		}
		op := strings.ToLower(fields[0])
		if strings.HasPrefix(op, "j") && op != "jmp" && op != "jmpq" {
			return fields[1], true
		}
		if strings.HasPrefix(op, "b.") || op == "cbz" || op == "cbnz" || op == "tbz" || op == "tbnz" {
			return fields[len(fields)-1], true
		}
		return "", false
	}

	// Build adjacency list per block and classify block properties.
	succs := make([][]int, len(blocks))
	hasAtomic := make([]bool, len(blocks))
	hasTargetCall := make([]bool, len(blocks))
	hasExitSys := make([]bool, len(blocks))
	hasRet := make([]bool, len(blocks))
	for i, b := range blocks {
		fallsThrough := true
		for _, inst := range b.insts {
			if isAtomicOrBarrierAsm(inst, goarch) {
				hasAtomic[i] = true
			}
			if isCallTo(inst, callSym) {
				hasTargetCall[i] = true
			}
			if strings.Contains(inst, "exitsyscall") {
				hasExitSys[i] = true
			}
			if isRet(inst) {
				hasRet[i] = true
				fallsThrough = false
			}
			if tgt, ok := isUncondJump(inst); ok {
				if dst, exists := labelIdx[tgt]; exists {
					succs[i] = append(succs[i], dst)
				}
				fallsThrough = false
			} else if tgt, ok := condJumpTarget(inst); ok {
				if dst, exists := labelIdx[tgt]; exists {
					succs[i] = append(succs[i], dst)
				}
			}
		}
		if fallsThrough && i+1 < len(blocks) {
			succs[i] = append(succs[i], i+1)
		}
	}

	type node struct {
		blk       int
		sawCall   bool
		instCount int
	}
	visited := make(map[[2]int]bool)
	if len(blocks) == 0 || hasAtomic[0] || hasExitSys[0] {
		return false, 0
	}
	queue := []node{{blk: 0, sawCall: hasTargetCall[0], instCount: len(blocks[0].insts)}}
	visited[[2]int{0, boolToInt(hasTargetCall[0])}] = true
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.sawCall && hasRet[cur.blk] {
			return true, cur.instCount
		}
		for _, nxt := range succs[cur.blk] {
			if hasAtomic[nxt] || hasExitSys[nxt] {
				continue
			}
			sc := cur.sawCall || hasTargetCall[nxt]
			key := [2]int{nxt, boolToInt(sc)}
			if !visited[key] {
				visited[key] = true
				queue = append(queue, node{blk: nxt, sawCall: sc, instCount: cur.instCount + len(blocks[nxt].insts)})
			}
		}
	}
	return false, 0
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// TestCCallAsymmetricBarrierFastPathIRAndASM verifies at LIR, LLVM IR, and
// clang -O2 target assembly levels that:
//  1. 64-bit Linux (amd64, arm64) and Windows (amd64) blocking C calls emit
//     the asymmetric barrier fast path (single-thread compiler fences +
//     monotonic m.cState store/m.cSlow load, 0 lock cmpxchg / xchg / casal /
//     stlr / ldar on the fast path) plus a cold SeqCst fallback.
//  2. Targets without asymmetric OS barriers (darwin/arm64, linux/386) keep
//     the SeqCst AtomicStore + AtomicCmpXchg protocol.
func TestCCallAsymmetricBarrierFastPathIRAndASM(t *testing.T) {
	src := `package main

//llgo:link extWork C.ext_work
func extWork(x int32) int32 { return 0 }

var sink int32

func CallWork(x int32) int32 {
	return extWork(x)
}

func main() {
	go func() { sink++ }()
	sink = CallWork(42)
}
`
	clangPath, _ := exec.LookPath("clang")

	cases := []struct {
		goos, goarch string
		wantAsym     bool
	}{
		{"linux", "amd64", true},
		{"linux", "arm64", true},
		{"windows", "amd64", true},
		{"darwin", "arm64", false},
		{"linux", "386", false},
	}

	for _, tc := range cases {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			pkg := buildGoIRFromSource(t, "main", src, spec, directive.ScopeUser)
			facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{
				EntryID:           "main",
				EnableLoopPreempt: true,
			})
			cgu, err := lower.Run(pkg, facts, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}

			fn := cgu.Func("main.CallWork")
			if fn == nil {
				t.Fatal("missing main.CallWork")
			}

			if tc.wantAsym {
				if got := countSingleThreadFences(fn); got < 4 {
					t.Fatalf("expected >= 4 singlethread fences (enter + exit), got %d", got)
				}
				if got := countAtomicOpOrder(fn, lir.OpAtomicStore, lir.AtomicMonotonic); got != 2 {
					t.Fatalf("expected 2 monotonic OpAtomicStore (enter + exit), got %d", got)
				}
				if got := countAtomicOpOrder(fn, lir.OpAtomicLoad, lir.AtomicMonotonic); got != 1 {
					t.Fatalf("expected 1 monotonic OpAtomicLoad (m.cSlow), got %d", got)
				}
				if got := countFieldSym(fn, "m.cSlow"); got != 1 {
					t.Fatalf("expected 1 m.cSlow field ref, got %d", got)
				}
				// Cold SeqCst fallback must remain for seccomp/ENOSYS fallback.
				if got := countAtomicOpOrder(fn, lir.OpAtomicStore, lir.AtomicSeqCst); got != 1 {
					t.Fatalf("expected 1 cold SeqCst enter fallback, got %d", got)
				}
				if got := countAtomicOpOrder(fn, lir.OpAtomicCmpXchg, lir.AtomicSeqCst); got != 1 {
					t.Fatalf("expected 1 cold SeqCst exit fallback, got %d", got)
				}
			} else {
				if got := countSingleThreadFences(fn); got != 0 {
					t.Fatalf("non-asym target should emit 0 singlethread fences, got %d", got)
				}
				if got := countFieldSym(fn, "m.cSlow"); got != 0 {
					t.Fatalf("non-asym target should emit 0 m.cSlow refs, got %d", got)
				}
				if got := countAtomicOpOrder(fn, lir.OpAtomicCmpXchg, lir.AtomicSeqCst); got != 1 {
					t.Fatalf("non-asym !HasCCallback target expected 1 SeqCst CAS (normal exit only, 0 unwind LP), got %d", got)
				}
			}

			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			fnIR := extractIRFunc(ir, `"main.CallWork"`)
			if fnIR == "" {
				t.Fatal("missing main.CallWork in LLVM IR")
			}
			if tc.wantAsym {
				for _, want := range []string{
					`fence syncscope("singlethread") seq_cst`,
					`store atomic i32 1, ptr`,
					`store atomic i32 0, ptr`,
					`monotonic, align 4`,
					`@"runtime.rtAsymCBarrier"`,
				} {
					if !strings.Contains(fnIR, want) {
						t.Fatalf("asym IR missing %q:\n%s", want, fnIR)
					}
				}
			}

			if clangPath == "" {
				return
			}
			cmd := exec.Command(clangPath, "-x", "ir", "-O2", "-S", "-target", spec.Triple, "-Wno-override-module", "-o", "-", "-")
			cmd.Stdin = strings.NewReader(ir)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("clang -O2 -S (%s) failed: %v\nstderr:\n%s", spec.Triple, err, stderr.String())
			}
			asm := stdout.String()
			blocks := extractAsmFuncBlocks(asm, "main.CallWork", tc.goarch)
			if len(blocks) == 0 {
				t.Fatalf("could not locate main.CallWork in %s assembly:\n%s", spec.Triple, asm)
			}
			hasFast, fastInsts := hasAtomicFreeCallToRetPath(blocks, tc.goarch, "ext_work")
			if tc.wantAsym {
				if !hasFast {
					t.Fatalf("[%s] expected 0-atomic fast path from entry -> ext_work -> ret in -O2 ASM:\n%v", spec.Triple, blocks)
				}
				// Verify cold SeqCst fallback exists in the function too.
				sawFallbackAtomic := false
				for _, b := range blocks {
					for _, in := range b.insts {
						if isAtomicOrBarrierAsm(in, tc.goarch) {
							sawFallbackAtomic = true
						}
					}
				}
				if !sawFallbackAtomic {
					t.Fatalf("[%s] expected cold SeqCst fallback atomic instruction in -O2 ASM", spec.Triple)
				}
				t.Logf("[%s] asymmetric fast path verified: 0 hardware atomics/barriers, %d insts", spec.Triple, fastInsts)
			} else {
				if hasFast {
					t.Fatalf("[%s] non-asym target unexpectedly had atomic-free C-call path in -O2 ASM:\n%v", spec.Triple, blocks)
				}
				t.Logf("[%s] standard SeqCst C-call boundary verified (no atomic-free path)", spec.Triple)
			}
		})
	}
}
