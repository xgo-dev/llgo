package types

import (
	gotypes "go/types"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func TestTargetABILayoutsAcrossArchitectures(t *testing.T) {
	cases := []struct {
		goos, goarch    string
		gcArch          string
		wantWord        int64
		wantPtr         int64
		wantI64Align    int64
		wantHostI64Algn int64
	}{
		{"darwin", "arm64", "arm64", 8, 8, 8, 8},
		{"linux", "amd64", "amd64", 8, 8, 8, 8},
		{"linux", "386", "386", 4, 4, 4, 4},
		{"linux", "arm", "arm", 4, 4, 4, 8},
		{"windows", "386", "386", 4, 4, 4, 8},
		{"wasip1", "wasm", "wasm", 8, 4, 8, 8},
	}

	const src = `package layoutcheck

import (
	"my/pkg"
	"structs"
	"sync/atomic"
	"unsafe"
)

//llgo:cdecl
type CFunc func(int32) int32

type CFuncAlias = CFunc

type FnByte struct {
	F func()
	B byte
}

type CFnByte struct {
	F CFunc
	B byte
}

type ByteI64 struct {
	B byte
	V int64
}

type HostByteI64 struct {
	_ structs.HostLayout
	B byte
	V int64
}

type HLAlias = structs.HostLayout
type HLDef structs.HostLayout
type HLMarker struct {
	_ structs.HostLayout
}

type HostViaAlias struct {
	_ HLAlias
	B byte
	V int64
}

type HostViaDef struct {
	_ HLDef
	B byte
	V int64
}

type HostViaMarker struct {
	_ HLMarker
	B byte
	V int64
}

type HostViaEmbeddedHL struct {
	structs.HostLayout
	B byte
	V int64
}

type HostViaEmbeddedMarker struct {
	HLMarker
	B byte
	V int64
}

type OuterEmbeddingHost struct {
	HostByteI64
	C byte
	D int64
}

type NonHostContainingHost struct {
	Inner HostByteI64
	Tag   byte
}

type FakeHost struct {
	_ pkg.HostLayout
	B byte
	V int64
}

type HostGeneric[T any] struct {
	_ structs.HostLayout
	B byte
	V T
}

var GenericInst HostGeneric[int64]

type ByteAtomicInt64 struct {
	B byte
	A atomic.Int64
}

type TrailAlign64 struct {
	I int32
	_ atomic.Align64ForTest
}

type ByteFakeAtomic struct {
	B byte
	A pkg.FakeInt64
}

type TrailZero struct {
	I int32
	Z struct{}
}

const (
	SzFunc       = unsafe.Sizeof((func())(nil))
	AlFunc       = unsafe.Alignof((func())(nil))
	SzCFunc      = unsafe.Sizeof(CFunc(nil))
	AlCFunc      = unsafe.Alignof(CFunc(nil))
	SzCFuncAlias = unsafe.Sizeof(CFuncAlias(nil))
	SzSlice      = unsafe.Sizeof([]int(nil))
	SzString     = unsafe.Sizeof("")
	SzIface      = unsafe.Sizeof((any)(nil))
	SzMap        = unsafe.Sizeof((map[int]int)(nil))
	SzChan       = unsafe.Sizeof((chan int)(nil))

	SzFnByte  = unsafe.Sizeof(FnByte{})
	OffFnB    = unsafe.Offsetof(FnByte{}.B)
	SzCFnByte = unsafe.Sizeof(CFnByte{})
	OffCFnB   = unsafe.Offsetof(CFnByte{}.B)

	SzByteI64     = unsafe.Sizeof(ByteI64{})
	OffByteI64V   = unsafe.Offsetof(ByteI64{}.V)
	SzHostByteI64 = unsafe.Sizeof(HostByteI64{})
	AlHostByteI64 = unsafe.Alignof(HostByteI64{})
	OffHostV      = unsafe.Offsetof(HostByteI64{}.V)
	OffOuterEmbD  = unsafe.Offsetof(OuterEmbeddingHost{}.D)

	SzByteAtomic  = unsafe.Sizeof(ByteAtomicInt64{})
	AlByteAtomic  = unsafe.Alignof(ByteAtomicInt64{})
	OffByteAtomic = unsafe.Offsetof(ByteAtomicInt64{}.A)

	SzTrailAlign64  = unsafe.Sizeof(TrailAlign64{})
	AlTrailAlign64  = unsafe.Alignof(TrailAlign64{})
	SzByteFakeAtom  = unsafe.Sizeof(ByteFakeAtomic{})
	OffByteFakeAtom = unsafe.Offsetof(ByteFakeAtomic{}.A)
	SzTrailZero     = unsafe.Sizeof(TrailZero{})
)
`

	for _, tc := range cases {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s, %s): %v", tc.goos, tc.goarch, err)
			}
			imp := buildStdStubImporter(t, spec)
			pkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, imp, "example.com/layoutcheck", map[string]string{
				"layout.go": src,
			})
			if err != nil {
				t.Fatalf("Check failed: %v (diags: %v)", err, pkg.Diagnostics())
			}

			gcSizes := gotypes.SizesFor("gc", tc.gcArch)

			// 1. Ordinary Go func = 1-word *funcval, slices=3w, strings=2w, ifaces=2w, map/chan=1w.
			if got := constInt64(t, pkg, "SzFunc"); got != tc.wantWord {
				t.Fatalf("unsafe.Sizeof(func()) = %d, want %d", got, tc.wantWord)
			}
			if got := constInt64(t, pkg, "AlFunc"); got != tc.wantWord {
				t.Fatalf("unsafe.Alignof(func()) = %d, want %d", got, tc.wantWord)
			}
			if got := constInt64(t, pkg, "SzSlice"); got != 3*tc.wantWord {
				t.Fatalf("unsafe.Sizeof([]int) = %d, want %d", got, 3*tc.wantWord)
			}
			if got := constInt64(t, pkg, "SzString"); got != 2*tc.wantWord {
				t.Fatalf("unsafe.Sizeof(string) = %d, want %d", got, 2*tc.wantWord)
			}
			if got := constInt64(t, pkg, "SzIface"); got != 2*tc.wantWord {
				t.Fatalf("unsafe.Sizeof(any) = %d, want %d", got, 2*tc.wantWord)
			}
			if got := constInt64(t, pkg, "SzMap"); got != tc.wantWord {
				t.Fatalf("unsafe.Sizeof(map) = %d, want %d", got, tc.wantWord)
			}
			if got := constInt64(t, pkg, "SzChan"); got != tc.wantWord {
				t.Fatalf("unsafe.Sizeof(chan) = %d, want %d", got, tc.wantWord)
			}

			// 2. Native cdecl function pointer = 1 physical pointer word (4 on wasm32 vs 8 for Go func!).
			if got := constInt64(t, pkg, "SzCFunc"); got != tc.wantPtr {
				t.Fatalf("unsafe.Sizeof(CFunc) = %d, want %d", got, tc.wantPtr)
			}
			if got := constInt64(t, pkg, "AlCFunc"); got != tc.wantPtr {
				t.Fatalf("unsafe.Alignof(CFunc) = %d, want %d", got, tc.wantPtr)
			}
			if got := constInt64(t, pkg, "SzCFuncAlias"); got != tc.wantPtr {
				t.Fatalf("unsafe.Sizeof(CFuncAlias) = %d, want %d", got, tc.wantPtr)
			}
			cfuncObj := pkg.Lookup("CFunc")
			if cfuncObj == nil || cfuncObj.Type().CallConv() != directive.CallConvCdecl || !cfuncObj.Type().IsNativeFunc() {
				t.Fatalf("CFunc handle mismatch: %+v", cfuncObj.Type())
			}
			if cfuncObj.Type().Size() != tc.wantPtr || cfuncObj.Type().Align() != tc.wantPtr {
				t.Fatalf("CFunc Layout = (%d, %d), want (%d, %d)", cfuncObj.Type().Size(), cfuncObj.Type().Align(), tc.wantPtr, tc.wantPtr)
			}
			cfuncAliasObj := pkg.Lookup("CFuncAlias")
			if cfuncAliasObj.Type().CallConv() != directive.CallConvCdecl || cfuncAliasObj.Type().Size() != tc.wantPtr {
				t.Fatalf("CFuncAlias handle mismatch: cc=%v size=%d", cfuncAliasObj.Type().CallConv(), cfuncAliasObj.Type().Size())
			}

			// 3. struct { F func(); B byte } vs struct { F CFunc; B byte }
			if got, want := constInt64(t, pkg, "SzFnByte"), 2*tc.wantWord; got != want {
				t.Fatalf("Sizeof(FnByte) = %d, want %d", got, want)
			}
			if got, want := constInt64(t, pkg, "OffFnB"), tc.wantWord; got != want {
				t.Fatalf("Offsetof(FnByte.B) = %d, want %d", got, want)
			}
			fnByteT := pkg.Lookup("FnByte").Type()
			if fnByteT.Size() != 2*tc.wantWord || fnByteT.Align() != tc.wantWord {
				t.Fatalf("FnByte.Layout() = %+v", fnByteT.Layout())
			}
			if off, ok := fnByteT.FieldOffset(1); !ok || off != tc.wantWord {
				t.Fatalf("FnByte.FieldOffset(1) = (%d, %v), want (%d, true)", off, ok, tc.wantWord)
			}
			if got, want := constInt64(t, pkg, "SzCFnByte"), 2*tc.wantPtr; got != want {
				t.Fatalf("Sizeof(CFnByte) = %d, want %d", got, want)
			}
			if got, want := constInt64(t, pkg, "OffCFnB"), tc.wantPtr; got != want {
				t.Fatalf("Offsetof(CFnByte.B) = %d, want %d", got, want)
			}

			// 4. structs.HostLayout recognition & C-ABI vs Go-ABI alignment.
			wantGoByteI64Off := tc.wantI64Align
			wantGoByteI64Sz := wantGoByteI64Off + 8
			if got := constInt64(t, pkg, "SzByteI64"); got != wantGoByteI64Sz {
				t.Fatalf("Sizeof(ByteI64) = %d, want %d", got, wantGoByteI64Sz)
			}
			if got := constInt64(t, pkg, "OffByteI64V"); got != wantGoByteI64Off {
				t.Fatalf("Offsetof(ByteI64.V) = %d, want %d", got, wantGoByteI64Off)
			}

			wantHostOff := tc.wantHostI64Algn
			wantHostSz := wantHostOff + 8
			if got := constInt64(t, pkg, "SzHostByteI64"); got != wantHostSz {
				t.Fatalf("Sizeof(HostByteI64) = %d, want %d", got, wantHostSz)
			}
			if got := constInt64(t, pkg, "AlHostByteI64"); got != tc.wantHostI64Algn {
				t.Fatalf("Alignof(HostByteI64) = %d, want %d", got, tc.wantHostI64Algn)
			}
			if got := constInt64(t, pkg, "OffHostV"); got != wantHostOff {
				t.Fatalf("Offsetof(HostByteI64.V) = %d, want %d", got, wantHostOff)
			}

			if pkg.Sizes() == nil || pkg.Sizes().Sizeof(cfuncObj.Type().GoType()) != tc.wantPtr {
				t.Fatalf("pkg.Sizes().Sizeof(CFunc) = %d, want %d", pkg.Sizes().Sizeof(cfuncObj.Type().GoType()), tc.wantPtr)
			}

			for _, name := range []string{"HostByteI64", "HostViaAlias", "HostViaDef", "HostViaMarker", "HostViaEmbeddedHL", "HostViaEmbeddedMarker"} {
				th := pkg.Lookup(name).Type()
				if !th.HasHostLayout() || !th.Layout().HostLayout {
					t.Errorf("%s.HasHostLayout() = false, want true", name)
				}
			}
			genInstT := pkg.Lookup("GenericInst").Type()
			if !genInstT.HasHostLayout() || genInstT.Size() != wantHostSz || genInstT.Align() != tc.wantHostI64Algn {
				t.Errorf("GenericInst HostGeneric[int64] = %+v, want hostLayout=true size=%d align=%d",
					genInstT.Layout(), wantHostSz, tc.wantHostI64Algn)
			}
			// Containing structs (even embedding a HostLayout data struct) MUST NOT inherit HostLayout.
			for _, name := range []string{"ByteI64", "OuterEmbeddingHost", "NonHostContainingHost", "FakeHost"} {
				th := pkg.Lookup(name).Type()
				if th.HasHostLayout() {
					t.Errorf("%s.HasHostLayout() = true, want false", name)
				}
			}
			// OuterEmbeddingHost.D must use ordinary Go int64 alignment (4 on 386/arm, 8 on 64-bit/wasm),
			// NOT HostByteI64's HostLayout alignment (which is 8 on windows/386 and linux/arm).
			wantOuterDOff := alignUp(wantHostSz+1, tc.wantI64Align)
			if got := constInt64(t, pkg, "OffOuterEmbD"); got != wantOuterDOff {
				t.Fatalf("Offsetof(OuterEmbeddingHost.D) = %d, want %d (Go ABI align %d)", got, wantOuterDOff, tc.wantI64Align)
			}

			// 5. sync/atomic.align64 forces 8-byte alignment even on 386!
			baT := pkg.Lookup("ByteAtomicInt64").Type()
			if got := constInt64(t, pkg, "SzByteAtomic"); got != 16 || baT.Size() != 16 {
				t.Fatalf("ByteAtomicInt64 size: unsafe=%d layout=%d, want 16", got, baT.Size())
			}
			if got := constInt64(t, pkg, "AlByteAtomic"); got != 8 || baT.Align() != 8 {
				t.Fatalf("ByteAtomicInt64 align: unsafe=%d layout=%d, want 8", got, baT.Align())
			}
			if got := constInt64(t, pkg, "OffByteAtomic"); got != 8 {
				t.Fatalf("ByteAtomicInt64.A offset: unsafe=%d, want 8", got)
			}
			if off, ok := baT.FieldOffset(1); !ok || off != 8 {
				t.Fatalf("ByteAtomicInt64.FieldOffset(1) = (%d, %v), want (8, true)", off, ok)
			}

			// Cross-check exact parity with stdlib go/types.SizesFor("gc", arch).
			for _, name := range []string{"FnByte", "ByteI64", "ByteAtomicInt64", "TrailAlign64", "ByteFakeAtomic", "TrailZero"} {
				gt := pkg.Lookup(name).Type().GoType()
				th := pkg.Lookup(name).Type()
				if th.Size() != gcSizes.Sizeof(gt) || th.Align() != gcSizes.Alignof(gt) {
					t.Errorf("%s layout (%d, %d) != gcSizes (%d, %d)",
						name, th.Size(), th.Align(), gcSizes.Sizeof(gt), gcSizes.Alignof(gt))
				}
			}

			// Fake my/pkg.align64 must NOT receive 8-byte alignment on 386.
			if tc.goarch == "386" {
				if got := constInt64(t, pkg, "SzByteFakeAtom"); got != 12 {
					t.Fatalf("386 ByteFakeAtomic size = %d, want 12", got)
				}
				if got := constInt64(t, pkg, "OffByteFakeAtom"); got != 4 {
					t.Fatalf("386 ByteFakeAtomic.A offset = %d, want 4", got)
				}
			}
		})
	}

	// Verify overflow safety on huge arrays via SizesFor.
	spec64, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	sz := SizesFor(spec64)
	hugeArr := gotypes.NewArray(gotypes.Typ[gotypes.Int64], math.MaxInt64/4)
	if got := sz.Sizeof(hugeArr); got != -1 {
		t.Fatalf("SizesFor.Sizeof(hugeArray) = %d, want -1", got)
	}
}

func TestCallingConventionValidation(t *testing.T) {
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	winSpec, err := target.Resolve("windows", "386", "")
	if err != nil {
		t.Fatal(err)
	}

	validSrc := `package ccvalid

//llgo:cdecl
type CB func(int32) int32

//llgo:cdecl
type CB2 func(int32) int32

var globalBias int32 = 7

func topFn(x int32) int32 { return x + globalBias }

func takeCB(cb CB) CB { return cb }

func okUses() CB {
	var a CB = nil
	var b CB = topFn
	var c CB = func(x int32) int32 { return x + globalBias }
	var d CB2 = CB2(b)
	_ = a
	_ = c
	_ = takeCB(CB(d))
	return b
}
`
	if pkg, _, err := checkFilesForTest(t, linuxSpec, directive.ScopeUser, nil, "example.com/ccvalid", map[string]string{"ok.go": validSrc}); err != nil {
		t.Fatalf("valid cdecl usage failed: %v (diags: %v)", err, pkg.Diagnostics())
	}

	badCases := []struct {
		name string
		spec *target.Spec
		src  string
	}{
		{
			name: "capturing_closure",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
func bad() CB {
	bias := int32(1)
	return func(x int32) int32 { return x + bias }
}
`,
		},
		{
			name: "bound_method_value",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
type S struct{ v int32 }
func (s *S) M(x int32) int32 { return s.v + x }
func bad(s *S) CB { return s.M }
`,
		},
		{
			name: "go_func_var_to_cdecl_assign",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
func bad(f func(int32) int32) {
	var cb CB
	cb = f
	_ = cb
}
`,
		},
		{
			name: "go_func_var_to_cdecl_conversion",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
func bad(f func(int32) int32) CB {
	return CB(f)
}
`,
		},
		{
			name: "cdecl_to_go_func_assign",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
func bad(cb CB) func(int32) int32 {
	return cb
}
`,
		},
		{
			name: "cdecl_to_go_func_param",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
func takeGo(f func(int32) int32) {}
func bad(cb CB) { takeGo(cb) }
`,
		},
		{
			name: "go_func_in_struct_literal",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
type Holder struct{ F CB }
func bad(f func(int32) int32) Holder { return Holder{F: f} }
`,
		},
		{
			name: "cdecl_to_stdcall_mismatch",
			spec: winSpec,
			src: `package p
//llgo:cdecl
type CDeclFn func(int32) int32
//llgo:stdcall
type StdFn func(int32) int32
func bad(c CDeclFn) StdFn { return StdFn(c) }
`,
		},
		{
			name: "comma_ok_assert_go_func_to_cdecl",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
func bad(i any) CB {
	var cb CB
	var ok bool
	cb, ok = i.(func(int32) int32)
	_ = ok
	return cb
}
`,
		},
		{
			name: "comma_ok_assert_cdecl_to_go_func",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
func bad(i any) func(int32) int32 {
	var f func(int32) int32
	var ok bool
	f, ok = i.(CB)
	_ = ok
	return f
}
`,
		},
		{
			name: "type_switch_go_func_to_cdecl",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
func bad(i any) CB {
	switch v := i.(type) {
	case func(int32) int32:
		return v
	}
	return nil
}
`,
		},
		{
			name: "type_switch_cdecl_to_go_func",
			spec: linuxSpec,
			src: `package p
//llgo:cdecl
type CB func(int32) int32
func bad(i any) func(int32) int32 {
	switch v := i.(type) {
	case CB:
		return v
	}
	return nil
}
`,
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			pkg, _, err := checkFilesForTest(t, tc.spec, directive.ScopeUser, nil, "example.com/"+tc.name, map[string]string{"bad.go": tc.src})
			if err == nil {
				t.Fatalf("expected LLGO0202 error for %s, got nil", tc.name)
			}
			if !hasDiagCode(pkg.Diagnostics(), "LLGO0202") {
				t.Fatalf("expected LLGO0202 for %s, got diags: %v", tc.name, pkg.Diagnostics())
			}
		})
	}
}

func TestGoTypesErrorsMappedToStructuredDiagnostics(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package broken
func f() int {
	return "not an int"
}
`
	pkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/broken", map[string]string{
		"broken.go": src,
	})
	if err == nil {
		t.Fatal("expected type error")
	}
	if pkg == nil || !hasDiagCode(pkg.Diagnostics(), "LLGO0200") {
		t.Fatalf("expected LLGO0200 diagnostic, got: %v", pkg.Diagnostics())
	}
	if len(pkg.ExportData()) != 0 || pkg.ExportHash() != ([32]byte{}) {
		t.Fatal("errored package must not produce L1 ExportData/ExportHash")
	}
	// Verify diagnostic spans carry file and line info.
	d0 := pkg.Diagnostics()[0]
	if !d0.Span.IsValid() || !strings.HasSuffix(d0.Span.File, "broken.go") || d0.Span.Line != 3 {
		t.Fatalf("unexpected diagnostic span: %+v", d0)
	}
}

func TestRecursiveErrorRecoveryNilConfigAndConcurrency(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	// Broken self-referential struct must not panic or stack overflow during layout computation.
	badRec := `package rec
type Bad struct {
	self Bad
}
`
	pkgRec, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/rec", map[string]string{"rec.go": badRec})
	if err == nil || pkgRec == nil || !hasDiagCode(pkgRec.Diagnostics(), "LLGO0200") {
		t.Fatalf("expected LLGO0200 for invalid recursive struct, got err=%v", err)
	}
	_ = pkgRec.Lookup("Bad").Type().Layout()

	// Nil Config, nil FileSet, empty files must succeed safely.
	var nilCfg *Config
	emptyPkg, err := nilCfg.Check(nil, "example.com/empty", nil, nil, nil)
	if err != nil || emptyPkg == nil || emptyPkg.Path() != "example.com/empty" {
		t.Fatalf("nil Config empty Check failed: pkg=%v err=%v", emptyPkg, err)
	}

	// Concurrent reads on a frozen *Package and concurrent ImporterFromExportData under -race.
	stubImp := buildStdStubImporter(t, spec)
	src := `package conc
import "structs"
//llgo:cdecl
type CB func(int32) int32
type Pkt struct {
	_ structs.HostLayout
	A byte
	B int64
}
//llgo:link puts C.puts
func puts(s *byte) int32 { return 0 }
`
	pkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, stubImp, "example.com/conc", map[string]string{"conc.go": src})
	if err != nil {
		t.Fatalf("check conc failed: %v", err)
	}
	sharedImp := ImporterFromExportData(map[string][]byte{
		"example.com/conc": pkg.ExportData(),
	}, stubImp)

	var wg sync.WaitGroup
	unregStruct := gotypes.NewStruct([]*gotypes.Var{
		gotypes.NewField(0, nil, "A", gotypes.Typ[gotypes.Byte], false),
		gotypes.NewField(0, nil, "B", gotypes.Typ[gotypes.Int64], false),
	}, nil)
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pkt := pkg.Lookup("Pkt").Type()
			if !pkt.HasHostLayout() || pkt.Size() != 16 {
				t.Errorf("concurrent Pkt layout mismatch: %+v", pkt.Layout())
			}
			// Repeated concurrent queries for an unregistered struct hit the memoized cache
			// and still defensively isolate returned LayoutInfo.FieldOffsets slices.
			uh := pkg.Type(unregStruct)
			if uh.Size() != 16 || uh.Align() != 8 {
				t.Errorf("concurrent unregistered struct layout mismatch: %+v", uh.Layout())
			}
			li := uh.Layout()
			li.FieldOffsets[1] = 999
			if off, ok := pkg.Type(unregStruct).FieldOffset(1); !ok || off != 8 {
				t.Errorf("unregistered struct memo corrupted: got (%d, %v), want (8, true)", off, ok)
			}
			cb := pkg.Lookup("CB").Type()
			if cb.CallConv() != directive.CallConvCdecl {
				t.Errorf("concurrent CB CallConv mismatch: %v", cb.CallConv())
			}
			if _, ok := pkg.Lookup("puts").LinkSpec(); !ok {
				t.Errorf("concurrent puts LinkSpec missing")
			}
			if impPkg, ierr := sharedImp.Import("example.com/conc"); ierr != nil || impPkg.Path() != "example.com/conc" {
				t.Errorf("concurrent Import failed: pkg=%v err=%v", impPkg, ierr)
			}
		}()
	}
	wg.Wait()
}
