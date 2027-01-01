package lower_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildMapPkg(t *testing.T, spec *target.Spec, pkgPath, src string) *goir.Package {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "maps.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	tpkg, err := (&types.Config{Target: spec, GoVersion: "go1.24", Scope: directive.ScopeUser}).Check(
		fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info,
	)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	return pkg
}

func findCallsBySym(fn *lir.Func, sym string) []*lir.Value {
	var out []*lir.Value
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op == lir.OpCall && v.AuxSym == sym {
				out = append(out, v)
			}
		}
	}
	return out
}

func TestLowerSwissMapABIOpsAndLLVMIR(t *testing.T) {
	src := `package mapabi

type BigVal [16]int64
type Node struct{ V int }

func MapOpsAll(k string, p *Node, bv BigVal) (int, bool, *Node, BigVal) {
	m := make(map[string]int, 8)
	m[k] = 42
	v1 := m[k]
	v2, ok := m[k]
	delete(m, k)
	n := len(m)
	clear(m)

	pm := make(map[string]*Node)
	pm[k] = p
	gotP := pm[k]

	bm := make(map[int]BigVal)
	bm[1] = bv
	gotB, _ := bm[1]

	km := make(map[BigVal]int)
	km[bv] = 7
	kHit := km[bv]
	delete(km, bv)

	zm := make(map[int]struct{})
	zm[1] = struct{}{}
	_, _ = zm[1]

	u32m := make(map[uint32]int)
	u32m[3] = 9
	u32Hit := u32m[3]
	delete(u32m, 3)

	sum := v1 + v2 + n + kHit + u32Hit
	for mk, mv := range m {
		sum += len(mk) + mv
	}
	for bk, bval := range bm {
		sum += bk + int(bval[0])
	}
	return sum, ok, gotP, gotB
}
`
	for _, tc := range []struct {
		goos, goarch string
	}{
		{"linux", "amd64"},
		{"linux", "386"},
		{"wasip1", "wasm"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			pkg := buildMapPkg(t, spec, "example.com/mapabi", src)
			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}
			if err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes); err != nil {
				t.Fatalf("cgu.VerifyAggregateLimit: %v", err)
			}

			fn := cgu.Func("example.com/mapabi.MapOpsAll")
			if fn == nil {
				t.Fatal("missing lowered MapOpsAll")
			}

			tlsExtra := 0
			tlsDeclSuffix := ""
			if lower.TargetSupportsSwiftSelfTLS(spec) {
				tlsExtra = 1
				tlsDeclSuffix = ", ptr swiftself nonnull dereferenceable(64)"
			}

			// 1. runtime.makemap(rtti.type.*, hintWord, nil) -> ptr (6 maps created).
			makes := findCallsBySym(fn, "runtime.makemap")
			if len(makes) != 6 {
				t.Fatalf("expected 6 runtime.makemap calls, got %d", len(makes))
			}
			for _, c := range makes {
				if c.NumArgs() != 3+tlsExtra {
					t.Fatalf("runtime.makemap expected %d args (t, hint, m[, tls]), got %d", 3+tlsExtra, c.NumArgs())
				}
				arg0 := fn.Value(c.ArgID(0))
				if arg0.Op != lir.OpSymAddr || !strings.HasPrefix(arg0.AuxSym, "rtti.type.") {
					t.Fatalf("runtime.makemap arg0 = (%v %q), want OpSymAddr rtti.type.*", arg0.Op, arg0.AuxSym)
				}
				if cgu.Type(c.Arg(1).TypeID).Kind() != lir.PhysI64 && cgu.Type(c.Arg(1).TypeID).Kind() != lir.PhysI32 {
					t.Fatalf("runtime.makemap hint arg kind = %v, want word int", cgu.Type(c.Arg(1).TypeID).Kind())
				}
				if fn.Value(c.ArgID(2)).Op != lir.OpConstNull {
					t.Fatalf("runtime.makemap arg2 = %v, want OpConstNull", fn.Value(c.ArgID(2)).Op)
				}
			}

			intFast := "_fast64"
			if spec.WordSize() == 4 {
				intFast = "_fast32"
			}

			// 2. runtime.mapaccess1/2 (generic keys spill to OpStackAlloc) and *_fast{str,64,32} (by value, FlagNoUnwind).
			acc1 := findCallsBySym(fn, "runtime.mapaccess1")
			acc1Str := findCallsBySym(fn, "runtime.mapaccess1_faststr")
			acc1Fast32 := findCallsBySym(fn, "runtime.mapaccess1_fast32")
			if len(acc1) != 1 || len(acc1Str) != 2 || len(acc1Fast32) != 1 {
				t.Fatalf("expected 1 generic mapaccess1 + 2 mapaccess1_faststr + 1 mapaccess1_fast32, got %d / %d / %d",
					len(acc1), len(acc1Str), len(acc1Fast32))
			}
			for _, c := range append(append([]*lir.Value(nil), acc1Str...), acc1Fast32...) {
				if !c.HasFlag(lir.FlagNoUnwind) {
					t.Fatalf("fast mapaccess1 %s must carry FlagNoUnwind", c.AuxSym)
				}
			}
			for _, c := range acc1 {
				if c.NumArgs() != 3+tlsExtra {
					t.Fatalf("runtime.mapaccess1 expected %d args, got %d", 3+tlsExtra, c.NumArgs())
				}
				if cgu.Type(c.TypeID).Kind() != lir.PhysPtr {
					t.Fatalf("runtime.mapaccess1 ret kind = %v, want PhysPtr", cgu.Type(c.TypeID).Kind())
				}
				if arg0 := fn.Value(c.ArgID(0)); arg0.Op != lir.OpSymAddr || !strings.HasPrefix(arg0.AuxSym, "rtti.type.") {
					t.Fatalf("runtime.mapaccess1 arg0 = (%v %q), want rtti.type.*", arg0.Op, arg0.AuxSym)
				}
				if keyArg := fn.Value(c.ArgID(2)); keyArg.Op != lir.OpStackAlloc {
					t.Fatalf("runtime.mapaccess1 key arg = %v, want spilled OpStackAlloc", keyArg.Op)
				}
			}

			acc2Int := findCallsBySym(fn, "runtime.mapaccess2"+intFast)
			acc2Str := findCallsBySym(fn, "runtime.mapaccess2_faststr")
			if len(acc2Int) != 2 || len(acc2Str) != 1 {
				t.Fatalf("expected 2 mapaccess2%s (bm, zm) + 1 mapaccess2_faststr (m), got %d / %d",
					intFast, len(acc2Int), len(acc2Str))
			}
			for _, c := range append(append([]*lir.Value(nil), acc2Int...), acc2Str...) {
				if c.NumArgs() != 3+tlsExtra {
					t.Fatalf("%s expected %d args, got %d", c.AuxSym, 3+tlsExtra, c.NumArgs())
				}
				if !c.HasFlag(lir.FlagNoUnwind) {
					t.Fatalf("fast mapaccess2 %s must carry FlagNoUnwind", c.AuxSym)
				}
				rt := cgu.Type(c.TypeID)
				if rt.Kind() != lir.PhysStruct || rt.NumFields() != 2 ||
					rt.FieldType(0).Kind() != lir.PhysPtr || rt.FieldType(1).Kind() != lir.PhysI1 {
					t.Fatalf("%s ret type = %s, want {ptr, i1}", c.AuxSym, rt)
				}
			}
			if got := len(findCallsBySym(fn, "runtime.mapaccess")); got != 0 {
				t.Fatalf("legacy runtime.mapaccess must not be emitted, got %d", got)
			}

			// 3. runtime.mapassign / mapassign_fast{str,64,32} -> elemPtr + write barrier on pointer-value map assign.
			assigns := findCallsBySym(fn, "runtime.mapassign")
			assignsStr := findCallsBySym(fn, "runtime.mapassign_faststr")
			assigns64 := findCallsBySym(fn, "runtime.mapassign_fast64")
			assigns32 := findCallsBySym(fn, "runtime.mapassign_fast32")
			want64, want32 := 2, 1
			if spec.WordSize() == 4 {
				want64, want32 = 0, 3
			}
			if len(assigns) != 1 || len(assignsStr) != 2 || len(assigns64) != want64 || len(assigns32) != want32 {
				t.Fatalf("expected generic=%d faststr=%d fast64=%d fast32=%d, got %d/%d/%d/%d",
					1, 2, want64, want32, len(assigns), len(assignsStr), len(assigns64), len(assigns32))
			}
			for _, c := range assigns {
				if c.NumArgs() != 3+tlsExtra || cgu.Type(c.TypeID).Kind() != lir.PhysPtr {
					t.Fatalf("runtime.mapassign sig mismatch: args=%d ret=%s", c.NumArgs(), cgu.Type(c.TypeID))
				}
				if arg0 := fn.Value(c.ArgID(0)); arg0.Op != lir.OpSymAddr || !strings.HasPrefix(arg0.AuxSym, "rtti.type.") {
					t.Fatalf("runtime.mapassign arg0 = (%v %q), want rtti.type.*", arg0.Op, arg0.AuxSym)
				}
				if keyArg := fn.Value(c.ArgID(2)); keyArg.Op != lir.OpStackAlloc {
					t.Fatalf("runtime.mapassign key arg = %v, want spilled OpStackAlloc", keyArg.Op)
				}
			}
			// Assigning *Node into map[string]*Node MUST emit runtime.gcWriteBarrier.
			if got := countCallSym(fn, "runtime.gcWriteBarrier"); got < 1 {
				t.Fatalf("expected >= 1 runtime.gcWriteBarrier on pointer-value map assign, got %d", got)
			}

			// 4. runtime.mapdelete / mapdelete_fast{str,32}, runtime.mapclear(rtti, m), runtime.maplen(m).
			dels := findCallsBySym(fn, "runtime.mapdelete")
			delsStr := findCallsBySym(fn, "runtime.mapdelete_faststr")
			dels32 := findCallsBySym(fn, "runtime.mapdelete_fast32")
			if len(dels) != 1 || dels[0].NumArgs() != 3+tlsExtra || fn.Value(dels[0].ArgID(2)).Op != lir.OpStackAlloc ||
				len(delsStr) != 1 || delsStr[0].NumArgs() != 3+tlsExtra ||
				len(dels32) != 1 || dels32[0].NumArgs() != 3+tlsExtra {
				t.Fatalf("unexpected mapdelete calls: generic=%d faststr=%d fast32=%d", len(dels), len(delsStr), len(dels32))
			}
			clears := findCallsBySym(fn, "runtime.mapclear")
			if len(clears) != 1 || clears[0].NumArgs() != 2+tlsExtra ||
				!strings.HasPrefix(fn.Value(clears[0].ArgID(0)).AuxSym, "rtti.type.") {
				t.Fatalf("unexpected runtime.mapclear call: %+v", clears)
			}
			lens := findCallsBySym(fn, "runtime.maplen")
			if len(lens) != 1 || lens[0].NumArgs() != 1+tlsExtra {
				t.Fatalf("unexpected runtime.maplen call: %+v", lens)
			}

			// 5. runtime.mapiterinit(rtti, m, iterPtr) & runtime.mapiternext(iterPtr).
			iterInits := findCallsBySym(fn, "runtime.mapiterinit")
			if len(iterInits) != 2 {
				t.Fatalf("expected 2 runtime.mapiterinit calls, got %d", len(iterInits))
			}
			for _, c := range iterInits {
				if c.NumArgs() != 3+tlsExtra ||
					!strings.HasPrefix(fn.Value(c.ArgID(0)).AuxSym, "rtti.type.") ||
					fn.Value(c.ArgID(2)).Op != lir.OpStackAlloc {
					t.Fatalf("unexpected runtime.mapiterinit args: n=%d arg0=%v arg2=%v",
						c.NumArgs(), fn.Value(c.ArgID(0)), fn.Value(c.ArgID(2)))
				}
			}
			iterNexts := findCallsBySym(fn, "runtime.mapiternext")
			if len(iterNexts) != 2 {
				t.Fatalf("expected 2 runtime.mapiternext calls, got %d", len(iterNexts))
			}
			for _, c := range iterNexts {
				if c.NumArgs() != 1+tlsExtra || cgu.Type(c.TypeID).Kind() != lir.PhysVoid {
					t.Fatalf("unexpected runtime.mapiternext sig: args=%d ret=%s", c.NumArgs(), cgu.Type(c.TypeID))
				}
			}

			// 6. Shadow-frame balance under ProfilePrecise.
			if err := verifyLIRShadowFrameBalance(fn, map[string]bool{
				"runtime.makemap":           true,
				"runtime.mapassign":         true,
				"runtime.mapassign_faststr": true,
				"runtime.mapassign_fast64":  true,
				"runtime.mapassign_fast32":  true,
			}); err != nil {
				t.Fatalf("shadow frame balance failed: %v", err)
			}

			// 7. Full LLVM IR emission succeeds with exact uniform SwissMap runtime signatures!
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec})
			if err != nil {
				t.Fatalf("llvm.EmitIR failed: %v", err)
			}
			wordTy := "i64"
			if spec.WordSize() == 4 {
				wordTy = "i32"
			}
			for _, wantDecl := range []string{
				`declare ptr @"runtime.makemap"(ptr, ` + wordTy + `, ptr` + tlsDeclSuffix + `)`,
				`declare ptr @"runtime.mapaccess1"(ptr, ptr, ptr` + tlsDeclSuffix + `)`,
				`declare ptr @"runtime.mapaccess1_fast32"(ptr, ptr, i32` + tlsDeclSuffix + `)`,
				`declare { ptr, i1 } @"runtime.mapaccess2` + intFast + `"(ptr, ptr, ` + wordTy + tlsDeclSuffix + `)`,
				`declare ptr @"runtime.mapassign"(ptr, ptr, ptr` + tlsDeclSuffix + `)`,
				`declare ptr @"runtime.mapassign` + intFast + `"(ptr, ptr, ` + wordTy + tlsDeclSuffix + `)`,
				`declare void @"runtime.mapdelete"(ptr, ptr, ptr` + tlsDeclSuffix + `)`,
				`declare void @"runtime.mapdelete_fast32"(ptr, ptr, i32` + tlsDeclSuffix + `)`,
				`declare void @"runtime.mapclear"(ptr, ptr` + tlsDeclSuffix + `)`,
				`declare ` + wordTy + ` @"runtime.maplen"(ptr` + tlsDeclSuffix + `)`,
				`declare void @"runtime.mapiterinit"(ptr, ptr, ptr` + tlsDeclSuffix + `)`,
				`declare void @"runtime.mapiternext"(ptr` + tlsDeclSuffix + `)`,
			} {
				if !strings.Contains(ir, wantDecl) {
					t.Errorf("LLVM IR missing exact runtime declaration %s", wantDecl)
				}
			}
		})
	}
}

func TestLowerMapAssignDeferUnwindAndPointerAggWriteBarrier(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package mapwb

func AssignWithDefer(m map[string]string, k, v string) (recovered bool) {
	defer func() {
		if recover() != nil {
			recovered = true
		}
	}()
	m[k] = v
	return false
}
`
	pkg := buildMapPkg(t, spec, "example.com/mapwb", src)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	fn := cgu.Func("example.com/mapwb.AssignWithDefer")
	if fn == nil {
		t.Fatal("missing AssignWithDefer")
	}
	// Closure capture of &recovered (1) + single-pointer-leaf string map value store (1)
	// emit 2 runtime.gcWriteBarrier calls total and 0 runtime.gcWriteBarrierRange.
	if got := countCallSym(fn, "runtime.gcWriteBarrier"); got != 2 {
		t.Fatalf("expected 2 runtime.gcWriteBarrier (closure capture + string map value), got %d", got)
	}
	if got := countCallSym(fn, "runtime.gcWriteBarrierRange"); got != 0 {
		t.Fatalf("expected 0 runtime.gcWriteBarrierRange for single-pointer-leaf string map value, got %d", got)
	}
	// runtime.mapassign_faststr inside deferring function MUST emit a Return-Flag unwind branch so recover() catches nil-map panic.
	foundUnwindCheck := false
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			c := b.Value(vi)
			if c.Op == lir.OpCall && c.AuxSym == "runtime.mapassign_faststr" && !c.HasFlag(lir.FlagNoUnwind) && blockEndsWithRetFlagUnwind(fn, b) {
				foundUnwindCheck = true
			}
		}
	}
	if !foundUnwindCheck {
		t.Fatal("expected runtime.mapassign_faststr inside deferring function to emit Return-Flag unwind check")
	}
	if err := verifyLIRShadowFrameBalance(fn, map[string]bool{"runtime.mapassign_faststr": true}); err != nil {
		t.Fatalf("AssignWithDefer shadow frame balance failed: %v", err)
	}
	if _, err := llvm.EmitIR(cgu, backend.Options{Target: spec}); err != nil {
		t.Fatalf("llvm.EmitIR: %v", err)
	}
}

func TestLowerSwissMapIndirectElemUsesGenericHelpers(t *testing.T) {
	src := `package mapindirect

type HugeElem [200]byte
type DirectMaxElem [128]byte

func IndirectElemOps(k string, ki int, ku uint32, v HugeElem) (HugeElem, bool, HugeElem, HugeElem) {
	ms := make(map[string]HugeElem)
	ms[k] = v
	s1 := ms[k]
	s2, ok := ms[k]
	delete(ms, k)

	mi := make(map[int]HugeElem)
	mi[ki] = v
	i1 := mi[ki]
	delete(mi, ki)

	mu := make(map[uint32]HugeElem)
	mu[ku] = v
	u1 := mu[ku]
	delete(mu, ku)
	_ = u1

	return s1, ok, s2, i1
}

func DirectMaxElemOps(k string, v DirectMaxElem) (DirectMaxElem, bool) {
	ms := make(map[string]DirectMaxElem)
	ms[k] = v
	out, ok := ms[k]
	delete(ms, k)
	return out, ok
}
`
	for _, tc := range []struct{ goos, goarch string }{
		{"darwin", "arm64"},
		{"linux", "386"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			pkg := buildMapPkg(t, spec, "example.com/mapindirect", src)
			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}

			fn := cgu.Func("example.com/mapindirect.IndirectElemOps")
			if fn == nil {
				t.Fatal("missing IndirectElemOps")
			}
			for _, bad := range []string{
				"runtime.mapaccess1_faststr", "runtime.mapaccess2_faststr",
				"runtime.mapassign_faststr", "runtime.mapdelete_faststr",
				"runtime.mapaccess1_fast64", "runtime.mapaccess2_fast64",
				"runtime.mapassign_fast64", "runtime.mapdelete_fast64",
				"runtime.mapaccess1_fast32", "runtime.mapaccess2_fast32",
				"runtime.mapassign_fast32", "runtime.mapdelete_fast32",
			} {
				if got := len(findCallsBySym(fn, bad)); got != 0 {
					t.Errorf("indirect-elem map (>128B) must not call %s, got %d", bad, got)
				}
			}
			if got := len(findCallsBySym(fn, "runtime.mapassign")); got != 3 {
				t.Errorf("expected 3 generic runtime.mapassign calls, got %d", got)
			}
			if got := len(findCallsBySym(fn, "runtime.mapaccess1")); got != 3 {
				t.Errorf("expected 3 generic runtime.mapaccess1 calls, got %d", got)
			}
			if got := len(findCallsBySym(fn, "runtime.mapaccess2")); got != 1 {
				t.Errorf("expected 1 generic runtime.mapaccess2 call, got %d", got)
			}
			if got := len(findCallsBySym(fn, "runtime.mapdelete")); got != 3 {
				t.Errorf("expected 3 generic runtime.mapdelete calls, got %d", got)
			}

			// Boundary check: elem.Size() == 128 is still stored inline (direct) and keeps faststr.
			fnDirect := cgu.Func("example.com/mapindirect.DirectMaxElemOps")
			if fnDirect == nil {
				t.Fatal("missing DirectMaxElemOps")
			}
			if got := len(findCallsBySym(fnDirect, "runtime.mapassign_faststr")); got != 1 {
				t.Errorf("128B direct-elem map should use mapassign_faststr, got %d", got)
			}
			if got := len(findCallsBySym(fnDirect, "runtime.mapaccess2_faststr")); got != 1 {
				t.Errorf("128B direct-elem map should use mapaccess2_faststr, got %d", got)
			}
			if got := len(findCallsBySym(fnDirect, "runtime.mapdelete_faststr")); got != 1 {
				t.Errorf("128B direct-elem map should use mapdelete_faststr, got %d", got)
			}
		})
	}
}
