package types

import (
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
)

func TestNilSafeStdlibTypeAndObjectHandles(t *testing.T) {
	var pkg Package

	// Missing/nil inputs return nil, and all getter methods remain nil-receiver safe.
	if h := pkg.Type(nil); h != nil {
		t.Fatalf("pkg.Type(nil) = %v, want nil", h)
	}
	if pkg.Type(nil).HasHostLayout() || pkg.Type(nil).IsNativeFunc() || pkg.Type(nil).GoType() != nil {
		t.Fatal("nil *Type methods must be safe and return zero values")
	}
	if off, ok := pkg.Type(nil).FieldOffset(0); ok || off != 0 {
		t.Fatalf("pkg.Type(nil).FieldOffset(0) = (%d, %v), want (0, false)", off, ok)
	}
	if oh := pkg.Object(nil); oh != nil {
		t.Fatalf("pkg.Object(nil) = %v, want nil", oh)
	}
	if oh := pkg.Object(nil); oh.Name() != "" || oh.GoObject() != nil || oh.Type() != nil || oh.IsTLS() {
		t.Fatal("nil *Object methods must be safe and return zero values without panicking")
	}

	// Valid unregistered stdlib Type & Object preserve GoType() and Object.Type().
	intType := gotypes.Typ[gotypes.Int]
	h := pkg.Type(intType)
	if h == nil || h.GoType() != intType || h.HasHostLayout() || h.IsNativeFunc() {
		t.Fatalf("unexpected Type handle for stdlib int: %+v", h)
	}
	if off, ok := h.FieldOffset(0); ok || off != 0 {
		t.Fatalf("non-struct FieldOffset(0) = (%d, %v), want (0, false)", off, ok)
	}

	// Valid struct Type with LayoutInfo reports exact offsets (including 0) with ok == true.
	st := gotypes.NewStruct([]*gotypes.Var{
		gotypes.NewField(0, nil, "a", intType, false),
		gotypes.NewField(0, nil, "b", intType, false),
	}, nil)
	pkg.typesMap = map[gotypes.Type]*Type{
		st: {
			raw:        st,
			hostLayout: true,
			layout:     LayoutInfo{Size: 16, Align: 8, HostLayout: true, FieldOffsets: []int64{0, 8}},
			pkg:        &pkg,
		},
	}
	if off, ok := pkg.Type(st).FieldOffset(0); !ok || off != 0 {
		t.Fatalf("struct FieldOffset(0) = (%d, %v), want (0, true)", off, ok)
	}
	if off, ok := pkg.Type(st).FieldOffset(1); !ok || off != 8 {
		t.Fatalf("struct FieldOffset(1) = (%d, %v), want (8, true)", off, ok)
	}
	if off, ok := pkg.Type(st).FieldOffset(2); ok || off != 0 {
		t.Fatalf("out-of-range FieldOffset(2) = (%d, %v), want (0, false)", off, ok)
	}
	// Mutating the returned LayoutInfo.FieldOffsets slice or overwriting *pkg.Type(st)
	// must not corrupt the frozen Package type map.
	li := pkg.Type(st).Layout()
	li.FieldOffsets[1] = 999
	*pkg.Type(st) = *pkg.Type(intType)
	if off, ok := pkg.Type(st).FieldOffset(1); !ok || off != 8 {
		t.Fatalf("mutating Layout()/Type handle corrupted frozen Type: got (%d, %v), want (8, true)", off, ok)
	}
	if !pkg.Type(st).HasHostLayout() {
		t.Fatal("overwriting *pkg.Type(st) corrupted frozen Package typesMap")
	}

	varObj := gotypes.NewVar(0, nil, "x", intType)
	oh := pkg.Object(varObj)
	if oh == nil || oh.GoObject() != varObj || oh.Name() != "x" || oh.IsTLS() || oh.IsGLS() || oh.IsNonBlocking() {
		t.Fatalf("unexpected Object handle for stdlib var: %+v", oh)
	}
	if oh.Type() == nil || oh.Type().GoType() != intType {
		t.Fatalf("unregistered valid *gotypes.Var must preserve its stdlib Type(): got %+v", oh.Type())
	}
	if _, ok := oh.LinkSpec(); ok {
		t.Fatal("expected LinkSpec() ok == false for plain stdlib var")
	}

	// Registered Object handles must isolate BOTH *obj.Type() and LinkSpec().LLVMIntrinsic.ImmArgIdx,
	// and Package.ExportData()/Diagnostics() must isolate backing slices from caller mutation.
	regFnObj := gotypes.NewFunc(0, nil, "fshl", gotypes.NewSignatureType(nil, nil, nil, nil, nil, false))
	pkg.objectsMap = map[gotypes.Object]*Object{
		regFnObj: {
			raw: regFnObj,
			typ: &Type{
				raw:        st,
				hostLayout: true,
				layout:     LayoutInfo{Size: 16, Align: 8, HostLayout: true, FieldOffsets: []int64{0, 8}},
				pkg:        &pkg,
			},
			hasLink: true,
			link: LinkSpec{
				Origin:    directive.LinkOriginLLVM,
				TargetSym: "llvm.fshl.i32",
				LLVMIntrinsic: &directive.LLVMIntrinsicSpec{
					FullName:  "llvm.fshl.i32",
					BaseName:  "llvm.fshl",
					ImmArgIdx: []int{2},
				},
			},
		},
	}
	pkg.exportData = []byte{0xAA, 0xBB}
	pkg.diags = []diag.Diagnostic{{Code: "LLGO0101", Message: "original"}}

	*pkg.Object(regFnObj).Type() = Type{}
	if got := pkg.Object(regFnObj).Type(); got == nil || got.GoType() != st || !got.HasHostLayout() {
		t.Fatalf("overwriting *pkg.Object(obj).Type() corrupted frozen Object: got %+v", got)
	}

	ls, ok := pkg.Object(regFnObj).LinkSpec()
	if !ok || ls.LLVMIntrinsic == nil || len(ls.LLVMIntrinsic.ImmArgIdx) != 1 || ls.LLVMIntrinsic.ImmArgIdx[0] != 2 {
		t.Fatalf("unexpected LinkSpec: %+v ok=%v", ls, ok)
	}
	ls.LLVMIntrinsic.FullName = "corrupted"
	ls.LLVMIntrinsic.ImmArgIdx[0] = 99
	ls2, ok := pkg.Object(regFnObj).LinkSpec()
	if !ok || ls2.LLVMIntrinsic.FullName != "llvm.fshl.i32" || ls2.LLVMIntrinsic.ImmArgIdx[0] != 2 {
		t.Fatalf("mutating LinkSpec().LLVMIntrinsic corrupted frozen Object: got %+v", ls2.LLVMIntrinsic)
	}

	ed := pkg.ExportData()
	ed[0] = 0x00
	if pkg.ExportData()[0] != 0xAA {
		t.Fatalf("mutating ExportData() corrupted frozen Package: got %#x", pkg.ExportData()[0])
	}
	ds := pkg.Diagnostics()
	ds[0].Message = "hacked"
	if pkg.Diagnostics()[0].Message != "original" {
		t.Fatalf("mutating Diagnostics() corrupted frozen Package: got %q", pkg.Diagnostics()[0].Message)
	}
}
