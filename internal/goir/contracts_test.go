package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
)

func TestInternSymbolAndDeriveIsolation(t *testing.T) {
	p := goir.NewPackage("example.com/sym", 8, 8)
	s0 := p.InternSymbol("a")
	s1 := p.InternSymbol("b")
	if got := p.InternSymbol("a"); got != s0 {
		t.Fatalf("InternSymbol(a) = %d, want %d", got, s0)
	}
	if p.NumSymbols() != 2 {
		t.Fatalf("NumSymbols = %d, want 2", p.NumSymbols())
	}

	d := p.Derive()
	if got := d.InternSymbol("b"); got != s1 {
		t.Fatalf("derived InternSymbol(b) = %d, want %d", got, s1)
	}
	s2 := d.InternSymbol("c")
	if s2 != 2 || d.NumSymbols() != 3 || p.NumSymbols() != 2 {
		t.Fatalf("derived symbol isolation failed: s2=%d d=%d p=%d", s2, d.NumSymbols(), p.NumSymbols())
	}
}

func TestHasLoopsAndAuxTypeHandleAndDeterministicMem2Reg(t *testing.T) {
	src := `package p

var pureGlobal = 42

func sum(n int) int {
	a, b, c, d := 1, 2, 3, 4
	for i := 0; i < n; i++ {
		if i%2 == 0 {
			a += i
			b += a
		} else {
			c += i
			d += c
		}
	}
	return a + b + c + d
}

func straight(x int) int {
	if x > 0 {
		return x + 1
	}
	return x - 1
}
`
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	buildOnce := func() *goir.Package {
		return buildFromSource(t, "example.com/det", src, spec, directive.ScopeUser, nil, nil)
	}

	basePkg := buildOnce()
	sumFn := basePkg.Func("example.com/det.sum")
	if !sumFn.Valid() || !sumFn.HasLoops() {
		t.Fatalf("expected sum to report HasLoops() == true")
	}
	straightFn := basePkg.Func("example.com/det.straight")
	if !straightFn.Valid() || straightFn.HasLoops() {
		t.Fatalf("expected straight to report HasLoops() == false")
	}
	// Verify pure package init is NOT marked IsRoot (allowing Stage 3 pure-init pruning).
	raw := basePkg.Summary()
	if initFS, ok := raw.Func("example.com/det.init"); ok && initFS.IsRoot {
		t.Fatalf("pure package init must not set IsRoot=true; Reach.InitStmts drives init reachability")
	}

	baseHash := goir.FuncBodyHash(sumFn)
	baseDigest := raw.Digest()
	for i := range 8 {
		pkg := buildOnce()
		fn := pkg.Func("example.com/det.sum")
		if h := goir.FuncBodyHash(fn); h != baseHash {
			t.Fatalf("iter %d: non-deterministic Mem2Reg FuncBodyHash", i)
		}
		if d := pkg.Summary().Digest(); d != baseDigest {
			t.Fatalf("iter %d: non-deterministic RawSummary.Digest", i)
		}
	}

	// Verify Op.UsesAuxType + Value.AuxTypeHandle on an OpAlloc value.
	p2 := goir.NewPackage("example.com/aux", 8, 8)
	i64T := p2.AddBasicType(goir.TypeInt64)
	ptrI64 := p2.AddPointerType(i64T)
	sig := p2.AddFuncType(nil, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
	fb := p2.NewFuncBuilder("example.com/aux.Alloc", sig)
	b0 := fb.NewBlock()
	res, _ := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, i64T, []goir.TypeID{ptrI64})
	b0.Set(goir.Ret(res[0].ID()))
	p2.AddFunc(fb)
	p2.Freeze()
	fn := p2.Func("example.com/aux.Alloc")
	found := false
	for vi := range fn.BlockAt(0).NumValues() {
		v := fn.Value(fn.BlockAt(0).ValueID(vi))
		if v.Op() == goir.OpAlloc {
			found = true
			if !v.Op().UsesAuxType() || v.Op().UsesAuxSym() {
				t.Fatalf("OpAlloc UsesAuxType=%v UsesAuxSym=%v", v.Op().UsesAuxType(), v.Op().UsesAuxSym())
			}
			ht, ok := v.AuxTypeHandle()
			if !ok || ht.ID() != i64T {
				t.Fatalf("AuxTypeHandle = (%v, %v), want TypeID %d", ht, ok, i64T)
			}
		}
	}
	if !found {
		t.Fatal("missing OpAlloc in test func")
	}
}

func TestWasmProvenanceAndExplicitNamedResultSlots(t *testing.T) {
	specWasm, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatalf("target.Resolve(wasip1/wasm): %v", err)
	}
	src := `package wprov

import _ "unsafe"

//go:wasmimport my.dotted.mod host_fn
func hostFn(x int32) int32

//go:linkname fdStat syscall.fd_fdstat_get_type
func fdStat(fd int32) int32

//export c_cb
func CCallback(x int32) int32 {
	return x + 1
}

//go:wasmexport wasm_entry
func WasmEntry(x int32) int32 {
	return hostFn(x) + fdStat(x) + CCallback(x)
}

func RecoverNamed() (n int) {
	m := 0
	defer func() {
		m++
		_ = recover()
	}()
	n = 7
	panic("boom")
}
`
	pkg := buildFromSource(t, "example.com/wprov", src, specWasm, directive.ScopeRuntime, nil, nil)

	imp := pkg.Func("my.dotted.mod.host_fn")
	if !imp.Valid() || imp.WasmImportMod() != "my.dotted.mod" || imp.WasmImportName() != "host_fn" || imp.WasmExportName() != "" {
		t.Fatalf("unexpected wasmimport provenance: valid=%v mod=%q name=%q exp=%q",
			imp.Valid(), imp.WasmImportMod(), imp.WasmImportName(), imp.WasmExportName())
	}

	lnk := pkg.Func("syscall.fd_fdstat_get_type")
	if !lnk.Valid() || lnk.WasmImportMod() != "" || lnk.WasmImportName() != "" {
		t.Fatalf("bodyless //go:linkname must not carry wasm import provenance: mod=%q name=%q",
			lnk.WasmImportMod(), lnk.WasmImportName())
	}

	cb := pkg.Func("c_cb")
	if !cb.Valid() || !cb.IsExported() || cb.WasmExportName() != "" {
		t.Fatalf("//export C callback must not carry WasmExportName: exported=%v wasmExp=%q",
			cb.IsExported(), cb.WasmExportName())
	}

	exp := pkg.Func("wasm_entry")
	if !exp.Valid() || exp.WasmExportName() != "wasm_entry" || exp.WasmImportMod() != "" {
		t.Fatalf("unexpected wasmexport provenance: exp=%q mod=%q", exp.WasmExportName(), exp.WasmImportMod())
	}

	recFn := pkg.Func("example.com/wprov.RecoverNamed")
	if !recFn.Valid() || recFn.NumResultSlots() != 1 || recFn.ResultSlot(0) == 0 {
		t.Fatalf("RecoverNamed must carry explicit named ResultSlot[0], got num=%d slot0=%v",
			recFn.NumResultSlots(), recFn.ResultSlot(0))
	}
	// Verify ResultSlot(0) is the slot receiving constant 7 (n), not m (which only receives 0 and m++).
	slot0 := recFn.ResultSlot(0)
	foundStore7 := false
	for bi := range recFn.NumBlocks() {
		b := recFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpStore && v.NumArgs() >= 2 && v.ArgID(0) == slot0 &&
				v.Arg(1).Op() == goir.OpConstInt && v.Arg(1).AuxInt() == 7 {
				foundStore7 = true
			}
		}
	}
	if !foundStore7 {
		t.Fatalf("ResultSlot(0) (%s) does not match named result n (missing store of 7)", slot0)
	}

	// Verify checkFunc rejects malformed wasm attrs and invalid ResultSlots.
	badPkg := goir.NewPackage("example.com/badmeta", 8, 8)
	i64T := badPkg.AddBasicType(goir.TypeInt64)
	sig := badPkg.AddFuncType(nil, []goir.TypeID{i64T}, directive.CallConvGo, false)
	badImp := badPkg.NewFuncBuilder("example.com/badmeta.BadImp", sig)
	badImp.SetWasmImport("mod_only", "")
	badPkg.AddFunc(badImp)
	if err := badPkg.Verify(); err == nil {
		t.Fatal("expected Verify() to reject half-populated WasmImport")
	}
}

func TestMultiResultLayoutMatchesStructRecord(t *testing.T) {
	p := goir.NewPackage("example.com/mret", 8, 8)
	i8 := p.AddBasicType(goir.TypeInt8)
	i64 := p.AddBasicType(goir.TypeInt64)
	empty := p.AddStructType("example.com/mret.Empty", nil)

	if sz, offs := goir.MultiResultLayout(goir.Type{}); sz != 0 || offs != nil {
		t.Fatalf("invalid Type = (%d, %v), want (0, nil)", sz, offs)
	}
	if sz, offs := goir.MultiResultLayout(p.Type(i64)); sz != 0 || offs != nil {
		t.Fatalf("non-func Type = (%d, %v), want (0, nil)", sz, offs)
	}

	cases := []struct {
		name     string
		results  []goir.TypeID
		wantSize int64
		wantOffs []int64
	}{
		{"void", nil, 0, nil},
		{"single_i64", []goir.TypeID{i64}, 8, []int64{0}},
		{"trailing_zero", []goir.TypeID{i64, empty}, 16, []int64{0, 8}},
		{"leading_zero", []goir.TypeID{empty, i64}, 8, []int64{0, 0}},
		{"all_zero", []goir.TypeID{empty, empty}, 0, []int64{0, 0}},
		{"mixed_align", []goir.TypeID{i8, i64, i8}, 24, []int64{0, 8, 16}},
	}
	for _, tc := range cases {
		sigID := p.AddFuncType(nil, tc.results, directive.CallConvGo, false)
		sz, offs := goir.MultiResultLayout(p.Type(sigID))
		if sz != tc.wantSize || len(offs) != len(tc.wantOffs) {
			t.Fatalf("%s: MultiResultLayout = (%d, %v), want (%d, %v)", tc.name, sz, offs, tc.wantSize, tc.wantOffs)
		}
		for i := range offs {
			if offs[i] != tc.wantOffs[i] {
				t.Fatalf("%s: offset[%d] = %d, want %d", tc.name, i, offs[i], tc.wantOffs[i])
			}
		}
		if len(tc.results) > 1 {
			fields := make([]goir.FieldDesc, len(tc.results))
			for i, r := range tc.results {
				fields[i] = goir.FieldDesc{TypeID: r}
			}
			st := p.Type(p.AddStructType("example.com/mret."+tc.name, fields))
			if st.Size() != sz {
				t.Fatalf("%s: struct size %d != MultiResultLayout %d", tc.name, st.Size(), sz)
			}
		}
	}
}
