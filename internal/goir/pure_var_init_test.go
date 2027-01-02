package goir_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/goir/summary"
)

func TestPureVarInitPurityWhitelistAndOutlining(t *testing.T) {
	const src = `package purecheck

type Item struct {
	X int
}

func (it Item) Val() int  { return it.X }
func (it *Item) Ptr() int { return it.X }

type Stringer interface {
	String() string
}

type KeyWithIface struct {
	K any
}

func sideEffect() int     { return 7 }
func twoVals() (int, int) { return 1, 2 }
func id[T any](v T) T     { return v }
func pair[A, B any](a A, b B) A {
	return a
}

var (
	baseInt   int
	baseInt2  int
	baseUint  uint
	baseFloat float64
	baseF2    float64
	baseCplx  complex128
	baseBytes []byte
	baseSlice []int
	basePtr   *Item
	baseItem  Item
	baseIface Stringer
	baseAny   any
	baseAny2  any
	baseCh    chan int
)

// Pure dynamic single-var initializers (must outline to .init$v<N> with Pure=true).
var (
	PureMap = map[string]int{
		"a": 1, "b": 2, "c": 3, "d": 4, "e": 5, "f": 6,
	}
	PureNestedSliceMap = map[string][]Item{
		"a": {{X: 1}}, "b": {{X: 2}}, "c": {{X: 3}},
		"d": {{X: 4}}, "e": {{X: 5}}, "f": {{X: 6}},
	}
	PureMakeMap      = make(map[string]int)
	PureMakeMapHint  = make(map[string]int, 16)
	PureMakeSlice    = make([]int, 4)
	PureMakeSliceCap = make([]int, 4, 8)
	PureMakeChan     = make(chan int, 2)
	PureNewInt       = new(int)
	PureClosureMap   = map[string]func() int{
		"k": func() int { return sideEffect() },
	}
	PureBinAdd      = baseInt + 1
	PureDivConst    = baseInt / 2
	PureDivFloat    = baseFloat / baseF2
	PureShiftConst  = baseInt << 2
	PureShiftUint   = baseInt << baseUint
	PureCmpScalar   = baseInt == baseInt2
	PureCmpIfaceNil = baseAny == nil
	PureConvStr     = string(baseBytes)
	PureBuiltins    = len(baseBytes) + cap(baseBytes) + min(baseInt, 5) + max(baseInt, 5)
	PureComplex     = complex(baseFloat, 1.0)
	PureRealImag    = real(baseCplx) + imag(baseCplx)
	PureFieldSel    = baseItem.X
	PureMethodVal   = baseItem.Val
	PureGenericMap  = map[string]func(int) int{"id": id[int]}
	PureGenPairMap  = map[string]func(int, string) int{"p": pair[int, string]}
)

// Impure or potentially panicking initializers (must stay Pure=false and inline in pkg.init).
var (
	ImpureCall          = sideEffect()
	ImpureAppend        = append(baseSlice, 1)
	ImpureIndex         = baseSlice[0]
	ImpureSlice         = baseSlice[0:1]
	ImpureDeref         = *basePtr
	ImpureTypeAssert    = baseAny.(int)
	ImpureChanRecv      = <-baseCh
	ImpureIndirectSel   = basePtr.X
	ImpureIfaceMethodV  = baseIface.String
	ImpureIfaceKeyMap   = map[any]int{1: 2}
	ImpureStructIfaceK  = map[KeyWithIface]int{{K: 1}: 2}
	ImpureSliceToArr    = [2]int(baseSlice)
	ImpureSliceToArrPtr = (*[2]int)(baseSlice)
	ImpureDivVar        = baseInt / baseInt2
	ImpureRemVar        = baseInt % baseInt2
	ImpureSignedShift   = baseInt << baseInt2
	ImpureIfaceCmp      = baseAny == baseAny2
	ImpureMakeVarLen    = make([]int, baseInt)
	ImpureMultiA, ImpureMultiB = twoVals()
)

var (
	_ Stringer = (*badBlank)(nil)
	_          = baseSlice[0]
	_          = map[any]int{1: 2}
	_          = [2]int(baseSlice)
)

type badBlank struct{}

func (*badBlank) String() string { return "" }
`
	pkg := buildGoIRPkgFromSrc(t, "example.com/purecheck", src)
	sum := pkg.Summary()
	if sum == nil || sum.Reach == nil {
		t.Fatal("missing RawSummary.Reach")
	}

	stmtByDef := make(map[string]goir.InitStmtSummary)
	for _, st := range sum.Reach.InitStmts {
		for _, def := range st.Defines {
			stmtByDef[def] = st
		}
	}

	wantPureOutlined := []string{
		"PureMap", "PureNestedSliceMap", "PureMakeMap", "PureMakeMapHint",
		"PureMakeSlice", "PureMakeSliceCap", "PureMakeChan", "PureNewInt",
		"PureClosureMap", "PureBinAdd", "PureDivConst", "PureDivFloat",
		"PureShiftConst", "PureShiftUint", "PureCmpScalar", "PureCmpIfaceNil",
		"PureConvStr", "PureBuiltins", "PureComplex", "PureRealImag",
		"PureFieldSel", "PureMethodVal", "PureGenericMap", "PureGenPairMap",
	}
	for _, name := range wantPureOutlined {
		sym := "example.com/purecheck." + name
		st, ok := stmtByDef[sym]
		if !ok {
			t.Fatalf("missing InitStmt for %s", name)
		}
		if !st.Pure {
			t.Errorf("%s: got Pure=false, want Pure=true", name)
		}
		if !strings.HasPrefix(st.InitFuncSym, "example.com/purecheck.init$v") {
			t.Errorf("%s: got InitFuncSym=%q, want .init$v<N>", name, st.InitFuncSym)
		}
		if len(st.Refs) != 1 || st.Refs[0] != st.InitFuncSym {
			t.Errorf("%s: got Refs=%v, want [%s]", name, st.Refs, st.InitFuncSym)
		}
		if refs := sum.Reach.SymbolRefs[sym]; len(refs) != 0 {
			t.Errorf("%s: outlined pure var polluted Reach.SymbolRefs[%s]=%v", name, sym, refs)
		}
		helperFn := pkg.Func(st.InitFuncSym)
		if !helperFn.Valid() || !helperFn.IsDefined() {
			t.Errorf("%s: missing outlined helper func %s", name, st.InitFuncSym)
		}
		if !helperFn.SkipCrossPkgInline() {
			t.Errorf("%s: outlined helper %s must set PolicySkipCrossInl", name, st.InitFuncSym)
		}
		fs, ok := sum.Func(st.InitFuncSym)
		if !ok || fs.InlineCandidate || fs.IsRoot {
			t.Errorf("%s: unexpected FuncSummary for %s: ok=%v inl=%v root=%v", name, st.InitFuncSym, ok, fs.InlineCandidate, fs.IsRoot)
		}
	}

	wantImpure := []string{
		"ImpureCall", "ImpureAppend", "ImpureIndex", "ImpureSlice",
		"ImpureDeref", "ImpureTypeAssert", "ImpureChanRecv",
		"ImpureIndirectSel", "ImpureIfaceMethodV", "ImpureIfaceKeyMap",
		"ImpureStructIfaceK", "ImpureSliceToArr", "ImpureSliceToArrPtr",
		"ImpureDivVar", "ImpureRemVar", "ImpureSignedShift",
		"ImpureIfaceCmp", "ImpureMakeVarLen", "ImpureMultiA", "ImpureMultiB",
	}
	for _, name := range wantImpure {
		sym := "example.com/purecheck." + name
		st, ok := stmtByDef[sym]
		if !ok {
			t.Fatalf("missing InitStmt for %s", name)
		}
		if st.Pure {
			t.Errorf("%s: got Pure=true, want Pure=false", name)
		}
		if st.InitFuncSym != "" {
			t.Errorf("%s: impure var must not outline, got InitFuncSym=%q", name, st.InitFuncSym)
		}
	}

	// Verify blank inits: 1 trivial pure blank (_ Stringer = (*badBlank)(nil))
	// and 3 impure potentially-panicking blanks.
	pureBlanks, impureBlanks := 0, 0
	for _, st := range sum.Reach.InitStmts {
		if len(st.Defines) != 0 {
			continue
		}
		if st.Pure {
			pureBlanks++
		} else {
			impureBlanks++
		}
	}
	if pureBlanks != 1 || impureBlanks != 3 {
		t.Fatalf("blank init counts = (pure=%d, impure=%d), want (1, 3)", pureBlanks, impureBlanks)
	}

	// Verify RawSummary binary codec + digest preserve InitFuncSym cleanly.
	raw, err := summary.Encode(sum)
	if err != nil {
		t.Fatalf("summary.Encode: %v", err)
	}
	dec, err := summary.Decode(raw)
	if err != nil {
		t.Fatalf("summary.Decode: %v", err)
	}
	if dec.Digest() != sum.Digest() {
		t.Fatalf("decoded digest mismatch after InitFuncSym round-trip")
	}
}
