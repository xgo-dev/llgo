package types

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func TestRV32GoABILayoutUnchanged(t *testing.T) {
	spec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatal(err)
	}
	const src = `package rv32layout

import (
	"structs"
	"unsafe"
)

type Pair struct {
	P *int
	N int64
}

type PairRev struct {
	N int64
	P *int
}

type FloatPair struct {
	B byte
	F float64
}

type ComplexPair struct {
	B byte
	Z complex128
}

type Inner struct {
	B byte
	N int64
}

type Nested struct {
	B byte
	I Inner
}

type Zero struct {
	A byte
	Z struct{}
	N int64
}

type HostPair struct {
	_ structs.HostLayout
	P *int
	N int64
}

const (
	SzPair       = unsafe.Sizeof(Pair{})
	AlPair       = unsafe.Alignof(Pair{})
	OffPairN     = unsafe.Offsetof(Pair{}.N)
	SzPairRev    = unsafe.Sizeof(PairRev{})
	OffPairRevN  = unsafe.Offsetof(PairRev{}.N)
	OffPairRevP  = unsafe.Offsetof(PairRev{}.P)
	SzPairArr2   = unsafe.Sizeof([2]Pair{})
	OffArrElemN  = unsafe.Offsetof([2]Pair{}[1].N)
	SzFloatPair  = unsafe.Sizeof(FloatPair{})
	OffFloatPair = unsafe.Offsetof(FloatPair{}.F)
	SzComplex    = unsafe.Sizeof(ComplexPair{})
	OffComplex   = unsafe.Offsetof(ComplexPair{}.Z)
	SzNested     = unsafe.Sizeof(Nested{})
	OffNestedI   = unsafe.Offsetof(Nested{}.I)
	OffInnerN    = unsafe.Offsetof(Inner{}.N)
	SzZero       = unsafe.Sizeof(Zero{})
	OffZeroZ     = unsafe.Offsetof(Zero{}.Z)
	OffZeroN     = unsafe.Offsetof(Zero{}.N)
	SzHostPair   = unsafe.Sizeof(HostPair{})
	AlHostPair   = unsafe.Alignof(HostPair{})
	OffHostPairN = unsafe.Offsetof(HostPair{}.N)
)
`
	pkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, buildStdStubImporter(t, spec), "example.com/rv32layout", map[string]string{"layout.go": src})
	if err != nil {
		t.Fatalf("Check failed: %v (diags: %v)", err, pkg.Diagnostics())
	}
	want := map[string]int64{
		"SzPair":       12,
		"AlPair":       4,
		"OffPairN":     4,
		"SzPairRev":    12,
		"OffPairRevN":  0,
		"OffPairRevP":  8,
		"SzPairArr2":   24,
		"OffArrElemN":  4,
		"SzFloatPair":  12,
		"OffFloatPair": 4,
		"SzComplex":    20,
		"OffComplex":   4,
		"SzNested":     16,
		"OffNestedI":   4,
		"OffInnerN":    4,
		"SzZero":       12,
		"OffZeroZ":     1,
		"OffZeroN":     4,
		"SzHostPair":   16,
		"AlHostPair":   8,
		"OffHostPairN": 8,
	}
	for name, wantVal := range want {
		if got := constInt64(t, pkg, name); got != wantVal {
			t.Errorf("%s = %d, want %d (RV32 Go ABI must stay unchanged)", name, got, wantVal)
		}
	}
}
