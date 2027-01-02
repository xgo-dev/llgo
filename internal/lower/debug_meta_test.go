package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TestLowerDebugMetadataWithoutFileSet verifies that lowering a frozen GoIR
// package (both direct and after L2 ExportIR round-trip in complete isolation
// with ZERO token.FileSet) preserves real source lines, logical user parameter
// names/arg indices, and local variable names without guessing stack offsets.
func TestLowerDebugMetadataWithoutFileSet(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package dbgmeta

type Pair struct {
	A int64
	B int64
}

type Triple struct {
	X int64
	Y int64
	Z int64
}

func Compute(p Pair, scale int64) Triple {
	sum := p.A + p.B
	return Triple{X: p.A * scale, Y: p.B * scale, Z: sum}
}
`
	pkg := buildGoIRFromSourceForLower(t, "example.com/dbgmeta", src, spec)

	checkLowered := func(label string, gpkg *goir.Package) {
		t.Helper()
		cgu, err := lower.Run(gpkg, nil, lower.Options{
			Target:    spec,
			GCCaps:    gc.ProfilePrecise.Caps(),
			DebugInfo: true,
		})
		if err != nil {
			t.Fatalf("%s: lower.Run: %v", label, err)
		}
		if cgu.Debug == nil {
			t.Fatalf("%s: cgu.Debug is nil", label)
		}
		var sp *lir.DebugSubprogram
		for i := range cgu.Debug.Subprograms {
			if cgu.Debug.Subprograms[i].Sym == "example.com/dbgmeta.Compute" {
				sp = &cgu.Debug.Subprograms[i]
				break
			}
		}
		if sp == nil {
			t.Fatalf("%s: missing DebugSubprogram for Compute", label)
		}
		if sp.Line != 14 {
			t.Fatalf("%s: Compute sp.Line = %d, want 14 (without any token.FileSet!)", label, sp.Line)
		}
		var sawP, sawScale bool
		for _, dv := range sp.Vars {
			if dv.Name == "p" && dv.ArgIdx == 1 {
				sawP = true
			}
			if dv.Name == "scale" && dv.ArgIdx == 2 {
				sawScale = true
			}
		}
		if !sawP || !sawScale {
			t.Fatalf("%s: expected logical params p(arg=1) and scale(arg=2), got %+v", label, sp.Vars)
		}
	}

	// 1. Direct frozen package (fset already discarded by buildGoIRFromSourceForLower).
	checkLowered("direct", pkg)

	// LineTablesOnly keeps source lines/subprograms while omitting DWARF types and local vars.
	ltCGU, err := lower.Run(pkg, nil, lower.Options{
		Target:         spec,
		GCCaps:         gc.ProfilePrecise.Caps(),
		DebugInfo:      true,
		LineTablesOnly: true,
	})
	if err != nil {
		t.Fatalf("LineTablesOnly lower.Run: %v", err)
	}
	if ltCGU.Debug == nil || len(ltCGU.Debug.Types) != 0 {
		t.Fatalf("LineTablesOnly expected empty Debug.Types, got %+v", ltCGU.Debug)
	}
	for _, sp := range ltCGU.Debug.Subprograms {
		if len(sp.Vars) != 0 {
			t.Fatalf("LineTablesOnly subprogram %s unexpectedly kept %d vars", sp.Sym, len(sp.Vars))
		}
	}

	// 2. Round-tripped through L2 EncodeExportedBodies/DecodeExportedBodies (fresh isolated package).
	raw, err := goir.EncodeExportedBodies(pkg, map[string]bool{"example.com/dbgmeta.Compute": true})
	if err != nil {
		t.Fatalf("EncodeExportedBodies: %v", err)
	}
	dec, err := goir.DecodeExportedBodies(raw)
	if err != nil {
		t.Fatalf("DecodeExportedBodies: %v", err)
	}
	checkLowered("decoded-l2", dec)
}

func TestLowerDebugTypesCWrapperAndShadowRemap(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package dbgall

import "unsafe"

type Node struct {
	Val  int64
	Next *Node
}

type Big80 struct {
	Data [10]int64
}

//llgo:cdecl
type CbFn func(int64) int64

//go:linkname extTouch C.ext_touch
func extTouch(cb CbFn, x int64) int64

//go:noinline
func myCb(x int64) int64 { return x + 1 }

//go:noinline
func AllTypes(
	b bool,
	i8 int8, i16 int16, i32 int32, i64 int64, iv int,
	u8 uint8, u16 uint16, u32 uint32, u64 uint64, uv uint, up uintptr,
	f32 float32, f64 float64,
	c64 complex64, c128 complex128,
	p unsafe.Pointer, node *Node, arr [4]int64,
	s string, sl []int64, iface any, big Big80,
) int64 {
	localSum := i64 + int64(iv) + int64(u64) + int64(uv) + int64(up)
	addrTaken := &localSum
	*addrTaken += int64(i8) + int64(i16) + int64(i32) + int64(u8) + int64(u16) + int64(u32)
	if b && f32 > 0 && f64 > 0 && real(c64) > 0 && real(c128) > 0 && p != nil && node != nil {
		*addrTaken += arr[0] + int64(len(s)) + int64(len(sl)) + big.Data[0]
	}
	_ = iface
	// Keep node live across safepoint call extTouch so applyShadowAndTLS
	// rewrites the function body and exercises remapFuncDebugMeta + copyValDebug.
	res := extTouch(CbFn(myCb), *addrTaken)
	if node != nil {
		res += node.Val
	}
	return res
}

//export c_export_dbg
func CExportDbg(n Node, k int64) int64 {
	return n.Val + k
}
`
	pkg := buildGoIRFromSourceForLower(t, "example.com/dbgall", src, spec)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target:    spec,
		GCCaps:    gc.ProfilePrecise.Caps(),
		DebugInfo: true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if cgu.Debug == nil || len(cgu.Debug.Types) < 15 {
		t.Fatalf("expected rich lowered DebugTypes (>=15), got %d", len(cgu.Debug.Types))
	}

	var sawAllTypes, sawCExport, sawTramp bool
	for _, sp := range cgu.Debug.Subprograms {
		switch sp.Sym {
		case "example.com/dbgall.AllTypes":
			sawAllTypes = true
			if sp.Line == 0 || len(sp.Vars) < 20 {
				t.Fatalf("AllTypes subprogram missing line/vars: line=%d vars=%d", sp.Line, len(sp.Vars))
			}
		case "c_export_dbg":
			sawCExport = true
			if sp.IsArtificial || sp.Line == 0 || len(sp.Vars) != 2 {
				t.Fatalf("c_export_dbg subprogram mismatch: %+v", sp)
			}
			if sp.Vars[0].Name != "n" || sp.Vars[0].ArgIdx != 1 || sp.Vars[1].Name != "k" || sp.Vars[1].ArgIdx != 2 {
				t.Fatalf("c_export_dbg params mismatch: %+v", sp.Vars)
			}
		default:
			if sp.IsArtificial && len(sp.Sym) > 0 && sp.Sym[len(sp.Sym)-len("$ctram.cdecl"):] == "$ctram.cdecl" {
				sawTramp = true
			}
		}
	}
	if !sawAllTypes || !sawCExport || !sawTramp {
		t.Fatalf("missing subprograms: allTypes=%v cExport=%v tramp=%v", sawAllTypes, sawCExport, sawTramp)
	}
}

func TestLowerDebugGoTypeNamesAndEncodings(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package dbgtypes

type E struct {
	I int
}

type NamedString string
type NamedInts []int
type NamedMap map[string]*E
type NamedChan chan *E
type IntFunc func(int) int
//llgo:cdecl
type NativeCb func(int64) int64
type Foo interface {
	Bar() int
}

//go:noinline
func Inspect(
	c64 complex64,
	c128 complex128,
	sl []int,
	ns NamedString,
	ni NamedInts,
	nm NamedMap,
	nc NamedChan,
	fn IntFunc,
	cb NativeCb,
	arrMap map[string][16]uint8,
	anonMap map[struct{ X int }]int,
	arrChan chan [16]uint8,
	a any,
	f Foo,
	e E,
) int {
	_, _, _, _, _, _, _, _, _, _, _, _, _, _ = c64, c128, sl, ns, ni, nm, nc, fn, cb, arrMap, anonMap, arrChan, a, f
	return e.I
}
`
	pkg := buildGoIRFromSourceForLower(t, "example.com/pkg/dbgtypes", src, spec)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target:    spec,
		GCCaps:    gc.ProfilePrecise.Caps(),
		DebugInfo: true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if cgu.Debug == nil {
		t.Fatal("cgu.Debug is nil")
	}

	byName := make(map[string]lir.DebugType, len(cgu.Debug.Types))
	for _, dt := range cgu.Debug.Types {
		if dt.Name != "" {
			byName[dt.Name] = dt
		}
	}

	for _, name := range []string{"complex64", "complex128"} {
		dt, ok := byName[name]
		if !ok || dt.Kind != lir.DebugTypeBasic || dt.Encoding != lir.DWATEComplexFloat {
			t.Fatalf("%s expected basic DWATEComplexFloat, got ok=%v %+v", name, ok, dt)
		}
	}
	if dt, ok := byName["dbgtypes.E"]; !ok || dt.Kind != lir.DebugTypeStruct {
		t.Fatalf("expected struct dbgtypes.E preserving pkg.Type, got ok=%v %+v", ok, dt)
	}
	if dt, ok := byName["*dbgtypes.E"]; !ok || dt.Kind != lir.DebugTypePointer {
		t.Fatalf("expected pointer *dbgtypes.E, got ok=%v %+v", ok, dt)
	}
	if dt, ok := byName["[]int"]; !ok || dt.Kind != lir.DebugTypeStruct {
		t.Fatalf("expected slice struct []int, got ok=%v %+v", ok, dt)
	}
	for _, tdName := range []string{
		"dbgtypes.NamedString",
		"dbgtypes.NamedInts",
		"map[string]*dbgtypes.E",
		"dbgtypes.NamedMap",
		"chan *dbgtypes.E",
		"dbgtypes.NamedChan",
		"func(int) int",
		"dbgtypes.IntFunc",
		"dbgtypes.Foo",
	} {
		dt, ok := byName[tdName]
		if !ok || dt.Kind != lir.DebugTypeTypedef {
			t.Fatalf("expected typedef %q, got ok=%v %+v", tdName, ok, dt)
		}
	}
	// Native //llgo:cdecl callback must NOT wrap a Go func(...) typedef.
	cbDT, ok := byName["dbgtypes.NativeCb"]
	if !ok || cbDT.Kind != lir.DebugTypeTypedef || cbDT.Elem == 0 {
		t.Fatalf("expected typedef dbgtypes.NativeCb -> void*, got ok=%v %+v", ok, cbDT)
	}
	cbBase := cgu.Debug.Types[cbDT.Elem-1]
	if cbBase.Kind != lir.DebugTypePointer || cbBase.Elem != 0 {
		t.Fatalf("dbgtypes.NativeCb base = %+v, want plain void* pointer (not Go func typedef)", cbBase)
	}
	if _, bad := byName["func(int64) int64"]; bad {
		t.Fatalf("unexpected Go func(int64) int64 typedef emitted for //llgo:cdecl NativeCb")
	}

	// Verify map/chan descriptor structs link directly to anonymous [16]uint8 and struct{ X int }.
	resolveContainerField := func(td lir.DebugType, fieldName string) lir.DebugType {
		t.Helper()
		cur := td
		for cur.Kind == lir.DebugTypeTypedef && cur.Elem > 0 {
			cur = cgu.Debug.Types[cur.Elem-1]
		}
		if cur.Kind != lir.DebugTypePointer || cur.Elem == 0 {
			t.Fatalf("container %q underlying = %+v, want pointer to descriptor struct", td.Name, cur)
		}
		desc := cgu.Debug.Types[cur.Elem-1]
		if desc.Kind != lir.DebugTypeStruct {
			t.Fatalf("container %q pointee = %+v, want descriptor struct", td.Name, desc)
		}
		for _, fld := range desc.Fields {
			if fld.Name != fieldName {
				continue
			}
			ptrDT := cgu.Debug.Types[fld.Type-1]
			if ptrDT.Kind != lir.DebugTypePointer || ptrDT.Elem == 0 {
				t.Fatalf("container %q field %q = %+v, want pointer to element type", td.Name, fieldName, ptrDT)
			}
			return cgu.Debug.Types[ptrDT.Elem-1]
		}
		t.Fatalf("container %q descriptor missing field %q: %+v", td.Name, fieldName, desc.Fields)
		return lir.DebugType{}
	}

	arrMapDT, ok := byName["map[string][16]uint8"]
	if !ok {
		t.Fatalf("missing map[string][16]uint8 typedef")
	}
	arrElem := resolveContainerField(arrMapDT, "elem")
	if arrElem.Kind != lir.DebugTypeArray || arrElem.Count != 16 {
		t.Fatalf("map[string][16]uint8 elem = %+v, want [16]uint8 array DIE", arrElem)
	}
	arrChanDT, ok := byName["chan [16]uint8"]
	if !ok {
		t.Fatalf("missing chan [16]uint8 typedef")
	}
	chElem := resolveContainerField(arrChanDT, "elem")
	if chElem.Kind != lir.DebugTypeArray || chElem.Count != 16 {
		t.Fatalf("chan [16]uint8 elem = %+v, want [16]uint8 array DIE", chElem)
	}
	var anonMapDT lir.DebugType
	for _, dt := range cgu.Debug.Types {
		if dt.Kind == lir.DebugTypeTypedef && strings.HasPrefix(dt.Name, "map[struct{") {
			anonMapDT = dt
			break
		}
	}
	if anonMapDT.Name == "" {
		t.Fatalf("missing anonymous struct map typedef")
	}
	anonKey := resolveContainerField(anonMapDT, "key")
	if anonKey.Kind != lir.DebugTypeStruct || len(anonKey.Fields) != 1 || anonKey.Fields[0].Name != "X" {
		t.Fatalf("anonymous struct map key = %+v, want struct{ X int } DIE", anonKey)
	}

	if dt, ok := byName["any"]; !ok || dt.Kind != lir.DebugTypeStruct {
		t.Fatalf("expected empty interface struct 'any', got ok=%v %+v", ok, dt)
	}
	if dt, ok := byName["interface{Bar}"]; !ok || dt.Kind != lir.DebugTypeStruct {
		t.Fatalf("expected non-empty interface struct 'interface{Bar}', got ok=%v %+v", ok, dt)
	}
}

func TestLowerDebugContainerCrossPackageSameBasename(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := goir.NewPackage("example.com/consumer", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)

	// Two distinct packages whose struct names shorten to identical "model.Entry".
	entryA := pkg.AddStructType("example.com/a/model.Entry", []goir.FieldDesc{
		{Name: "A", TypeID: i64T, Offset: 0},
	})
	entryB := pkg.AddStructType("example.com/b/model.Entry", []goir.FieldDesc{
		{Name: "B1", TypeID: i64T, Offset: 0},
		{Name: "B2", TypeID: i64T, Offset: 8},
	})

	mapA := pkg.AddMapType(i64T, entryA)
	mapB := pkg.AddMapType(i64T, entryB)
	chanA := pkg.AddChanType(entryA, 3)
	chanB := pkg.AddChanType(entryB, 3)

	sig := pkg.AddFuncType([]goir.TypeID{mapA, mapB, chanA, chanB}, nil, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/consumer.UseBoth", sig)
	b0 := fb.NewBlock()
	fb.SetVars([]goir.VarDebug{
		{Name: "mA", TypeID: mapA, ArgIdx: 1, ValueID: fb.Param(0)},
		{Name: "mB", TypeID: mapB, ArgIdx: 2, ValueID: fb.Param(1)},
		{Name: "cA", TypeID: chanA, ArgIdx: 3, ValueID: fb.Param(2)},
		{Name: "cB", TypeID: chanB, ArgIdx: 4, ValueID: fb.Param(3)},
	})
	b0.Set(goir.Ret())
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target:    spec,
		GCCaps:    gc.ProfilePrecise.Caps(),
		DebugInfo: true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	var sp *lir.DebugSubprogram
	for i := range cgu.Debug.Subprograms {
		if cgu.Debug.Subprograms[i].Sym == "example.com/consumer.UseBoth" {
			sp = &cgu.Debug.Subprograms[i]
			break
		}
	}
	if sp == nil {
		t.Fatal("missing UseBoth subprogram")
	}

	elemStructForVar := func(name string) lir.DebugType {
		t.Helper()
		for _, dv := range sp.Vars {
			if dv.Name != name {
				continue
			}
			cur := cgu.Debug.Types[dv.DebugType-1]
			for cur.Kind == lir.DebugTypeTypedef && cur.Elem > 0 {
				cur = cgu.Debug.Types[cur.Elem-1]
			}
			desc := cgu.Debug.Types[cur.Elem-1]
			for _, fld := range desc.Fields {
				if fld.Name == "elem" {
					ptrDT := cgu.Debug.Types[fld.Type-1]
					return cgu.Debug.Types[ptrDT.Elem-1]
				}
			}
		}
		t.Fatalf("var %q missing container elem descriptor", name)
		return lir.DebugType{}
	}

	for _, pair := range [][2]string{{"mA", "mB"}, {"cA", "cB"}} {
		dtA := elemStructForVar(pair[0])
		dtB := elemStructForVar(pair[1])
		if dtA.SizeBytes != 8 || len(dtA.Fields) != 1 || dtA.Fields[0].Name != "A" {
			t.Fatalf("%s elem = %+v, want a/model.Entry{A} (8B)", pair[0], dtA)
		}
		if dtB.SizeBytes != 16 || len(dtB.Fields) != 2 || dtB.Fields[0].Name != "B1" || dtB.Fields[1].Name != "B2" {
			t.Fatalf("%s elem = %+v, want b/model.Entry{B1,B2} (16B)", pair[1], dtB)
		}
	}
	_ = ssa.NoValue
}

func TestLowerLexicalScopesAndVarUpdates(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	const src = `package loweredbg

func ScopeAndLoop(n int) int {
	a := 1
	if n > 0 {
		b := 2
		a = b + n
	}
	n = 7
	for i := 0; i < n; i++ {
		a += i
	}
	return a
}
`
	pkg := buildGoIRFromSourceForLower(t, "example.com/loweredbg", src, spec)

	fullCGU, err := lower.Run(pkg, nil, lower.Options{
		Target:    spec,
		GCCaps:    gc.ProfilePrecise.Caps(),
		DebugInfo: true,
	})
	if err != nil {
		t.Fatalf("lower.Run full debug: %v", err)
	}
	var sp *lir.DebugSubprogram
	for i := range fullCGU.Debug.Subprograms {
		if fullCGU.Debug.Subprograms[i].Sym == "example.com/loweredbg.ScopeAndLoop" {
			sp = &fullCGU.Debug.Subprograms[i]
			break
		}
	}
	if sp == nil {
		t.Fatal("missing ScopeAndLoop subprogram")
	}
	if len(sp.Scopes) < 2 {
		t.Fatalf("ScopeAndLoop Scopes = %d, want >= 2 (if + for)", len(sp.Scopes))
	}
	var sawParamUpdate, sawScopedLocal bool
	for _, dv := range sp.Vars {
		if dv.Name == "n" && len(dv.Updates) > 0 {
			sawParamUpdate = true
		}
		if dv.Name == "b" && dv.Scope > 0 {
			sawScopedLocal = true
		}
	}
	if !sawParamUpdate || !sawScopedLocal {
		t.Fatalf("missing lowered update/scope metadata: paramUpdate=%v scopedLocal=%v vars=%+v",
			sawParamUpdate, sawScopedLocal, sp.Vars)
	}

	// LineTablesOnly must omit lexical scopes and variable updates cleanly.
	ltCGU, err := lower.Run(pkg, nil, lower.Options{
		Target:         spec,
		GCCaps:         gc.ProfilePrecise.Caps(),
		DebugInfo:      true,
		LineTablesOnly: true,
	})
	if err != nil {
		t.Fatalf("lower.Run LineTablesOnly: %v", err)
	}
	for _, lsp := range ltCGU.Debug.Subprograms {
		if len(lsp.Scopes) != 0 || len(lsp.Vars) != 0 {
			t.Fatalf("LineTablesOnly subprogram %s unexpectedly kept %d scopes / %d vars",
				lsp.Sym, len(lsp.Scopes), len(lsp.Vars))
		}
	}
}

func TestLowerEmptyBlockHoistedAllocAndGCStackPackingUpdates(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	const src = `package packdbg

type Box struct {
	Ptr *int
	Val int
}

//go:noinline
func safepoint() {}

func CoalesceAndBranches(flag bool, x *int, q *Box) int {
	a := Box{Ptr: x, Val: 1}
	b := Box{Ptr: x, Val: 2}
	p := &a
	safepoint()
	p = &b
	res := a.Val + b.Val + p.Val
	if flag {
		p = q
	}
	return res
}
`
	pkg := buildGoIRFromSourceForLower(t, "example.com/packdbg", src, spec)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target:    spec,
		GCCaps:    gc.ProfilePrecise.Caps(),
		DebugInfo: true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	var sp *lir.DebugSubprogram
	for i := range cgu.Debug.Subprograms {
		if cgu.Debug.Subprograms[i].Sym == "example.com/packdbg.CoalesceAndBranches" {
			sp = &cgu.Debug.Subprograms[i]
			break
		}
	}
	if sp == nil {
		t.Fatal("missing CoalesceAndBranches subprogram")
	}
	var pVar *lir.DebugVar
	for i := range sp.Vars {
		if sp.Vars[i].Name == "p" {
			pVar = &sp.Vars[i]
			break
		}
	}
	if pVar == nil {
		t.Fatalf("missing var p in %+v", sp.Vars)
	}
	// Verify GC stack-range coalescing (EliminateValues path, no defer) actually packed a & b,
	// and that p retained both the remapped &b update and the empty-branch `if flag { p = q }` update.
	var fn *lir.Func
	for _, f := range cgu.Funcs {
		if f.Spec.Sym == sp.Sym {
			fn = f
			break
		}
	}
	var sawPacked bool
	for vid := ssa.ValueID(1); int(vid) < fn.NumValues(); vid++ {
		if fn.ValOp(vid) == lir.OpStackAlloc && fn.ValAuxSym(vid) == "gc_packed_ranges" {
			sawPacked = true
			break
		}
	}
	if !sawPacked {
		t.Fatalf("expected GC stack-range packing (gc_packed_ranges) in %s", sp.Sym)
	}
	var sawBlockEnd bool
	for _, u := range pVar.Updates {
		if fn.ValOp(u.ValueID) == lir.OpInvalid {
			t.Fatalf("update ValueID %s points to invalidated slot after EliminateValues: %+v", u.ValueID, u)
		}
		if !u.AtBlockEnd && fn.ValOp(u.AnchorID) == lir.OpInvalid {
			t.Fatalf("update AnchorID %s points to invalidated slot after EliminateValues: %+v", u.AnchorID, u)
		}
		if u.AtBlockEnd {
			sawBlockEnd = true
		}
	}
	if len(pVar.Updates) < 2 || !sawBlockEnd {
		t.Fatalf("expected >=2 updates including AtBlockEnd on p after GC packing, got %+v", pVar.Updates)
	}
}
