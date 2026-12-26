package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
)

func TestBuildElidedPointerCompositeLiterals(t *testing.T) {
	src := `package lit

type Organ struct {
	Name   string
	Weight int
}

func MakeSlice() []*Organ {
	return []*Organ{
		{"brain", 1340},
		{"heart", 290},
		{},
	}
}

func MakeArray() [2]*Organ {
	return [2]*Organ{
		{"alpha", 10},
		{},
	}
}

func MakeMapVal() map[string]*Organ {
	return map[string]*Organ{
		"a": {"beta", 20},
		"b": {},
	}
}

func MakeMapKey() map[*Organ]int {
	return map[*Organ]int{
		{"gamma", 30}: 1,
	}
}

func MakeSliceOfArrayPtr() []*[2]int {
	return []*[2]int{
		{11, 22},
		{33, 44},
	}
}

func MakeSliceOfSlicePtr() []*[]int {
	return []*[]int{
		{1, 2},
	}
}
`
	pkg := buildFromSource(t, "example.com/lit", src, nil, directive.ScopeUser, nil, nil)

	wantHeapAllocs := map[string]int{
		"example.com/lit.MakeSlice":           3,
		"example.com/lit.MakeArray":           2,
		"example.com/lit.MakeMapVal":          2,
		"example.com/lit.MakeMapKey":          1,
		"example.com/lit.MakeSliceOfArrayPtr": 2,
		"example.com/lit.MakeSliceOfSlicePtr": 1,
	}
	for sym, want := range wantHeapAllocs {
		fn := pkg.Func(sym)
		if !fn.Valid() {
			t.Fatalf("missing function %s", sym)
		}
		if got := countOp(fn, goir.OpHeapAlloc); got != want {
			t.Fatalf("%s: OpHeapAlloc count = %d, want %d\n%s", sym, got, want, fn.String())
		}
		if got := countOp(fn, goir.OpConstNil); got != 0 {
			t.Fatalf("%s: elided pointer composite literal emitted OpConstNil (%d)\n%s", sym, got, fn.String())
		}
	}
}

func TestIsLocalPanicValueAndSummaryPureLeaf(t *testing.T) {
	src := `package panicleaf

import "unsafe"

func PureAdd(a, b int) int {
	return a + b
}

func PureDivConst(a int) int {
	return a / 2
}

func PureShiftConst(x uint64) uint64 {
	return x << 3
}

func PureShiftUnsigned(x uint64, u uint) uint64 {
	return x << u
}

func BoundsUint64(b []byte) uint64 {
	_ = b[7]
	return uint64(b[0])
}

func NilDeref(p *int) int {
	return *p
}

func DynamicDiv(a, b int) int {
	return a / b
}

func DynamicRem(a, b int) int {
	return a % b
}

func DynamicSignedShift(x uint64, n int) uint64 {
	return x << n
}

func SliceToArray(b []byte) [4]byte {
	return [4]byte(b)
}

func SliceToArrayPtr(b []byte) *[4]byte {
	return (*[4]byte)(b)
}

func UnsafeSlice(p *byte, n int) []byte {
	return unsafe.Slice(p, n)
}

func UnsafeString(p *byte, n int) string {
	return unsafe.String(p, n)
}

func PureIfaceEqNil(a any) bool {
	return a == nil
}

func PureIfaceNeNil(a any) bool {
	return nil != a
}

type blankIfaceStruct struct {
	_ any
	x int
}

func PureBlankIfaceStructEq(a, b blankIfaceStruct) bool {
	return a == b
}

func IfaceEqDiscard(a, b any) {
	_ = a == b
}

func IfaceNeDiscard(a, b any) {
	_ = a != b
}

type ifaceBox struct {
	v any
}

func StructIfaceEqDiscard(a, b ifaceBox) {
	_ = a == b
}

func ArrayIfaceEqDiscard(a, b [2]any) {
	_ = a == b
}
`
	pkg := buildFromSource(t, "example.com/panicleaf", src, nil, directive.ScopeUser, nil, nil)
	sum := pkg.Summary()
	if sum == nil {
		t.Fatal("missing RawSummary")
	}

	pureSyms := []string{
		"example.com/panicleaf.PureAdd",
		"example.com/panicleaf.PureDivConst",
		"example.com/panicleaf.PureShiftConst",
		"example.com/panicleaf.PureShiftUnsigned",
		"example.com/panicleaf.PureIfaceEqNil",
		"example.com/panicleaf.PureIfaceNeNil",
		"example.com/panicleaf.PureBlankIfaceStructEq",
	}
	for _, sym := range pureSyms {
		fs, ok := sum.Func(sym)
		if !ok {
			t.Fatalf("missing FuncSummary for %s", sym)
		}
		if fs.RuntimeInit&goir.UsesPanic != 0 {
			t.Fatalf("%s: unexpected UsesPanic flag: %+v", sym, fs)
		}
		if !fs.IsLocallyPureLeaf() {
			t.Fatalf("%s: expected IsLocallyPureLeaf() == true, got %+v", sym, fs)
		}
	}

	panickingSyms := []string{
		"example.com/panicleaf.BoundsUint64",
		"example.com/panicleaf.NilDeref",
		"example.com/panicleaf.DynamicDiv",
		"example.com/panicleaf.DynamicRem",
		"example.com/panicleaf.DynamicSignedShift",
		"example.com/panicleaf.SliceToArray",
		"example.com/panicleaf.SliceToArrayPtr",
		"example.com/panicleaf.UnsafeSlice",
		"example.com/panicleaf.UnsafeString",
		"example.com/panicleaf.IfaceEqDiscard",
		"example.com/panicleaf.IfaceNeDiscard",
		"example.com/panicleaf.StructIfaceEqDiscard",
		"example.com/panicleaf.ArrayIfaceEqDiscard",
	}
	for _, sym := range panickingSyms {
		fs, ok := sum.Func(sym)
		if !ok {
			t.Fatalf("missing FuncSummary for %s", sym)
		}
		if fs.RuntimeInit&goir.UsesPanic == 0 {
			t.Fatalf("%s: expected UsesPanic flag to be set, got %+v", sym, fs)
		}
		if fs.IsLocallyPureLeaf() {
			t.Fatalf("%s: panicking leaf must NOT have IsLocallyPureLeaf() == true: %+v", sym, fs)
		}
	}

	for _, tc := range []struct {
		sym string
		op  goir.Op
	}{
		{"example.com/panicleaf.IfaceEqDiscard", goir.OpCmpEQ},
		{"example.com/panicleaf.IfaceNeDiscard", goir.OpCmpNE},
		{"example.com/panicleaf.StructIfaceEqDiscard", goir.OpCmpEQ},
		{"example.com/panicleaf.ArrayIfaceEqDiscard", goir.OpCmpEQ},
	} {
		fn := pkg.Func(tc.sym)
		if !fn.Valid() {
			t.Fatalf("missing function %s", tc.sym)
		}
		if got := countOp(fn, tc.op); got != 1 {
			t.Fatalf("%s: discarded panicking %s must not be pruned (count=%d)\n%s", tc.sym, tc.op, got, fn.String())
		}
	}
}
