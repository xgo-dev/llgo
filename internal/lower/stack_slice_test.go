package lower_test

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func collectSliceRangeSyms(fn *lir.Func) []string {
	var syms []string
	seen := make(map[string]bool)
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpSymAddr && strings.HasPrefix(v.AuxSym, "rtti.llgo.slice.") && !seen[v.AuxSym] {
				seen[v.AuxSym] = true
				syms = append(syms, v.AuxSym)
			}
		}
	}
	return syms
}

func findCGUGlobal(cgu *lir.CGU, sym string) *lir.Global {
	for i := range cgu.Globals {
		if cgu.Globals[i].Sym == sym {
			return &cgu.Globals[i]
		}
	}
	return nil
}

func TestPointerBearingStackSliceMakeAndRTTIBitmap(t *testing.T) {
	const src = `package stackslice

type Mixed struct {
	Pad  int64
	Ptr  *int
	Tail int64
}

var sinkInt int
var escPtrs []*int
var SafepointHook = func() { _ = new(int) }

//go:noinline
func consumeAny(args ...any) int {
	if SafepointHook != nil {
		SafepointHook()
	}
	n := 0
	for _, a := range args {
		if a != nil {
			n++
		}
	}
	return n
}

//go:noinline
func consumePtrs(xs []*int) int {
	if SafepointHook != nil {
		SafepointHook()
	}
	s := 0
	for _, p := range xs {
		if p != nil {
			s += *p
		}
	}
	return s
}

//go:noinline
func consumeStrings(ss []string) int {
	if SafepointHook != nil {
		SafepointHook()
	}
	s := 0
	for _, str := range ss {
		s += len(str)
	}
	return s
}

//go:noinline
func consumeMixed(ms []Mixed) int {
	if SafepointHook != nil {
		SafepointHook()
	}
	s := 0
	for _, m := range ms {
		if m.Ptr != nil {
			s += *m.Ptr
		}
	}
	return s
}

func VariadicAnyNoEscape(a *int, s string) int {
	return consumeAny(a, s)
}

func SlicePtrsNoEscape(a, b *int) int {
	xs := []*int{a, b}
	return consumePtrs(xs)
}

func SliceStringsNoEscape(a, b string) int {
	ss := []string{a, b}
	return consumeStrings(ss)
}

func SliceMixedNoEscape(a, b, c *int) int {
	ms := make([]Mixed, 3)
	ms[0].Ptr = a
	ms[1].Ptr = b
	ms[2].Ptr = c
	return consumeMixed(ms)
}

func SliceDynLenBounded(n int, a *int) int {
	xs := make([]*int, n, 4)
	if len(xs) > 0 {
		xs[0] = a
	}
	return consumePtrs(xs)
}

func SliceInLoop(n int, a, b *int) int {
	total := 0
	for i := 0; i < n; i++ {
		xs := []*int{a, b}
		total += consumePtrs(xs)
	}
	return total
}

func SliceOversizedFallback(a *int) int {
	xs := make([]*int, 1025)
	xs[0] = a
	return consumePtrs(xs)
}

func SliceEscaping(a *int) []*int {
	xs := []*int{a}
	escPtrs = xs
	return xs
}

func Touch() {
	sinkInt++
}
`

	targets := []struct {
		goos, goarch     string
		wantMixedSize    int64
		wantMixedPtrByte int64
		wantMixedBitmap  []byte
	}{
		// 64-bit (ws=8): Mixed = {int64(0), *int(8), int64(16)} => size=24 (3 words).
		// cap=3 => totalSize=72; ptr words = 1, 4, 7 => ptrBytes=64, bitmap=[0x92].
		{"darwin", "arm64", 72, 64, []byte{0x92}},
		{"linux", "amd64", 72, 64, []byte{0x92}},
		// Wasm32 (ws=8, addr=4): Go word size is 8, identical layout to 64-bit.
		{"wasip1", "wasm", 72, 64, []byte{0x92}},
		// 32-bit (ws=4): Mixed = {int64(0..7), *int(8..11), int64(12..19)} => size=20 (5 words).
		// cap=3 => totalSize=60; ptr words = 2, 7, 12 => ptrBytes=52, bitmap=[0x84, 0x10].
		{"linux", "386", 60, 52, []byte{0x84, 0x10}},
	}

	for _, tc := range targets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			pkg := buildGoIRFromSource(t, "example.com/stackslice", src, spec, directive.ScopeUser)
			facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{EntryID: "example.com/stackslice"})
			work := pkg.Derive()
			if err := opt.RunOn(work, facts, opt.Options{Target: spec}); err != nil {
				t.Fatalf("opt.RunOn: %v", err)
			}
			if err := work.VerifyAndFreeze(); err != nil {
				t.Fatalf("VerifyAndFreeze: %v", err)
			}
			cgu, err := lower.Run(work, facts, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}
			if _, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true}); err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}

			// 1. Non-escaping pointer-bearing slices must eliminate runtime.makeslice
			//    and register synthetic rtti.llgo.slice.* in ShadowFrame.Ranges.
			for _, name := range []string{
				"example.com/stackslice.VariadicAnyNoEscape",
				"example.com/stackslice.SlicePtrsNoEscape",
				"example.com/stackslice.SliceStringsNoEscape",
				"example.com/stackslice.SliceMixedNoEscape",
				"example.com/stackslice.SliceInLoop",
			} {
				fn := cgu.Func(name)
				if fn == nil {
					t.Fatalf("missing func %s", name)
				}
				if got := countLIRCalls(fn, "runtime.makeslice"); got != 0 {
					t.Errorf("%s expected 0 runtime.makeslice calls, got %d", name, got)
				}
				if syms := collectSliceRangeSyms(fn); len(syms) == 0 {
					t.Errorf("%s missing rtti.llgo.slice.* registration in ShadowFrame.Ranges", name)
				}
				if countCallPrefix(fn, "runtime.gcPushN") == 0 {
					t.Errorf("%s expected runtime.gcPushN for stack slice range root", name)
				}
			}

			// 2. Verify exact synthetic RTTI layout & pointer bitmap for []Mixed (cap=3).
			mixedFn := cgu.Func("example.com/stackslice.SliceMixedNoEscape")
			mixedSyms := collectSliceRangeSyms(mixedFn)
			if len(mixedSyms) != 1 {
				t.Fatalf("SliceMixedNoEscape expected 1 synthetic slice RTTI, got %v", mixedSyms)
			}
			rttiG := findCGUGlobal(cgu, mixedSyms[0])
			if rttiG == nil || len(rttiG.Relocs) != 1 || !strings.HasPrefix(rttiG.Relocs[0].Sym, "rtti.gcdata.") {
				t.Fatalf("expected synthetic slice RTTI %s to reference content-addressed rtti.gcdata.*, got %+v", mixedSyms[0], rttiG)
			}
			gcDataG := findCGUGlobal(cgu, rttiG.Relocs[0].Sym)
			if gcDataG == nil || !gcDataG.UnnamedAddr {
				t.Fatalf("missing deduplicated rtti.gcdata global %s (got %+v)", rttiG.Relocs[0].Sym, gcDataG)
			}
			for i := range cgu.Globals {
				if strings.HasSuffix(cgu.Globals[i].Sym, "$gcdata") {
					t.Errorf("unexpected legacy per-type gcdata global %q", cgu.Globals[i].Sym)
				}
			}
			var gotSize, gotPtrBytes int64
			if spec.WordSize() == 8 {
				gotSize = int64(binary.LittleEndian.Uint64(rttiG.Data[0:8]))
				gotPtrBytes = int64(binary.LittleEndian.Uint64(rttiG.Data[8:16]))
			} else {
				gotSize = int64(binary.LittleEndian.Uint32(rttiG.Data[0:4]))
				gotPtrBytes = int64(binary.LittleEndian.Uint32(rttiG.Data[4:8]))
			}
			if gotSize != tc.wantMixedSize || gotPtrBytes != tc.wantMixedPtrByte {
				t.Errorf("Mixed slice RTTI (size=%d, ptrBytes=%d), want (%d, %d)",
					gotSize, gotPtrBytes, tc.wantMixedSize, tc.wantMixedPtrByte)
			}
			if len(gcDataG.Data) != len(tc.wantMixedBitmap) {
				t.Fatalf("Mixed slice GCData len=%d (%x), want %d (%x)",
					len(gcDataG.Data), gcDataG.Data, len(tc.wantMixedBitmap), tc.wantMixedBitmap)
			}
			for i, b := range tc.wantMixedBitmap {
				if gcDataG.Data[i] != b {
					t.Errorf("Mixed slice GCData[%d]=0x%02x, want 0x%02x", i, gcDataG.Data[i], b)
				}
			}

			// 3. Dynamic-len bounded slice gets stack slot + 1 cold trap-path makeslice guard.
			dynFn := cgu.Func("example.com/stackslice.SliceDynLenBounded")
			if got := countLIRCalls(dynFn, "runtime.makeslice"); got != 1 {
				t.Errorf("SliceDynLenBounded expected 1 trap-path makeslice guard, got %d", got)
			}
			if syms := collectSliceRangeSyms(dynFn); len(syms) == 0 {
				t.Errorf("SliceDynLenBounded missing rtti.llgo.slice.* range root")
			}

			// 4. Loop-contained stack slice must zero-reinitialize inside a non-entry block.
			loopFn := cgu.Func("example.com/stackslice.SliceInLoop")
			nonEntryMemset := false
			for bi := 1; bi < loopFn.NumBlocks(); bi++ {
				b := loopFn.Block(ssa.BlockID(bi))
				for vi := range b.NumValues() {
					if b.Value(vi).Op == lir.OpMemset {
						nonEntryMemset = true
					}
				}
			}
			if !nonEntryMemset {
				t.Errorf("SliceInLoop expected OpMemset inside loop body to clear stale pointers on each iteration")
			}

			// 5. Oversized (>4096B) and escaping slices must remain on the heap.
			for _, name := range []string{
				"example.com/stackslice.SliceOversizedFallback",
				"example.com/stackslice.SliceEscaping",
			} {
				fn := cgu.Func(name)
				if got := countLIRCalls(fn, "runtime.makeslice"); got != 1 {
					t.Errorf("%s expected 1 heap runtime.makeslice, got %d", name, got)
				}
				if syms := collectSliceRangeSyms(fn); len(syms) != 0 {
					t.Errorf("%s unexpectedly emitted stack slice range %v", name, syms)
				}
			}
		})
	}
}

func TestPointerBearingStackSliceCoroSuspension(t *testing.T) {
	const src = `package coroslice

var SafepointHook = func() { _ = new(int) }

//go:noinline
func consumePtrs(xs []*int) int {
	if SafepointHook != nil {
		SafepointHook()
	}
	s := 0
	for _, p := range xs {
		if p != nil {
			s += *p
		}
	}
	return s
}

//go:noinline
func consumeAny(args ...any) int {
	if SafepointHook != nil {
		SafepointHook()
	}
	return len(args)
}

func CrossSuspend(ch <-chan int, p *int) int {
	xs := []*int{p}
	v := <-ch
	return v + consumePtrs(xs)
}

func PreAndPostSuspend(ch <-chan int, p *int, s string) int {
	pre := []*int{p}
	a := consumePtrs(pre)
	v := <-ch
	b := consumeAny(p, s)
	return a + v + b
}
`
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := buildGoIRFromSource(t, "example.com/coroslice", src, spec, directive.ScopeUser)
	facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{EntryID: "example.com/coroslice"})
	work := pkg.Derive()
	if err := escape.Run(work, facts, escape.Options{}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := coro.LowerInto(work, facts, coro.Options{Mode: coro.ModeStackless}); err != nil {
		t.Fatalf("coro.LowerInto: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}
	cgu, err := lower.Run(work, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	// CrossSuspend: slice lives across <-ch suspension -> packed into Per-G LIFO
	// dstack on 64-bit (zero runtime.makeslice heap calls and zero native stack ranges).
	crossFn := cgu.Func("example.com/coroslice.CrossSuspend")
	crossRes := cgu.Func("example.com/coroslice.CrossSuspend$resume")
	if crossFn == nil || crossRes == nil {
		t.Fatalf("expected CrossSuspend and CrossSuspend$resume")
	}
	if got := countLIRCalls(crossFn, "runtime.makeslice") + countLIRCalls(crossRes, "runtime.makeslice"); got != 0 {
		t.Errorf("CrossSuspend expected 0 heap runtime.makeslice with dstack, got %d", got)
	}
	if countLIRCalls(crossFn, "runtime.dstackPush") != 1 || countLIRCalls(crossFn, "runtime.dstackPop") != 1 {
		t.Errorf("CrossSuspend expected dstackPush/dstackPop pair")
	}
	if len(collectSliceRangeSyms(crossFn)) != 0 || len(collectSliceRangeSyms(crossRes)) != 0 {
		t.Errorf("CrossSuspend slice spanning suspend point must not native stack-allocate")
	}

	// PreAndPostSuspend: slices strictly before and strictly after <-ch both stack-allocate
	// inside $resume with precise rtti.llgo.slice.* ShadowFrame.Ranges!
	ppFn := cgu.Func("example.com/coroslice.PreAndPostSuspend")
	ppRes := cgu.Func("example.com/coroslice.PreAndPostSuspend$resume")
	if ppFn == nil || ppRes == nil {
		t.Fatalf("expected PreAndPostSuspend and PreAndPostSuspend$resume")
	}
	if got := countLIRCalls(ppFn, "runtime.makeslice") + countLIRCalls(ppRes, "runtime.makeslice"); got != 0 {
		t.Errorf("PreAndPostSuspend expected 0 runtime.makeslice calls, got %d", got)
	}
	if syms := collectSliceRangeSyms(ppFn); len(syms) < 2 {
		t.Errorf("PreAndPostSuspend expected >=2 synthetic rtti.llgo.slice.* ranges (pre []*int + post []any), got %v", syms)
	}
	if syms := collectSliceRangeSyms(ppRes); len(syms) < 1 {
		t.Errorf("PreAndPostSuspend$resume expected >=1 synthetic rtti.llgo.slice.* range (post []any), got %v", syms)
	}
}

func TestPointerBearingStackSliceLiveGCStress(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live llgo GC stress execution in -short mode")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	tmpDir := t.TempDir()
	llgoBin := filepath.Join(tmpDir, "llgo")
	if runtime.GOOS == "windows" {
		llgoBin += ".exe"
	}
	buildCmd := exec.Command("go", "build", "-o", llgoBin, "./cmd/llgo")
	buildCmd.Dir = repoRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/llgo: %v\n%s", err, out)
	}

	const progSrc = `package main

import (
	"fmt"
	"runtime"
)

type node struct {
	id   int
	tag  string
	junk [64]byte
}

type mixed struct {
	pad  int64
	ptr  *node
	tail int64
}

//go:noinline
func makeNode(id int) *node {
	return &node{id: id, tag: fmt.Sprintf("n-%d", id)}
}

//go:noinline
func makeStr(id int) string {
	b := make([]byte, 32)
	for i := range b {
		b[i] = byte('a' + (id+i)%26)
	}
	return string(b)
}

//go:noinline
func checkAnyWithGC(expect int, args ...any) int {
	runtime.GC()
	runtime.GC()
	sum := 0
	for _, a := range args {
		switch v := a.(type) {
		case *node:
			sum += v.id
		case string:
			sum += len(v)
		}
	}
	if sum != expect {
		panic(fmt.Sprintf("checkAnyWithGC: got %d want %d", sum, expect))
	}
	return sum
}

//go:noinline
func checkPtrsWithGC(expect int, xs []*node) int {
	runtime.GC()
	runtime.GC()
	sum := 0
	for _, p := range xs {
		if p != nil {
			sum += p.id
		}
	}
	if sum != expect {
		panic(fmt.Sprintf("checkPtrsWithGC: got %d want %d", sum, expect))
	}
	return sum
}

//go:noinline
func checkStringsWithGC(expect int, ss []string) int {
	runtime.GC()
	runtime.GC()
	sum := 0
	for _, s := range ss {
		sum += len(s)
	}
	if sum != expect {
		panic(fmt.Sprintf("checkStringsWithGC: got %d want %d", sum, expect))
	}
	return sum
}

//go:noinline
func checkMixedWithGC(expect int, ms []mixed) int {
	runtime.GC()
	runtime.GC()
	sum := 0
	for _, m := range ms {
		if m.ptr != nil {
			sum += m.ptr.id
		}
	}
	if sum != expect {
		panic(fmt.Sprintf("checkMixedWithGC: got %d want %d", sum, expect))
	}
	return sum
}

//go:noinline
func sumAnyNoGC(args ...any) int {
	n := 0
	for _, a := range args {
		if v, ok := a.(*node); ok {
			n += v.id
		}
	}
	return n
}

//go:noinline
func sumPtrsNoGC(xs []*node) int {
	n := 0
	for _, p := range xs {
		n += p.id
	}
	return n
}

//go:noinline
func sumStringsNoGC(ss []string) int {
	n := 0
	for _, s := range ss {
		n += len(s)
	}
	return n
}

func runZeroAllocLoop(n1, n2 *node, s1, s2 string) int {
	acc := 0
	for i := 0; i < 2000; i++ {
		acc += sumAnyNoGC(n1, n2) + sumPtrsNoGC([]*node{n1, n2}) + sumStringsNoGC([]string{s1, s2})
	}
	return acc
}

func runCoroStress() int {
	ch, done := make(chan int, 1), make(chan int, 1)
	go func() {
		r1 := checkPtrsWithGC(33, []*node{makeNode(11), makeNode(22)})
		v := <-ch
		r2 := checkAnyWithGC(33+32, makeNode(33), makeStr(7))
		done <- r1 + v + r2
	}()
	ch <- 5
	return <-done
}

func main() {
	for i := 1; i <= 25; i++ {
		n1, n2 := makeNode(i), makeNode(i*10)
		s1, s2 := makeStr(i), makeStr(i+1)
		checkAnyWithGC(i+32, n1, s1)
		checkPtrsWithGC(i+i*10, []*node{n1, n2})
		checkStringsWithGC(64, []string{s1, s2})
		ms := make([]mixed, 3)
		ms[0].ptr, ms[2].ptr = n1, n2
		checkMixedWithGC(i+i*10, ms)
	}
	if got := runCoroStress(); got != 33+5+65 {
		panic(fmt.Sprintf("coro stress got %d", got))
	}
	n1, n2, s1, s2 := &node{id: 3}, &node{id: 4}, "alpha", "beta"
	_ = runZeroAllocLoop(n1, n2, s1, s2)
	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	acc := runZeroAllocLoop(n1, n2, s1, s2)
	runtime.ReadMemStats(&m1)
	if acc == 0 || m1.Mallocs-m0.Mallocs != 0 {
		panic(fmt.Sprintf("unexpected acc=%d allocs=%d", acc, m1.Mallocs-m0.Mallocs))
	}
	fmt.Println("OK")
}
`
	progDir := filepath.Join(tmpDir, "gcstress")
	if err := os.MkdirAll(progDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(progDir, "go.mod"), []byte("module example.com/gcstress\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(progDir, "main.go"), []byte(progSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd := exec.Command(llgoBin, "run", ".")
	runCmd.Dir = progDir
	out, err := runCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("llgo run gcstress failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "OK") {
		t.Fatalf("unexpected gcstress output: %q", string(out))
	}
}

func TestOverAlignedStackSlotsEmitExactAlignment(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	p := goir.NewPackage("example.com/overalign", spec.WordSize(), spec.PtrSize())
	i32T := p.AddBasicType(goir.TypeInt32)
	i64T := p.AddBasicType(goir.TypeInt64)
	vec4T := p.AddVectorType(i32T, 4, 16) // 16 bytes, align 16
	sliceVecT := p.AddSliceType(vec4T)
	arr5VecT := p.AddArrayType(vec4T, 5) // 80 bytes (>64B large aggregate), align 16
	anyT := p.AddInterfaceType("any", nil)

	// 1. Stack-allocated OpSliceMake of [3]vec4T (48B, align 16).
	sigSlice := p.AddFuncType(nil, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fbSlice := p.NewFuncBuilder("example.com/overalign.StackVecSlice", sigSlice)
	b0 := fbSlice.NewBlock()
	c3 := b0.AddConstInt(i64T, 3)
	mk, _ := b0.AddMemOp(goir.OpSliceMake, fbSlice.InitMem(), 0, 0, sliceVecT, []goir.TypeID{sliceVecT}, c3.ID(), c3.ID())
	mk[0].Arg(0).AddFlags(goir.FlagDStack)
	ln := b0.AddOp(goir.OpSliceLen, i64T, ssa.NoValue, 0, 0, 0, mk[0].ID())
	b0.Set(goir.Ret(ln.ID()))
	p.AddFunc(fbSlice)

	// 2. Slice-to-array conversion s2a of [5]vec4T (80B, align 16).
	sigS2A := p.AddFuncType([]goir.TypeID{sliceVecT}, []goir.TypeID{arr5VecT}, directive.CallConvGo, false)
	fbS2A := p.NewFuncBuilder("example.com/overalign.SliceToArrVec", sigS2A)
	sb0 := fbS2A.NewBlock()
	conv, _ := sb0.AddMemOp(goir.OpConvert, fbS2A.InitMem(), 0, 0, arr5VecT, []goir.TypeID{arr5VecT}, fbS2A.Param(0))
	sb0.Set(goir.Ret(conv[0].ID()))
	p.AddFunc(fbS2A)

	// 3. Escaping OpMakeIface boxing vec4T via sharedBox (16B, align 16) and FlagDStack box (16B, align 16).
	sigBox := p.AddFuncType([]goir.TypeID{vec4T}, []goir.TypeID{anyT}, directive.CallConvGo, false)
	fbBox := p.NewFuncBuilder("example.com/overalign.BoxVec", sigBox)
	bb0 := fbBox.NewBlock()
	bShared, m1 := bb0.AddMemOp(goir.OpMakeIface, fbBox.InitMem(), 0, 0, vec4T, []goir.TypeID{anyT}, fbBox.Param(0))
	bStack, _ := bb0.AddMemOp(goir.OpMakeIface, m1.ID(), 0, 0, vec4T, []goir.TypeID{anyT}, fbBox.Param(0))
	bStack[0].Arg(0).AddFlags(goir.FlagDStack)
	_ = bStack
	bb0.Set(goir.Ret(bShared[0].ID()))
	p.AddFunc(fbBox)

	p.Freeze()
	cgu, err := lower.Run(p, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatalf("llvm.EmitIR: %v", err)
	}

	checks := []struct {
		fnName   string
		wantText string
	}{
		{"example.com/overalign.StackVecSlice", "alloca [48 x i8], align 16"},
		{"example.com/overalign.SliceToArrVec", "alloca [80 x i8], align 16"},
		{"example.com/overalign.BoxVec", "alloca [16 x i8], align 16"},
	}
	for _, chk := range checks {
		fn := cgu.Func(chk.fnName)
		if fn == nil {
			t.Fatalf("missing func %s", chk.fnName)
		}
		bEntry := fn.Block(0)
		found16 := false
		for vi := range bEntry.NumValues() {
			v := bEntry.Value(vi)
			if v.Op == lir.OpStackAlloc && lir.DecodeAlignFlag(v.Flags) >= 16 {
				found16 = true
			}
		}
		if !found16 {
			t.Errorf("%s missing OpStackAlloc with align >= 16", chk.fnName)
		}
		idx := strings.Index(ir, `"`+chk.fnName+`"`)
		if idx < 0 {
			t.Fatalf("missing %s in LLVM IR", chk.fnName)
		}
		end := strings.Index(ir[idx:], "\n}\n")
		body := ir[idx : idx+end]
		if !strings.Contains(body, chk.wantText) {
			t.Errorf("%s LLVM IR missing %q:\n%s", chk.fnName, chk.wantText, body)
		}
	}
}
