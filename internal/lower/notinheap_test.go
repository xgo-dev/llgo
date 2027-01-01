package lower_test

import (
	"encoding/binary"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

type nihLowerImporter map[string]*gotypes.Package

func (m nihLowerImporter) Import(path string) (*gotypes.Package, error) {
	if p, ok := m[path]; ok {
		return p, nil
	}
	return nil, gotypes.Error{Msg: "missing package " + path}
}

func compileNotInHeapPkg(t *testing.T, pkgPath, src string) (*goir.Package, *lir.CGU, error) {
	t.Helper()
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	sysFset := token.NewFileSet()
	sysAF, err := parser.ParseFile(sysFset, "nih.go", "package sys\ntype nih struct{}\ntype NotInHeap struct{ _ nih }\n", 0)
	if err != nil {
		t.Fatalf("parse sys/nih.go: %v", err)
	}
	sysTPkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeStdPatch,
		GoVersion: "go1.27",
	}).Check(sysFset, "internal/runtime/sys", []*ast.File{sysAF}, nil, nil)
	if err != nil {
		t.Fatalf("check internal/runtime/sys: %v", err)
	}

	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, "a.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse %s: %v", pkgPath, err)
	}
	fd := directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, directive.ScopeRuntime)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeRuntime,
		GoVersion: "go1.27",
		Importer:  nihLowerImporter{"internal/runtime/sys": sysTPkg.GoPackage(), "unsafe": gotypes.Unsafe},
	}).Check(fset, pkgPath, []*ast.File{af}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check(%s): %v", pkgPath, err)
	}
	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeRuntime,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{af}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage(%s): %v", pkgPath, err)
	}
	if err := goPkg.VerifyAndFreeze(); err != nil {
		t.Fatalf("goPkg.VerifyAndFreeze(%s): %v", pkgPath, err)
	}
	facts := ipa.Analyze([]*goir.RawSummary{goPkg.Summary()}, ipa.PlanOptions{EntryID: pkgPath})
	optPkg, err := opt.Run(goPkg, facts, opt.Options{Target: spec})
	if err != nil {
		t.Fatalf("opt.Run(%s): %v", pkgPath, err)
	}
	cgu, err := lower.Run(optPkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
	return optPkg, cgu, err
}

func fnCallsAny(fn *lir.Func, syms ...string) string {
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op != lir.OpCall {
				continue
			}
			for _, s := range syms {
				if v.AuxSym == s || strings.HasPrefix(v.AuxSym, s) {
					return v.AuxSym
				}
			}
		}
	}
	return ""
}

func TestNotInHeapTwoDirectionLoweringWBShadowRootsAndReflectData(t *testing.T) {
	src := `package nihtest

import (
	"internal/runtime/sys"
	"unsafe"
)

type PureNIH struct {
	_    sys.NotInHeap
	link *PureNIH
	val  uint64
}

type MixedNIH struct {
	_    sys.NotInHeap
	link *MixedNIH
	ptr  *int
	buf  []byte
	cb   func()
}

var (
	gPurePtr  *PureNIH
	gMixedPtr *MixedNIH
	gPureVal  PureNIH
	gMixedVal MixedNIH
)

//go:noinline
func safepoint() {}

//go:noinline
func readLocalNoEscape(p *PureNIH) uint64 { return p.val }

//go:noinline
func consumeMixed(m *MixedNIH) int { return *m.ptr }

func StorePurePtr(a, b *PureNIH, sl []*PureNIH) {
	a.link = b
	gPurePtr = b
	sl[0] = b
}

func KeepPurePtrAcrossSafepoint(p *PureNIH) *PureNIH {
	safepoint()
	return p
}

func AppendPurePtrs(sl []*PureNIH, p *PureNIH) []*PureNIH { return append(sl, p) }
func StoreMixedLink(m, other *MixedNIH)                   { m.link = other }
func StoreMixedHeapPtr(m *MixedNIH, p *int)               { m.ptr = p }
func StoreMixedSlice(m *MixedNIH, b []byte)               { m.buf = b }
func StoreMixedFunc(m *MixedNIH, fn func())               { m.cb = fn }

func StackMixedLocal(p *int) int {
	var local MixedNIH
	local.ptr = p
	return consumeMixed(&local)
}

func ZeroBox() any { return PureNIH{} }

func UseAllowedOps(n int) (uint64, any, any, []PureNIH, []*PureNIH) {
	var local PureNIH
	local.val = uint64(n)
	v := readLocalNoEscape(&local)
	ptrs := make([]*PureNIH, 4)
	ptrs[0] = &gPureVal
	return v, any(&gPureVal), any(sys.NotInHeap{}), unsafe.Slice(&gPureVal, 1), ptrs
}
`
	pkg, cgu, err := compileNotInHeapPkg(t, "example.com/nihtest", src)
	if err != nil {
		t.Fatalf("lower.Run failed: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	// Direction 1: zero write barriers / shadow roots on *NotInHeap; noscan growslice for []*NotInHeap.
	for _, fnSym := range []string{"example.com/nihtest.StorePurePtr", "example.com/nihtest.StoreMixedLink", "example.com/nihtest.AppendPurePtrs"} {
		if wb := fnCallsAny(cgu.Func(fnSym), "runtime.gcWriteBarrier"); wb != "" {
			t.Errorf("%s emitted unexpected write barrier %s", fnSym, wb)
		}
	}
	if fnCallsAny(cgu.Func("example.com/nihtest.AppendPurePtrs"), "runtime.growsliceNoScan") == "" {
		t.Error("AppendPurePtrs did not call runtime.growsliceNoScan")
	}
	if push := fnCallsAny(cgu.Func("example.com/nihtest.KeepPurePtrAcrossSafepoint"), "runtime.gcPush"); push != "" {
		t.Errorf("KeepPurePtrAcrossSafepoint emitted unexpected shadow push %s", push)
	}
	if alloc := fnCallsAny(cgu.Func("example.com/nihtest.ZeroBox"), "runtime.convT", "runtime.gcAlloc"); alloc != "" {
		t.Errorf("ZeroBox must use static rodata box, not %s", alloc)
	}

	// $gcRoots: *PureNIH / *MixedNIH / PureNIH excluded; MixedNIH retained.
	rootSyms := make(map[string]bool)
	for _, g := range cgu.Globals {
		if g.Sym == "example.com/nihtest.$gcRoots" {
			for _, rel := range g.Relocs {
				rootSyms[rel.Sym] = true
			}
		}
	}
	for _, excluded := range []string{"example.com/nihtest.gPurePtr", "example.com/nihtest.gMixedPtr", "example.com/nihtest.gPureVal"} {
		if rootSyms[excluded] {
			t.Errorf("pointer-free global %s must not appear in $gcRoots", excluded)
		}
	}
	if !rootSyms["example.com/nihtest.gMixedVal"] {
		t.Errorf("MixedNIH global gMixedVal must appear in $gcRoots")
	}

	// reflectdata: PtrBytes == 0 and TFlagDirectIface == 0 for *PureNIH; PtrBytes > 0 and TFlagNotInHeap set for MixedNIH.
	findGlobal := func(pred func(goir.Type) bool) *lir.Global {
		t.Helper()
		for i := range pkg.NumTypes() {
			tp := pkg.Type(goir.TypeID(i))
			if pred(tp) {
				sym := reflectdata.TypeSymbol(pkg.PkgPath(), tp)
				for gi := range cgu.Globals {
					if cgu.Globals[gi].Sym == sym {
						return &cgu.Globals[gi]
					}
				}
			}
		}
		t.Fatal("missing expected RTTI descriptor")
		return nil
	}
	gPtrPure := findGlobal(func(tp goir.Type) bool {
		return tp.Kind() == goir.TypePointer && tp.Elem().Name() == "example.com/nihtest.PureNIH"
	})
	gMixed := findGlobal(func(tp goir.Type) bool { return tp.Name() == "example.com/nihtest.MixedNIH" })
	if pb := binary.LittleEndian.Uint64(gPtrPure.Data[8:16]); pb != 0 || gPtrPure.Data[20]&(1<<5) != 0 {
		t.Errorf("*PureNIH descriptor: PtrBytes=%d TFlag=%#x, want 0 and !DirectIface", pb, gPtrPure.Data[20])
	}
	if pb := binary.LittleEndian.Uint64(gMixed.Data[8:16]); pb == 0 || gMixed.Data[20]&(1<<7) == 0 {
		t.Errorf("MixedNIH descriptor: PtrBytes=%d TFlag=%#x, want >0 and TFlagNotInHeap", pb, gMixed.Data[20])
	}

	// Direction 2: outgoing Go-heap field stores keep write barriers; stack MixedNIH local stays strong (never demand-tagged).
	for _, fnSym := range []string{"example.com/nihtest.StoreMixedHeapPtr", "example.com/nihtest.StoreMixedSlice", "example.com/nihtest.StoreMixedFunc"} {
		if fnCallsAny(cgu.Func(fnSym), "runtime.gcWriteBarrier") == "" {
			t.Errorf("%s must emit write barrier for outgoing Go-heap field", fnSym)
		}
	}
	fnStack := cgu.Func("example.com/nihtest.StackMixedLocal")
	sawRangeRTTI := false
	for bi := range fnStack.NumBlocks() {
		b := fnStack.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fnStack.Value(b.ValueID(vi))
			if v.Op == lir.OpStore && v.NumArgs() == 2 && fnStack.Value(v.ArgID(0)).Op == lir.OpFieldPtr && fnStack.Value(v.ArgID(0)).AuxSym == "shadow.range.rtti" {
				sawRangeRTTI = true
				if rtti := fnStack.Value(v.ArgID(1)); rtti.Op == lir.OpFieldPtr && rtti.AuxInt == 1 {
					t.Fatalf("NotInHeap stack range must never be demand-tagged: %v", rtti)
				}
			}
		}
	}
	if !sawRangeRTTI {
		t.Fatal("expected StackMixedLocal to emit a strong shadow.range.rtti store")
	}
}

func TestNotInHeapCompileTimeHeapAllocProhibition(t *testing.T) {
	header := `package badnih

import "internal/runtime/sys"

type T struct {
	_ sys.NotInHeap
	x int
}

var g T
`
	// One representative gate per distinct Go-heap allocation / copy path.
	cases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{"EscapingNew", `func Bad() *T { return new(T) }`, "cannot heap-allocate not-in-heap type"},
		{"EscapingViaHelper", "//go:noinline\nfunc id(p *T) *T { return p }\nfunc Bad() *T { var v T; v.x = 3; return id(&v) }", "cannot heap-allocate not-in-heap type"},
		{"MakeSlice", `func Bad() []T { return make([]T, 1) }`, "cannot allocate slice of not-in-heap type"},
		{"AppendSlice", `func Bad(s []T) []T { return append(s, g) }`, "cannot grow slice of not-in-heap type"},
		{"MakeChan", `func Bad() chan T { return make(chan T) }`, "cannot allocate chan of not-in-heap type"},
		{"MakeMapVal", `func Bad() map[int]T { return make(map[int]T) }`, "cannot allocate map with not-in-heap value type"},
		{"MakeMapKey", `func Bad() map[T]int { return make(map[T]int) }`, "cannot allocate map with not-in-heap key type"},
		{"BoxRuntimeVal", `func Bad(v T) any { return v }`, "cannot box not-in-heap type"},
		{"BoxOversizedZero", "type Big struct { _ sys.NotInHeap; buf [16]int }\nfunc Bad() any { return Big{} }", "cannot box not-in-heap type"},
		{"HeapClosureCapture", `func Bad() func() int { var v T; v.x = 7; return func() int { return v.x } }`, "not-in-heap type"},
		{"GoSpawnByVal", "func sink(v T) { _ = v.x }\nfunc Bad() { go sink(g) }", "cannot heap-allocate not-in-heap type"},
		{"DynamicDeferByVal", "func sink(v T) { _ = v.x }\nfunc Bad(n int) { for i := 0; i < n; i++ { defer sink(g) } }", "cannot heap-allocate not-in-heap type"},
		{"LargeAggLoadFallback", "type Huge struct { _ sys.NotInHeap; buf [10000]int64 }\nfunc Bad(p *Huge) int64 { v := *p; return v.buf[0] }", "cannot heap-allocate not-in-heap type"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := compileNotInHeapPkg(t, "example.com/badnih/"+tc.name, header+"\n"+tc.body+"\n")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("%s: got err=%v, want substring %q", tc.name, err, tc.wantErr)
			}
		})
	}
}
