package gotest

import (
	"testing"
	"unsafe"
)

type resultAddrPair struct{ Lo, Hi uint64 }

//go:noinline
func resultAddrPut(p *resultAddrPair, x uint64) { p.Hi = x }

//go:noinline
func resultAddrPointerBranch(op int, x uint64) (r resultAddrPair) {
	if op == 0 {
		return resultAddrPair{Lo: x}
	}
	resultAddrPut(&r, x)
	return r
}

var resultAddrSaved *resultAddrPair

//go:noinline
func resultAddrEscaping(x uint64) (r resultAddrPair) {
	resultAddrSaved = &r
	resultAddrPut(&r, x)
	return
}

func resultAddrDeferred(x uint64) (r resultAddrPair) {
	defer resultAddrPut(&r, x)
	return
}

func TestNamedResultAddressEscapeAndDefer(t *testing.T) {
	if r := resultAddrPointerBranch(0, 17); r.Lo != 17 || r.Hi != 0 {
		t.Fatalf("pointerBranch(0) = %+v, want {17 0}", r)
	}
	if r := resultAddrPointerBranch(1, 17); r.Lo != 0 || r.Hi != 17 {
		t.Fatalf("pointerBranch(1) = %+v, want {0 17}", r)
	}
	if r := resultAddrDeferred(23); r.Lo != 0 || r.Hi != 23 {
		t.Fatalf("deferred(23) = %+v, want {0 23}", r)
	}
	var retained []*resultAddrPair
	for i := uint64(0); i < 32; i++ {
		resultAddrEscaping(i)
		retained = append(retained, resultAddrSaved)
	}
	var sum uint64
	for _, p := range retained {
		sum += p.Hi
	}
	if sum != 31*32/2 {
		t.Fatalf("escaping retained sum = %d, want %d", sum, 31*32/2)
	}
}

type staticMapSymbol struct {
	Name string
	Kind int8
	Ver  int8
	Sig  string
}

var staticMapTable = map[string][]staticMapSymbol{
	"fmt": {
		{"Println", 1, 0, "func()"},
		{"Printf", 1, 0, "func()"},
	},
	"os": {
		{"Exit", 1, 0, "func(int)"},
	},
}

var staticMapEmpty = map[string][]int{
	"empty": {},
}

var staticMapDynamicValue = map[string][]int{
	"dynamic": make([]int, 1),
}

var staticMapDynamicKeyName = "dynamic-key"
var staticMapDynamicKey = map[string][]int{
	staticMapDynamicKeyName: {1},
}

var staticMapReassigned = map[string][]int{
	"first": {1},
}

func init() {
	staticMapReassigned = map[string][]int{"second": {2}}
}

func TestStaticMapOfSlicesGlobals(t *testing.T) {
	if staticMapTable["fmt"][0].Name != "Println" || staticMapTable["fmt"][1].Name != "Printf" || staticMapTable["os"][0].Name != "Exit" {
		t.Fatalf("unexpected staticMapTable: %+v", staticMapTable)
	}
	orig := staticMapTable["fmt"][0].Name
	defer func() { staticMapTable["fmt"][0].Name = orig }()
	staticMapTable["fmt"][0].Name = "mut"
	if staticMapTable["fmt"][0].Name != "mut" {
		t.Fatalf("mutated slice element = %q, want mut", staticMapTable["fmt"][0].Name)
	}
	if len(staticMapEmpty["empty"]) != 0 {
		t.Fatalf("empty len = %d, want 0", len(staticMapEmpty["empty"]))
	}
	if staticMapDynamicValue["dynamic"][0] != 0 {
		t.Fatalf("dynamicValue[0] = %d, want 0", staticMapDynamicValue["dynamic"][0])
	}
	if staticMapDynamicKey[staticMapDynamicKeyName][0] != 1 {
		t.Fatalf("dynamicKey[0] = %d, want 1", staticMapDynamicKey[staticMapDynamicKeyName][0])
	}
	if staticMapReassigned["second"][0] != 2 {
		t.Fatalf("reassigned[second][0] = %d, want 2", staticMapReassigned["second"][0])
	}
}

var staticBoxAddressBuf [16]byte

//go:noinline
func staticBoxAddressOne() any { return uintptr(unsafe.Pointer(&staticBoxAddressBuf[1])) }

//go:noinline
func staticBoxAddressEight() any {
	return uintptr(unsafe.Pointer(&(*[2]uint64)(unsafe.Pointer(&staticBoxAddressBuf))[1]))
}

type staticBoxIface interface{ M() int }
type staticBoxInt int

func (t staticBoxInt) M() int { return int(t) + 1 }

func staticBoxConst() any { return int64(42) }

//go:noinline
func staticBoxNulString() any { return "\x00" }

func staticBoxTwoStrings() (any, any) {
	return "aaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbb"
}

var staticBoxFirstArray, staticBoxSecondArray [1]int
var staticBoxFirstBytes, staticBoxSecondBytes [1]byte
var staticBoxFirstNonzero = [1]byte{1}
var staticBoxSecondNonzero = [1]byte{1}

//go:noinline
func staticBoxFirstSlice() any { return staticBoxFirstArray[:] }

//go:noinline
func staticBoxSecondSlice() any { return staticBoxSecondArray[:] }

//go:noinline
func staticBoxFirstByteSlice() any { return staticBoxFirstBytes[:] }

//go:noinline
func staticBoxSecondByteSlice() any { return staticBoxSecondBytes[:] }

//go:noinline
func staticBoxFirstNonzeroSlice() any { return staticBoxFirstNonzero[:] }

//go:noinline
func staticBoxSecondNonzeroSlice() any { return staticBoxSecondNonzero[:] }

func TestStaticInterfaceBoxIdentity(t *testing.T) {
	one, eight := staticBoxAddressOne().(uintptr), staticBoxAddressEight().(uintptr)
	if eight-one != 7 || one == eight {
		t.Fatalf("GEP source element types shared an iface box: one=%#x eight=%#x", one, eight)
	}
	if v := staticBoxConst(); v.(int64) != 42 || v != any(int64(42)) {
		t.Fatalf("const int64 iface box mismatch: %v", v)
	}
	if len(staticBoxNulString().(string)) != 1 {
		t.Fatal("NUL string box lost length")
	}
	var i staticBoxIface = staticBoxInt(41)
	if i.M() != 42 {
		t.Fatalf("i.M() = %d, want 42", i.M())
	}
	a, b := staticBoxTwoStrings()
	if a.(string) == b.(string) {
		t.Fatal("same-length string boxes collided")
	}

	staticBoxFirstArray[0], staticBoxSecondArray[0] = 0, 0
	x, y := staticBoxFirstSlice().([]int), staticBoxSecondSlice().([]int)
	y[0] = 7
	if staticBoxFirstArray[0] != 0 || staticBoxSecondArray[0] != 7 || x[0] != 0 || &x[0] == &y[0] {
		t.Fatal("distinct global slice backing arrays shared an iface box")
	}

	staticBoxFirstBytes[0], staticBoxSecondBytes[0] = 0, 0
	bx, by := staticBoxFirstByteSlice().([]byte), staticBoxSecondByteSlice().([]byte)
	by[0] = 7
	if staticBoxFirstBytes[0] != 0 || staticBoxSecondBytes[0] != 7 || bx[0] != 0 || &bx[0] == &by[0] {
		t.Fatal("distinct zero byte-array globals shared an iface box")
	}

	staticBoxFirstNonzero[0], staticBoxSecondNonzero[0] = 1, 1
	nx, ny := staticBoxFirstNonzeroSlice().([]byte), staticBoxSecondNonzeroSlice().([]byte)
	ny[0] = 7
	if staticBoxFirstNonzero[0] != 1 || staticBoxSecondNonzero[0] != 7 || nx[0] != 1 || &nx[0] == &ny[0] {
		t.Fatal("distinct nonzero byte-array globals shared an iface box")
	}
}
