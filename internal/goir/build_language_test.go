package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func verifyLowerClean(t *testing.T, pkg *goir.Package, spec *target.Spec) {
	t.Helper()
	if spec == nil {
		var err error
		spec, err = target.Resolve("linux", "amd64", "")
		if err != nil {
			t.Fatal(err)
		}
	}
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{pkg.Summary()}, [32]byte{1})
	cgu, err := lower.Run(pkg, facts, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run(%s) failed: %v", pkg.PkgPath(), err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify(%s) failed: %v", pkg.PkgPath(), err)
	}
}

func hasOpInLoop(fn goir.Func, op goir.Op) bool {
	loops := fn.Loops()
	inLoop := make(map[ssa.BlockID]bool)
	for _, L := range loops {
		for _, bid := range L.Blocks {
			inLoop[bid] = true
		}
	}
	for bi := range fn.NumBlocks() {
		bid := ssa.BlockID(bi)
		if !inLoop[bid] {
			continue
		}
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if fn.Value(b.ValueID(vi)).Op() == op {
				return true
			}
		}
	}
	return false
}

func TestLoopScopedAndGo122PerIterVars(t *testing.T) {
	src := `package loopvar

func LoopLocalAddr(n int) []*int {
	var ptrs []*int
	for i := 0; i < n; i++ {
		x := i * 10
		ptrs = append(ptrs, &x)
	}
	return ptrs
}

func LoopLocalClosure(n int) []func() int {
	var fns []func() int
	for i := 0; i < n; i++ {
		x := i * 10
		fns = append(fns, func() int { return x })
	}
	return fns
}

func ForInitPerIterClosure(n int) []func() int {
	var fns []func() int
	for i := 0; i < n; i++ {
		fns = append(fns, func() int { return i })
	}
	return fns
}

func ForInitPerIterAddr(n int) []*int {
	var ptrs []*int
	for i := 0; i < n; i++ {
		ptrs = append(ptrs, &i)
	}
	return ptrs
}

func RangePerIterClosure(xs []int) []func() int {
	var fns []func() int
	for k, v := range xs {
		fns = append(fns, func() int { return k + v })
	}
	return fns
}
`
	pkg := buildFromSource(t, "example.com/loopvar", src, nil, directive.ScopeUser, nil, nil)

	// 1. LoopLocalAddr: x's OpAlloc must reside INSIDE the loop (not hoisted to b0).
	fnAddr := pkg.Func("example.com/loopvar.LoopLocalAddr")
	if !hasOpInLoop(fnAddr, goir.OpAlloc) {
		t.Fatalf("LoopLocalAddr must emit OpAlloc inside loop, not hoisted to b0:\n%s", fnAddr.String())
	}

	// 2. LoopLocalClosure: promoted OpHeapAlloc for x must stay inside the loop.
	fnClos := pkg.Func("example.com/loopvar.LoopLocalClosure")
	if !hasOpInLoop(fnClos, goir.OpHeapAlloc) {
		t.Fatalf("LoopLocalClosure must keep OpHeapAlloc inside loop:\n%s", fnClos.String())
	}

	// 3. ForInitPerIterClosure: Go 1.22+ per-iteration i must allocate OpHeapAlloc inside loop.
	fnForClos := pkg.Func("example.com/loopvar.ForInitPerIterClosure")
	if !hasOpInLoop(fnForClos, goir.OpHeapAlloc) {
		t.Fatalf("ForInitPerIterClosure must allocate per-iteration OpHeapAlloc inside loop:\n%s", fnForClos.String())
	}

	// 4. ForInitPerIterAddr: Go 1.22+ per-iteration &i must allocate inside loop.
	fnForAddr := pkg.Func("example.com/loopvar.ForInitPerIterAddr")
	if !hasOpInLoop(fnForAddr, goir.OpAlloc) {
		t.Fatalf("ForInitPerIterAddr must allocate per-iteration OpAlloc inside loop:\n%s", fnForAddr.String())
	}

	// 5. RangePerIterClosure: range k, v must allocate OpHeapAlloc inside loop.
	fnRngClos := pkg.Func("example.com/loopvar.RangePerIterClosure")
	if !hasOpInLoop(fnRngClos, goir.OpHeapAlloc) {
		t.Fatalf("RangePerIterClosure must allocate per-iteration OpHeapAlloc inside loop:\n%s", fnRngClos.String())
	}

	// Run escape analysis pass and verify LoopLocalAddr & ForInitPerIterAddr
	// promote their loop-local OpAlloc to OpHeapAlloc inside the loop!
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{pkg.Summary()}, [32]byte{2})
	optPkg, err := opt.Run(pkg, facts, opt.Options{})
	if err != nil {
		t.Fatalf("opt.Run failed: %v", err)
	}
	if !hasOpInLoop(optPkg.Func("example.com/loopvar.LoopLocalAddr"), goir.OpHeapAlloc) {
		t.Fatalf("escape analysis must promote LoopLocalAddr loop OpAlloc to OpHeapAlloc:\n%s", optPkg.Func("example.com/loopvar.LoopLocalAddr").String())
	}
	if !hasOpInLoop(optPkg.Func("example.com/loopvar.ForInitPerIterAddr"), goir.OpHeapAlloc) {
		t.Fatalf("escape analysis must promote ForInitPerIterAddr loop OpAlloc to OpHeapAlloc:\n%s", optPkg.Func("example.com/loopvar.ForInitPerIterAddr").String())
	}
	verifyLowerClean(t, optPkg, nil)
}

func TestSelectNoDoubleRecvAndLowerAgreement(t *testing.T) {
	src := `package seltest

func SelectAll(a, b, c <-chan int, d chan<- int) int {
	select {
	case v := <-a:
		return v
	case v, ok := <-b:
		if !ok {
			return -1
		}
		return v
	case <-c:
		return 100
	case d <- 7:
		return 7
	}
}

func SelectNonBlockDiscard(c <-chan int) int {
	select {
	case <-c:
		return 1
	default:
		return 0
	}
}

func SelectDefaultOnly() int {
	select {
	default:
		return 42
	}
}

func SelectForever() {
	select {}
}

func SelectInLoop(c1, c2 chan int, n int) int {
	sum := 0
	for i := 0; i < n; i++ {
		select {
		case v := <-c1:
			sum += v
		case c2 <- i:
		}
	}
	return sum
}
`
	pkg := buildFromSource(t, "example.com/seltest", src, nil, directive.ScopeUser, nil, nil)
	sum := pkg.Summary()

	for _, name := range []string{"SelectAll", "SelectNonBlockDiscard", "SelectDefaultOnly", "SelectForever"} {
		fn := pkg.Func("example.com/seltest." + name)
		if countOp(fn, goir.OpChanRecv) != 0 {
			t.Fatalf("%s must NOT emit any OpChanRecv after OpChanSelect:\n%s", name, fn.String())
		}
	}

	fnAll := pkg.Func("example.com/seltest.SelectAll")
	if countOp(fnAll, goir.OpChanSelect) != 1 {
		t.Fatalf("expected exactly 1 OpChanSelect in SelectAll:\n%s", fnAll.String())
	}
	// Verify OpChanSelect passes (cas0, ncases) and returns (int, bool, mem).
	for bi := range fnAll.NumBlocks() {
		b := fnAll.BlockAt(bi)
		for vi := range b.NumValues() {
			v := fnAll.Value(b.ValueID(vi))
			if v.Op() != goir.OpChanSelect {
				continue
			}
			if v.NumArgs() != 2 {
				t.Fatalf("OpChanSelect args = %d, want 2 (cas0, ncases)", v.NumArgs())
			}
			if !v.Type().IsTuple() || v.Type().NumTupleElems() != 3 ||
				v.Type().TupleElem(0).Kind() != goir.TypeInt ||
				v.Type().TupleElem(1).Kind() != goir.TypeBool {
				t.Fatalf("OpChanSelect result tuple = %s, want (int, bool, mem)", v.Type())
			}
		}
	}

	if s, _ := sum.Func("example.com/seltest.SelectAll"); !s.LocalSuspend {
		t.Fatal("SelectAll must have LocalSuspend=true")
	}
	if s, _ := sum.Func("example.com/seltest.SelectNonBlockDiscard"); s.LocalSuspend {
		t.Fatal("SelectNonBlockDiscard must have LocalSuspend=false")
	}

	// Verify loop-local select lazily allocates its descriptor buffer once on
	// first execution (0 OpAlloc in entry b0, 1 guarded lazy OpAlloc) and
	// emits post-select OpMemZero in each case arm to release payload pointers.
	fnLoop := pkg.Func("example.com/seltest.SelectInLoop")
	allocBlks := 0
	memZeroCount := 0
	for bi := range fnLoop.NumBlocks() {
		b := fnLoop.BlockAt(bi)
		for vi := range b.NumValues() {
			v := fnLoop.Value(b.ValueID(vi))
			if v.Op() == goir.OpAlloc {
				if bi == 0 {
					t.Fatalf("SelectInLoop eagerly allocated descriptor in entry b0:\n%s", fnLoop.String())
				}
				allocBlks++
			}
			if v.Op() == goir.OpMemZero {
				memZeroCount++
			}
		}
	}
	if allocBlks != 1 {
		t.Fatalf("SelectInLoop OpAlloc count = %d, want 1 lazy-init block:\n%s", allocBlks, fnLoop.String())
	}
	// 1 OpMemZero in lazy alloc block + 2 post-select OpMemZero (one per case arm).
	if memZeroCount != 3 {
		t.Fatalf("SelectInLoop OpMemZero count = %d, want 3:\n%s", memZeroCount, fnLoop.String())
	}
	verifyLowerClean(t, pkg, nil)
}

func TestRangeOverFuncAndArrayCopy(t *testing.T) {
	src := `package rfunc

func Range0(seq func(func() bool)) int {
	n := 0
	for range seq {
		n++
		if n > 3 {
			break
		}
	}
	return n
}

func Range1Return(seq func(func(int) bool)) int {
	sum := 0
	for x := range seq {
		if x < 0 {
			continue
		}
		if x > 100 {
			return x
		}
		sum += x
	}
	return sum
}

func Range2NamedReturn(seq func(func(int, string) bool)) (res int) {
	for k, v := range seq {
		if k == 0 {
			res = len(v)
			return
		}
		res += k
	}
	return res
}

func RangeOuterLabel(seq func(func(int) bool)) int {
	total := 0
outer:
	for i := 0; i < 3; i++ {
		for x := range seq {
			if x == 9 {
				break outer
			}
			if x == 5 {
				continue outer
			}
			if x == 7 {
				goto done
			}
			total += x
		}
	}
done:
	return total
}

func RangeGeneric[T ~int](seq func(func(T) bool)) T {
	var acc T
	for v := range seq {
		acc += v
	}
	return acc
}

func UseGenericIter(seq func(func(int) bool)) int {
	return RangeGeneric(seq)
}

func RangeArrayValueCopies(a [3]int) int {
	sum := 0
	for i, v := range a {
		a[2] = 999
		sum += i + v
	}
	return sum
}
`
	pkg := buildFromSource(t, "example.com/rfunc", src, nil, directive.ScopeUser, nil, nil)

	for _, wantSym := range []string{
		"example.com/rfunc.Range0$rangefunc1",
		"example.com/rfunc.Range1Return$rangefunc1",
		"example.com/rfunc.Range2NamedReturn$rangefunc1",
		"example.com/rfunc.RangeOuterLabel$rangefunc1",
		"example.com/rfunc.RangeGeneric[int]$rangefunc1",
	} {
		fn := pkg.Func(wantSym)
		if !fn.IsDefined() {
			t.Fatalf("missing synthesized range-over-func callback %q", wantSym)
		}
		if fn.Sig().NumResults() != 1 || fn.Sig().Result(0).Kind() != goir.TypeBool {
			t.Fatalf("%s sig results mismatch: %s", wantSym, fn.Sig())
		}
	}

	// RangeArrayValueCopies must allocate a copy of [3]int for ranging (not alias param a directly).
	fnArr := pkg.Func("example.com/rfunc.RangeArrayValueCopies")
	arrAllocs := 0
	for bi := range fnArr.NumBlocks() {
		b := fnArr.BlockAt(bi)
		for vi := range b.NumValues() {
			v := fnArr.Value(b.ValueID(vi))
			if v.Op() == goir.OpAlloc && pkg.Type(v.AuxType()).Kind() == goir.TypeArray {
				arrAllocs++
			}
		}
	}
	// At least 2 [3]int allocs: 1 for param slot `a`, 1 for the value copy used by range.
	if arrAllocs < 2 {
		t.Fatalf("expected array copy OpAlloc in RangeArrayValueCopies (got %d):\n%s", arrAllocs, fnArr.String())
	}

	verifyLowerClean(t, pkg, nil)
}

func TestThreeIndexSliceBoundsCheck(t *testing.T) {
	src := `package slice3

func TwoIdx(s []int, lo, hi int) []int {
	return s[lo:hi]
}

func ThreeIdxSlice(s []int, lo, hi, mx int) []int {
	return s[lo:hi:mx]
}

func ThreeIdxArray(a [8]int, lo, hi, mx int) []int {
	return a[lo:hi:mx]
}

func ThreeIdxPtrArray(p *[8]int, lo, hi, mx int) []int {
	return p[lo:hi:mx]
}
`
	pkg := buildFromSource(t, "example.com/slice3", src, nil, directive.ScopeUser, nil, nil)

	if got := countOp(pkg.Func("example.com/slice3.TwoIdx"), goir.OpSliceBoundsCheck); got != 1 {
		t.Fatalf("TwoIdx OpSliceBoundsCheck count = %d, want 1", got)
	}
	for _, name := range []string{"ThreeIdxSlice", "ThreeIdxArray", "ThreeIdxPtrArray"} {
		fn := pkg.Func("example.com/slice3." + name)
		if got := countOp(fn, goir.OpSliceBoundsCheck); got != 2 {
			t.Fatalf("%s OpSliceBoundsCheck count = %d, want 2 (max<=cap and low<=high<=max):\n%s", name, got, fn.String())
		}
	}
	verifyLowerClean(t, pkg, nil)
}

func TestEmbeddedInterfaceMethodCalls(t *testing.T) {
	src := `package embiface

type Reader interface {
	Read([]byte) int
}

type ReadCloser interface {
	Reader
	Close() int
}

type Wrap struct {
	Reader
	Tag int
}

type WrapRC struct {
	ReadCloser
}

type Outer struct {
	*Wrap
}

func CallEmbedded(w Wrap, pw *Wrap, wrc WrapRC, o Outer, p []byte) int {
	n := w.Read(p) + pw.Read(p) + wrc.Read(p) + o.Read(p)
	mv := w.Read
	me := Wrap.Read
	defer w.Read(p)
	go pw.Read(p)
	return n + mv(p) + me(w, p)
}
`
	pkg := buildFromSource(t, "example.com/embiface", src, nil, directive.ScopeUser, nil, nil)
	fn := pkg.Func("example.com/embiface.CallEmbedded")

	// Direct calls w.Read, pw.Read, wrc.Read, o.Read must all emit OpIfaceCall (4 total).
	if got := countOp(fn, goir.OpIfaceCall); got != 4 {
		t.Fatalf("CallEmbedded OpIfaceCall count = %d, want 4:\n%s", got, fn.String())
	}
	// None of the embedded interface calls may lower as a bogus direct OpCall to Reader.Read.
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op() == goir.OpCall && (v.SymName() == "(example.com/embiface.Reader).Read" || v.SymName() == "example.com/embiface.Reader.Read") {
				t.Fatalf("embedded interface method erroneously lowered to concrete OpCall %q:\n%s", v.SymName(), fn.String())
			}
		}
	}
	// Synthesized method-value thunk, method-expr thunk, defer thunk, and go thunk must all use OpIfaceCall.
	for _, sym := range []string{
		"example.com/embiface.CallEmbedded$mval1",
		"(example.com/embiface.Wrap).Read$expr",
		"example.com/embiface.CallEmbedded$defer1",
		"example.com/embiface.CallEmbedded$go2",
	} {
		tf := pkg.Func(sym)
		if !tf.IsDefined() || countOp(tf, goir.OpIfaceCall) != 1 {
			t.Fatalf("expected thunk %q to emit OpIfaceCall:\n%s", sym, tf.String())
		}
	}
	verifyLowerClean(t, pkg, nil)
}

func TestGenericInterfaceSubstitution(t *testing.T) {
	src := `package geniface

type Getter[T any] interface {
	Get() T
}

func CallAnon[T any](g interface {
	Get() T
	Put(T)
}) T {
	v := g.Get()
	g.Put(v)
	return v
}

func CallNamed[T any](g Getter[T]) T {
	return g.Get()
}

func Use(gi interface {
	Get() int
	Put(int)
}, gs Getter[string]) (int, string) {
	return CallAnon[int](gi), CallNamed[string](gs)
}
`
	pkg := buildFromSource(t, "example.com/geniface", src, nil, directive.ScopeUser, nil, nil)

	fnInt := pkg.Func("example.com/geniface.CallAnon[int]")
	if !fnInt.IsDefined() {
		t.Fatal("missing CallAnon[int]")
	}
	if fnInt.Sig().NumResults() != 1 || fnInt.Sig().Result(0).Kind() != goir.TypeInt {
		t.Fatalf("CallAnon[int] result type = %s, want int", fnInt.Sig())
	}
	if countOp(fnInt, goir.OpIfaceCall) != 2 {
		t.Fatalf("CallAnon[int] OpIfaceCall count = %d, want 2:\n%s", countOp(fnInt, goir.OpIfaceCall), fnInt.String())
	}
	fnStr := pkg.Func("example.com/geniface.CallNamed[string]")
	if !fnStr.IsDefined() || fnStr.Sig().Result(0).Kind() != goir.TypeString {
		t.Fatalf("CallNamed[string] signature mismatch: %s", fnStr.Sig())
	}
	verifyLowerClean(t, pkg, nil)
}

func TestNonIntIndices64And32Bit(t *testing.T) {
	src := `package idxtest

type MyIdx uint16

func IndexAll(s []int, a [4]int, p *[4]int, str string, u8 uint8, i8 int8, u32 uint32, i64 int64, u64 uint64, mi MyIdx) int {
	x := s[u8] + s[i8] + s[u32] + s[i64] + s[u64] + s[mi]
	x += a[u8] + p[i8] + int(str[u8]) + int(str[mi])
	sub := s[u8:u32:u64]
	return x + len(sub)
}
`
	for _, tc := range []struct {
		goos, goarch string
	}{
		{"linux", "amd64"},
		{"linux", "386"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			pkg := buildFromSource(t, "example.com/idxtest", src, spec, directive.ScopeUser, nil, nil)
			fn := pkg.Func("example.com/idxtest.IndexAll")
			for bi := range fn.NumBlocks() {
				b := fn.BlockAt(bi)
				for vi := range b.NumValues() {
					v := fn.Value(b.ValueID(vi))
					switch v.Op() {
					case goir.OpBoundsCheck:
						k := v.Arg(0).Type().Kind()
						if k < goir.TypeInt8 || k > goir.TypeUintptr {
							t.Fatalf("%s: OpBoundsCheck index has non-integer type %s", tc.goarch, v.Arg(0).Type())
						}
					case goir.OpIndexAddr, goir.OpStringIndex:
						if v.Arg(1).Type().Kind() != goir.TypeInt {
							t.Fatalf("%s: %s index has type %s, want int", tc.goarch, v.Op(), v.Arg(1).Type())
						}
					case goir.OpSliceBoundsCheck:
						for ai := range v.NumArgs() {
							k := v.Arg(ai).Type().Kind()
							if k < goir.TypeInt8 || k > goir.TypeUintptr {
								t.Fatalf("%s: OpSliceBoundsCheck arg %d has non-integer type %s", tc.goarch, ai, v.Arg(ai).Type())
							}
						}
					}
				}
			}
			verifyLowerClean(t, pkg, spec)
		})
	}
}

func TestNestedFallthrough(t *testing.T) {
	src := `package falltest

func Nested(x int, cond bool) int {
	res := 0
	switch x {
	case 1:
		res = 1
		if cond {
			res = 10
			goto doFall
		}
		return res
	doFall:
		fallthrough
	case 2:
		res += 20
		if cond {
			goto lbl2
		}
		return res
	lbl2:
		fallthrough
	case 3:
		res += 300
	default:
		res = -1
	}
	return res
}

func NestedSwitches(a, b int, c bool) int {
	r := 0
	switch a {
	case 1:
		switch b {
		case 10:
			if c {
				goto innerFall
			}
			r += 1
			break
		innerFall:
			fallthrough
		case 20:
			r += 2
		}
		if c {
			goto outerFall
		}
		break
	outerFall:
		fallthrough
	case 2:
		r += 100
	}
	return r
}
`
	pkg := buildFromSource(t, "example.com/falltest", src, nil, directive.ScopeUser, nil, nil)
	fn := pkg.Func("example.com/falltest.Nested")

	// In Nested, case 2's body block must have an incoming edge from inside case 1's
	// labeled `fallthrough` block (not ONLY from the switch dispatcher).
	var swBlk goir.Block
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		if b.Kind() == goir.BlockSwitch {
			swBlk = b
			break
		}
	}
	if !swBlk.Valid() {
		t.Fatalf("expected BlockSwitch in Nested:\n%s", fn.String())
	}
	// Succ 2 is case 2 (Succ 0 = default, Succ 1 = case 1, Succ 2 = case 2, Succ 3 = case 3).
	case2Blk := fn.Block(swBlk.Succ(2))
	if case2Blk.NumPreds() < 2 {
		t.Fatalf("expected case 2 block to have >= 2 predecessors (switch + labeled fallthrough), got %d:\n%s", case2Blk.NumPreds(), fn.String())
	}
	case3Blk := fn.Block(swBlk.Succ(3))
	if case3Blk.NumPreds() < 2 {
		t.Fatalf("expected case 3 block to have >= 2 predecessors (switch + labeled fallthrough), got %d:\n%s", case3Blk.NumPreds(), fn.String())
	}
	verifyLowerClean(t, pkg, nil)
}
