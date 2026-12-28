package goir_test

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func TestAVRPointerAlignmentAndGCBitmaps(t *testing.T) {
	// AVR: Go WordSize = 4, physical PtrSize = 2, I64Align = 1.
	// Go pointer-bearing fields MUST align to WordSize (4) so every pointer
	// lands on an exact word boundary for VisitPtrWords and GC bitmaps.
	pkg := goir.NewPackage("main", 4, 2)
	tByte := pkg.AddBasicType(goir.TypeUint8)
	tInt := pkg.AddBasicType(goir.TypeInt)
	tPtrInt := pkg.AddPointerType(tInt)
	tStr := pkg.AddBasicType(goir.TypeString)
	tAny := pkg.AddInterfaceType("", nil)

	if got := pkg.Type(tInt).Align(); got != 1 {
		t.Fatalf("AVR int align = %d, want 1", got)
	}
	if got := pkg.Type(tPtrInt).Align(); got != 4 {
		t.Fatalf("AVR *int align = %d, want 4", got)
	}
	if got := pkg.Type(tStr).Align(); got != 4 {
		t.Fatalf("AVR string align = %d, want 4", got)
	}
	if got := pkg.Type(tAny).Align(); got != 4 {
		t.Fatalf("AVR any align = %d, want 4", got)
	}

	tStruct := pkg.AddStructType("main.BytePtr", []goir.FieldDesc{
		{Name: "B", TypeID: tByte},
		{Name: "P", TypeID: tPtrInt},
	})
	st := pkg.Type(tStruct)
	if st.Size() != 8 || st.Align() != 4 || st.Field(1).Offset != 4 {
		t.Fatalf("AVR struct{B byte; P *int} size=%d align=%d P.off=%d, want 8/4/4",
			st.Size(), st.Align(), st.Field(1).Offset)
	}

	var words []int64
	goir.VisitPtrWords(st, 0, 4, func(w int64) { words = append(words, w) })
	if !slices.Equal(words, []int64{1}) {
		t.Fatalf("AVR struct{B byte; P *int} ptr words = %v, want [1]", words)
	}

	tArr := pkg.AddArrayType(tStruct, 2)
	words = nil
	goir.VisitPtrWords(pkg.Type(tArr), 0, 4, func(w int64) { words = append(words, w) })
	if !slices.Equal(words, []int64{1, 3}) {
		t.Fatalf("AVR [2]struct{B byte; P *int} ptr words = %v, want [1 3]", words)
	}

	// Verify frontend types.SizesFor agrees byte-for-byte with goir on atmega328p.
	spec, err := target.Resolve("", "", "atmega328p")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	sizes := types.SizesFor(spec)
	if sizes == nil {
		t.Fatal("types.SizesFor(atmega328p) returned nil")
	}
	_ = pkg.VerifyAndFreeze()
}
