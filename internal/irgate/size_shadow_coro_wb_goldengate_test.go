package irgate_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

const sizeShadowCoroWBGoldenSrc = `package main

type ptrBox struct {
	A *int
	B *int
}

type nodeBox struct {
	Next *nodeBox
	Val  *int
	Tag  string
}

type kindReader interface {
	Kind() int
	Tag() string
}

type kindImpl struct {
	k   int
	tag string
}

//go:noinline
func (k *kindImpl) Kind() int { return k.k }

//go:noinline
func (k *kindImpl) Tag() string { return k.tag }

var (
	sinkPtr  *int
	sinkNode *nodeBox
	sinkInt  int
	sinkStr  string
)

//go:noinline
func observeBoxes(a, b, c, d *ptrBox) int {
	sinkPtr = new(int)
	if a.A != nil && b.A != nil && c.A != nil && d.A != nil {
		return *a.A + *b.A + *c.A + *d.A
	}
	return 0
}

//go:noinline
func PackedMultiRangePrologue(x, y *int) int {
	var a, b, c, d ptrBox
	a.A, b.A, c.A, d.A = x, y, x, y
	s1 := observeBoxes(&a, &b, &c, &d)
	s2 := observeBoxes(&d, &c, &b, &a)
	return s1 + s2 + *a.A + *b.A + *c.A + *d.A
}

//go:noinline
func touchNode(n *nodeBox) *int {
	if n == nil {
		return nil
	}
	return n.Val
}

//go:noinline
func ColdTrapDeferReadLoopShape(head *nodeBox, items []*int, idx int, r kindReader) (out int) {
	defer func() {
		sinkInt += out
	}()
	a := touchNode(head)
	b := touchNode(head.Next)
	c := items[idx]
	k := r.Kind()
	if a != nil {
		out += *a
	}
	if b != nil {
		out += *b
	}
	if c != nil {
		out += *c
	}
	out += k
	return out
}

//go:noinline
func waitStep(ch chan int) int {
	return <-ch
}

//go:noinline
func useEscInt(x *int) int {
	return *x
}

//go:noinline
func SingleBodyDStackCompact(ch chan int, base int, a, b, c, d *int) int {
	local := base
	s0 := useEscInt(&local)
	r0 := waitStep(ch)
	r1 := waitStep(ch)
	r2 := waitStep(ch)
	r3 := waitStep(ch)
	r4 := waitStep(ch)
	r5 := waitStep(ch)
	r6 := waitStep(ch)
	r7 := waitStep(ch)
	sum := s0 + r0 + r1 + r2 + r3 + r4 + r5 + r6 + r7
	if a != nil && b != nil && c != nil && d != nil {
		sum += *a + *b + *c + *d
	}
	return sum
}

//go:noinline
func FreshSinglePtrAlloc(x *int) *nodeBox {
	return &nodeBox{Val: x}
}

//go:noinline
func ClearSinglePtr(n *nodeBox) {
	n.Next = nil
}

//go:noinline
func ClearTwoStaticFields(b *ptrBox) {
	b.A = nil
	b.B = nil
}

//go:noinline
func NonNilIfaceRead(r kindReader) int {
	if r == nil {
		return -1
	}
	return r.Kind()
}

func main() {
	x, y := 3, 7
	n1 := FreshSinglePtrAlloc(&x)
	n2 := &nodeBox{Next: n1, Val: &y, Tag: "ok"}
	ClearSinglePtr(n1)
	bx := &ptrBox{A: &x, B: &y}
	ClearTwoStaticFields(bx)

	kr := kindReader(&kindImpl{k: 5, tag: "k"})
	sinkInt += PackedMultiRangePrologue(&x, &y)
	sinkInt += ColdTrapDeferReadLoopShape(n2, []*int{&x, &y}, 0, kr)
	sinkInt += NonNilIfaceRead(kr)

	ch := make(chan int, 8)
	go func() {
		for i := range 8 {
			ch <- i
		}
	}()
	sinkInt += SingleBodyDStackCompact(ch, 1, &x, &y, &x, &y)
	sinkNode = n2
	sinkPtr = &x
	sinkStr = kr.Tag()
}
`

// coldTrapBlockHasZeroStore reports whether any block calling a cold
// runtime.panic* trap emits a dead shadow-slot null store or memset right
// before the trap.
func coldTrapBlockHasZeroStore(rawIR string) bool {
	blocks := strings.Split(rawIR, "\n\n")
	for _, blk := range blocks {
		for _, sub := range strings.Split(blk, "\nb") {
			if !strings.Contains(sub, `"runtime.panicNil"`) &&
				!strings.Contains(sub, `"runtime.panicBoundsCode"`) &&
				!strings.Contains(sub, `"runtime.rtPanicAssertIface"`) {
				continue
			}
			for _, ln := range strings.Split(sub, "\n") {
				t := strings.TrimSpace(ln)
				if strings.HasPrefix(t, "store ptr null,") || strings.Contains(t, "@llvm.memset.") {
					return true
				}
			}
		}
	}
	return false
}

// TestSizeShadowCoroWBGoldenGate is the deterministic linux/amd64 golden IR
// snapshot regression gate locking:
//  1. Packed multi-alloca StackRange prologue (1 rtti.llgo.gc.* instead of 4);
//  2. Zero dead-slot zeroing before cold panicNil/panicBoundsCode traps;
//  3. 0-arg preserve_mostcc __llgo.pm.gcPop and 1-arg __llgo.pm.gcPush* under
//     -Os/-Oz while preserving inline gcPop/gcPush under -O2;
//  4. Compact $sb$resume trampoline (no personality/ehFaultAnchor/dstackUnwind)
//     and zero $sbPtr/$sbVal reflect RTTI metadata;
//  5. Compact -Os write barriers: 1-arg __llgo.pm.gcShadeCheck (fresh single
//     ptr), 1-arg __llgo.pm.gcDelCheck (single nil store), and pre-only
//     gcWriteBarrierRangeCheck (2 adjacent static/nil stores).
func TestSizeShadowCoroWBGoldenGate(t *testing.T) {
	t.Parallel()
	env := newShowcaseEnv(t)

	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/sizeshadowcorowb\n\ngo 1.24\n")
	writeTestFile(t, dir, "main.go", sizeShadowCoroWBGoldenSrc)

	inspectAt := func(opt build.OptLevel) (*parsedIRModule, string) {
		arts, _, err := env.drv.InspectPackages(context.Background(), build.Config{
			Dir:       dir,
			Target:    env.linSpec,
			OptLevel:  opt,
			GCProfile: "precise",
			CoroMode:  "stackless",
			TrimPath:  true,
		}, false, ".")
		if err != nil {
			t.Fatalf("InspectPackages(%v): %v", opt, err)
		}
		if err := verifyArtifactsParallel(env.clangPath, arts); err != nil {
			t.Fatalf("LLVM opt -passes=verify (%v) failed: %v", opt, err)
		}
		rawIR := arts["main"].IR
		mod := parseIRModule(rawIR)
		if errs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"main": mod}); len(errs) > 0 {
			t.Fatalf("poison/non-coro undef (%v): %s", opt, strings.Join(errs, "; "))
		}
		return mod, rawIR
	}

	modOs, rawOs := inspectAt(build.OptOs)
	modO2, _ := inspectAt(build.OptO2)

	// 1. Packed multi-alloca StackRange prologue: 4 ptrBox locals pack into 1
	//    StackRange (1 rtti.llgo.gc.* store, NRanges=1 instead of 4).
	for label, mod := range map[string]*parsedIRModule{"-Os": modOs, "-O2": modO2} {
		fn := mod.funcs["main.PackedMultiRangePrologue"]
		if fn == nil {
			t.Fatalf("%s: missing main.PackedMultiRangePrologue", label)
		}
		if got := strings.Count(fn.raw, "rtti.llgo.gc."); got != 1 {
			t.Fatalf("%s: PackedMultiRangePrologue rtti.llgo.gc.* refs = %d, want 1 (4 ranges packed into 1):\n%s", label, got, fn.raw)
		}
	}

	// 2. ColdTrapDeferReadLoopShape: zero dead-slot zeroing before cold traps;
	//    -Os uses preserve_mostcc __llgo.pm.gcPop / __llgo.pm.gcPush*, while
	//    -O2 preserves inline runtime.gcPop / runtime.gcPush*.
	deferOs := modOs.funcs["main.ColdTrapDeferReadLoopShape"]
	deferO2 := modO2.funcs["main.ColdTrapDeferReadLoopShape"]
	if deferOs == nil || deferO2 == nil {
		t.Fatal("missing main.ColdTrapDeferReadLoopShape")
	}
	if coldTrapBlockHasZeroStore(deferOs.raw) {
		t.Fatalf("-Os ColdTrapDeferReadLoopShape emitted dead-slot zeroing before a cold panic trap:\n%s", deferOs.raw)
	}
	if coldTrapBlockHasZeroStore(deferO2.raw) {
		t.Fatalf("-O2 ColdTrapDeferReadLoopShape emitted dead-slot zeroing before a cold panic trap:\n%s", deferO2.raw)
	}
	if !strings.Contains(deferOs.raw, `preserve_mostcc void @"__llgo.pm.gcPop"`) {
		t.Fatalf("-Os ColdTrapDeferReadLoopShape must call 0-arg preserve_mostcc __llgo.pm.gcPop:\n%s", deferOs.raw)
	}
	if !strings.Contains(deferOs.raw, `preserve_mostcc void @"__llgo.pm.gcPush`) {
		t.Fatalf("-Os ColdTrapDeferReadLoopShape must call 1-arg preserve_mostcc __llgo.pm.gcPush*:\n%s", deferOs.raw)
	}
	if strings.Contains(deferO2.raw, `"__llgo.pm.gcPop"`) || strings.Contains(deferO2.raw, `"__llgo.pm.gcPush`) {
		t.Fatalf("-O2 ColdTrapDeferReadLoopShape must keep inline gcPush/gcPop:\n%s", deferO2.raw)
	}
	if popDef := modOs.funcs["__llgo.pm.gcPop"]; popDef == nil || !strings.Contains(popDef.raw, "preserve_mostcc") {
		t.Fatalf("-Os missing preserve_mostcc __llgo.pm.gcPop definition")
	}

	// 3. SingleBodyDStackCompact$sb$resume: zero personality/ehFaultAnchor/
	//    dstackUnwindIncluding; -Os uses preserve_mostcc coroFreeFrame & ensureFrame;
	//    zero full reflect RTTI emitted for $sbPtr$frame / $sbVal$frame.
	sbResOs := modOs.funcs["main.SingleBodyDStackCompact$sb$resume"]
	sbResO2 := modO2.funcs["main.SingleBodyDStackCompact$sb$resume"]
	if sbResOs == nil || sbResO2 == nil {
		t.Fatal("missing main.SingleBodyDStackCompact$sb$resume")
	}
	for label, fn := range map[string]*parsedIRFunc{"-Os": sbResOs, "-O2": sbResO2} {
		for _, bad := range []string{"personality ptr", "ehFaultAnchor", "ehTakeUnwind", "dstackUnwindIncluding"} {
			if strings.Contains(fn.raw, bad) {
				t.Fatalf("%s SingleBodyDStackCompact$sb$resume must not contain %q:\n%s", label, bad, fn.raw)
			}
		}
	}
	sbBodyOs := modOs.funcs["main.SingleBodyDStackCompact"]
	sbBodyO2 := modO2.funcs["main.SingleBodyDStackCompact"]
	if sbBodyOs == nil || sbBodyO2 == nil {
		t.Fatal("missing main.SingleBodyDStackCompact")
	}
	if !strings.Contains(sbBodyOs.raw, `"__llgo.pm.coroFreeFrame"`) {
		t.Fatalf("-Os SingleBodyDStackCompact must route coroFreeFrame via preserve_mostcc __llgo.pm.coroFreeFrame:\n%s", sbBodyOs.raw)
	}
	if strings.Contains(sbBodyO2.raw, `"__llgo.pm.coroFreeFrame"`) {
		t.Fatalf("-O2 SingleBodyDStackCompact must keep direct runtime.coroFreeFrame:\n%s", sbBodyO2.raw)
	}
	if ensDef := modOs.funcs["__llgo.coro.ensureFrame"]; ensDef == nil || !strings.Contains(ensDef.raw, "preserve_mostcc") {
		t.Fatalf("-Os __llgo.coro.ensureFrame must use preserve_mostcc")
	}
	if strings.Contains(rawOs, "$sbPtr$frame$fields") || strings.Contains(rawOs, "$sbVal$frame$fields") {
		t.Fatalf("-Os must not emit reflect $fields RTTI for synthetic saveBuf structs")
	}

	// 4. Compact -Os write barriers (with -O2 inline WBs preserved).
	freshOs := modOs.funcs["main.FreshSinglePtrAlloc"]
	freshO2 := modO2.funcs["main.FreshSinglePtrAlloc"]
	if freshOs == nil || !strings.Contains(freshOs.raw, `preserve_mostcc void @"__llgo.pm.gcShadeCheck"`) {
		t.Fatalf("-Os FreshSinglePtrAlloc must emit 1-arg preserve_mostcc __llgo.pm.gcShadeCheck:\n%v", freshOs)
	}
	if freshO2 == nil || strings.Contains(freshO2.raw, `"__llgo.pm.gcShadeCheck"`) {
		t.Fatalf("-O2 FreshSinglePtrAlloc must not emit __llgo.pm.gcShadeCheck:\n%v", freshO2)
	}

	delOs := modOs.funcs["main.ClearSinglePtr"]
	if delOs == nil || !strings.Contains(delOs.raw, `preserve_mostcc void @"__llgo.pm.gcDelCheck"`) {
		t.Fatalf("-Os ClearSinglePtr must emit 1-arg preserve_mostcc __llgo.pm.gcDelCheck:\n%v", delOs)
	}

	pairOs := modOs.funcs["main.ClearTwoStaticFields"]
	if pairOs == nil || strings.Count(pairOs.raw, `"__llgo.pm.gcWriteBarrierRangeCheck"`) != 1 ||
		strings.Contains(pairOs.raw, `"__llgo.pm.gcWriteBarrierCheck"`) ||
		strings.Contains(pairOs.raw, `"__llgo.pm.gcDelCheck"`) {
		t.Fatalf("-Os ClearTwoStaticFields must coalesce 2 static/nil stores into 1 pre-only gcWriteBarrierRangeCheck:\n%v", pairOs)
	}

	// 5. Golden normalized IR snapshot covering both -Os and -O2 key functions.
	var snap strings.Builder
	snap.WriteString("; LLGo Canonical Normalized LLVM IR Snapshot (target: linux/amd64, -Os + -O2)\n")
	snap.WriteString("; Regenerate intentionally with: go test ./internal/irgate -run TestSizeShadowCoroWBGoldenGate -update-ir-snapshots\n\n")
	snap.WriteString("; === -Os ===\n\n")
	for _, sym := range []string{
		"main.PackedMultiRangePrologue",
		"main.ColdTrapDeferReadLoopShape",
		"main.SingleBodyDStackCompact$sb$resume",
		"main.FreshSinglePtrAlloc",
		"main.ClearSinglePtr",
		"main.ClearTwoStaticFields",
		"main.NonNilIfaceRead",
		"__llgo.pm.gcPop",
		"__llgo.pm.gcShadeCheck",
		"__llgo.pm.gcDelCheck",
	} {
		fn := modOs.funcs[sym]
		if fn == nil {
			t.Fatalf("-Os snapshot missing %s", sym)
		}
		snap.WriteString(normalizeFuncBodyIR(fn.raw))
		snap.WriteString("\n\n")
	}
	snap.WriteString("; === -O2 ===\n\n")
	for _, sym := range []string{
		"main.PackedMultiRangePrologue",
		"main.ColdTrapDeferReadLoopShape",
		"main.SingleBodyDStackCompact$sb$resume",
		"main.FreshSinglePtrAlloc",
	} {
		fn := modO2.funcs[sym]
		if fn == nil {
			t.Fatalf("-O2 snapshot missing %s", sym)
		}
		snap.WriteString(normalizeFuncBodyIR(fn.raw))
		snap.WriteString("\n\n")
	}
	snapPath := filepath.Join("testdata", "ir_snapshots", "size_shadow_coro_wb_goldengate.ir.snap")
	assertOrUpdateIRSnapshot(t, snapPath, snap.String())
}
