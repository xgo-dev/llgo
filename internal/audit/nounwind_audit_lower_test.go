package audit_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

// collectDirectLowerNoUnwindRuntimeCalls walks production Go sources across
// internal/lower (including subpackages such as gcshadow, reflectdata, and
// target) for direct `AddValue(..., lir.OpCall, ..., "runtime.X")` calls tagged
// with `AddFlags(lir.FlagNoUnwind)` so hardcoded emitter call sites cannot
// drift out of sync with the formal audit.
func collectDirectLowerNoUnwindRuntimeCalls(t *testing.T) []string {
	t.Helper()
	lowerDir := filepath.Join("..", "lower")
	fset := token.NewFileSet()
	found := make(map[string]bool)
	err := filepath.WalkDir(lowerDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			varSyms := make(map[string]string)
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.AssignStmt:
					if len(x.Lhs) == 1 && len(x.Rhs) == 1 {
						if id, ok := x.Lhs[0].(*ast.Ident); ok {
							if sym := extractOpCallRuntimeSym(x.Rhs[0]); sym != "" {
								varSyms[id.Name] = sym
							}
						}
					}
				case *ast.CallExpr:
					sel, ok := x.Fun.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "AddFlags" || len(x.Args) == 0 || !exprMentionsFlagNoUnwind(x.Args[0]) {
						return true
					}
					if valCall, ok := sel.X.(*ast.CallExpr); ok && len(valCall.Args) == 1 {
						if id, ok := valCall.Args[0].(*ast.Ident); ok {
							if sym := varSyms[id.Name]; sym != "" {
								found[sym] = true
							}
						}
					} else if id, ok := sel.X.(*ast.Ident); ok {
						if sym := varSyms[id.Name]; sym != "" {
							found[sym] = true
						}
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/lower: %v", err)
	}
	syms := make([]string, 0, len(found))
	for s := range found {
		syms = append(syms, s)
	}
	slices.Sort(syms)
	return syms
}

// collectLoweredIntrinsicContracts verifies in internal/lower/lower_calls.go
// that non-runtime symbols listed in goir.NonPanicRuntimeSyms() are lowered by
// concrete compiler intrinsics and returns each symbol's audited target (either
// the runtime helper it delegates to, or "" when lowered purely inline with no
// call).
func collectLoweredIntrinsicContracts(t *testing.T) map[string]string {
	t.Helper()
	srcBytes, err := os.ReadFile(filepath.Join("..", "lower", "lower_calls.go"))
	if err != nil {
		t.Fatalf("read internal/lower/lower_calls.go: %v", err)
	}
	src := string(srcBytes)
	out := make(map[string]string)
	if strings.Contains(src, `"internal/bytealg.IndexByteString"`) &&
		strings.Contains(src, `"internal/bytealg.IndexByte"`) &&
		strings.Contains(src, `"runtime.indexByte"`) {
		out["internal/bytealg.IndexByte"] = "runtime.indexByte"
		out["internal/bytealg.IndexByteString"] = "runtime.indexByte"
	}
	if strings.Contains(src, `"crypto/internal/constanttime.boolToUint8"`) &&
		strings.Contains(src, "lir.OpZExt") {
		out["crypto/internal/constanttime.boolToUint8"] = ""
	}
	return out
}

func extractOpCallRuntimeSym(expr ast.Expr) string {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) < 5 {
		return ""
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "AddValue" {
		return ""
	}
	opSel, ok := call.Args[1].(*ast.SelectorExpr)
	if !ok || opSel.Sel.Name != "OpCall" {
		return ""
	}
	lit, ok := call.Args[4].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return ""
	}
	sym, err := strconv.Unquote(lit.Value)
	if err != nil {
		return ""
	}
	if strings.HasPrefix(sym, "runtime.") || strings.HasPrefix(sym, "__llgo_") {
		return sym
	}
	return ""
}

func exprMentionsFlagNoUnwind(expr ast.Expr) bool {
	hit := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "FlagNoUnwind" {
			hit = true
			return false
		}
		return true
	})
	return hit
}

// collectLoweredPipelineNoUnwindCalls runs the real frontend -> goir -> ipa ->
// lower pipeline on a Go fixture exercising maps (make/lookup/assign/delete/
// clear/iter/len across fast and generic keys, plus a noinline generic-lookup
// wrapper), strings (concat/rune/byte conversions/range/cmp), slices
// (make/append/copy/clear), channels, println, interfaces, and closures (both
// with and without defer+recover). It returns every finalized LIR runtime
// OpCall tagged with lir.FlagNoUnwind (capturing wrapper helpers like
// emitMapCall that AST literal scans miss) and verifies that known panicking
// runtime helpers and generic map lookup wrappers inside defer-bearing
// functions are lowered as unwinding BlockInvoke calls without FlagNoUnwind.
func collectLoweredPipelineNoUnwindCalls(t *testing.T) []string {
	t.Helper()
	const fixtureSrc = `package auditfix

type pairKey struct {
	a int
	b int
}

//go:noinline
func lookupGeneric(m map[[2]int]int, k [2]int) int {
	return m[k]
}

func mapOpsPlain(ms map[string]int, m64 map[int64]int, m32 map[int32]int, mg map[pairKey]int, ma map[any]int, n int) int {
	m0 := make(map[string]int)
	m16 := make(map[string]int, 16)
	mn := make(map[string]int, n)
	m0["a"] = 1
	m16["b"] = 2
	mn["c"] = 3
	ms["x"] = 10
	m64[7] = 20
	m32[3] = 30
	mg[pairKey{1, 2}] = 40
	ma["k"] = 50
	sum := ms["x"] + m64[7] + m32[3] + mg[pairKey{1, 2}] + ma["k"]
	if v, ok := ms["x"]; ok {
		sum += v
	}
	if v, ok := m64[7]; ok {
		sum += v
	}
	if v, ok := m32[3]; ok {
		sum += v
	}
	if v, ok := mg[pairKey{1, 2}]; ok {
		sum += v
	}
	for _, v := range ms {
		sum += v
	}
	sum += len(ms)
	delete(ms, "x")
	delete(m64, 7)
	delete(m32, 3)
	delete(mg, pairKey{1, 2})
	delete(ma, "k")
	clear(ms)
	clear(m64)
	clear(m32)
	clear(mg)
	return sum + len(m0) + len(m16) + len(mn)
}

func mapOpsWithDefer(ms map[string]int, m64 map[int64]int, m32 map[int32]int, mg map[pairKey]int, mArr map[[2]int]int, n int) (out int) {
	defer func() {
		_ = recover()
	}()
	m0 := make(map[string]int)
	m16 := make(map[string]int, 16)
	ms["k"] = 1
	m64[1] = 2
	m32[1] = 3
	mg[pairKey{1, 2}] = 4
	out = ms["k"] + m64[1] + m32[1] + mg[pairKey{1, 2}] + lookupGeneric(mArr, [2]int{1, 2}) + len(m0) + len(m16) + n
	delete(ms, "k")
	delete(m64, 1)
	delete(m32, 1)
	delete(mg, pairKey{1, 2})
	clear(ms)
	return out
}

func stringSliceChanWithDefer(a, b string, rs []rune, bs []byte, n int, x any) (out string) {
	defer func() {
		_ = recover()
	}()
	c := a + b
	r := []rune(c)
	s1 := string(r)
	s2 := string(rs)
	s3 := string(bs)
	b2 := []byte(s1)
	s4 := string(rune(65))
	total := 0
	for _, ch := range c {
		total += int(ch)
	}
	if a == b || a < b {
		total++
	}
	xs := make([]int, n)
	xs = append(xs, total)
	dst := make([]int, len(xs))
	copy(dst, xs)
	clear(dst)
	ch := make(chan int, 1)
	ch <- 1
	v := <-ch
	total += v + len(ch) + cap(ch)
	close(ch)
	if iv, ok := x.(int); ok {
		total += iv
	}
	fn := func() int { return total + len(b2) }
	go func() { _ = fn() }()
	println(true, -1, uint(2), float32(1.5), float64(2.5), complex(1, 2), s3, dst, x, &total)
	return s1 + s2 + s3 + s4
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "auditfix.go", fixtureSrc, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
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
	tpkg, err := (&types.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
	}).Check(fset, "example.com/auditfix", []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check(fixture): %v", err)
	}
	gpkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage(fixture): %v", err)
	}
	facts := ipa.Analyze([]*goir.RawSummary{gpkg.Summary()}, ipa.PlanOptions{EntryID: "example.com/auditfix"})
	if !facts.Func("example.com/auditfix.lookupGeneric").MayPanic() {
		t.Fatalf("example.com/auditfix.lookupGeneric must have MayPanic=true so callers preserve unwind edge")
	}
	work := gpkg.Derive()
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze(fixture): %v", err)
	}
	cgu, err := lower.Run(work, facts, lower.Options{
		Target:    spec,
		GoVersion: "go1.24",
		GCCaps:    gc.ProfilePrecise.Caps(),
		Cache:     &ssa.Cache{},
	})
	if err != nil {
		t.Fatalf("lower.Run(fixture): %v", err)
	}

	noUnwindFound := make(map[string]bool)
	deferInvokeSeen := make(map[string]bool)
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		isDeferFixture := strings.HasSuffix(fn.Spec.Sym, "WithDefer")
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			invokeCtrl := ssa.NoValue
			if b.Kind() == lir.BlockInvoke && b.NumControls() > 0 {
				invokeCtrl = b.Control(0)
			}
			hasRetFlagCheck := b.Kind() == lir.BlockIf && b.NumControls() == 1 && b.NumSuccs() == 2
			if hasRetFlagCheck {
				cond := fn.Value(b.Control(0))
				hasRetFlagCheck = cond.Op == lir.OpICmp && cond.AuxInt == lir.ICmpNE && cond.NumArgs() == 2
			}
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op != lir.OpCall {
					continue
				}
				sym := v.AuxSym
				if isDeferFixture && !v.HasFlag(lir.FlagNoUnwind) && (v.ID == invokeCtrl || hasRetFlagCheck) {
					deferInvokeSeen[sym] = true
				}
				if v.HasFlag(lir.FlagNoUnwind) {
					if sym == "example.com/auditfix.lookupGeneric" {
						t.Errorf("caller marked generic map lookup wrapper %s with FlagNoUnwind", sym)
					}
					if strings.HasPrefix(sym, "runtime.") || strings.HasPrefix(sym, "__llgo_") {
						noUnwindFound[sym] = true
					}
				}
			}
		}
	}

	mustInvoke := []string{
		"example.com/auditfix.lookupGeneric",
		"runtime.mapclear",
		"runtime.makemap",
		"runtime.mapdelete",
		"runtime.mapdelete_faststr",
		"runtime.mapdelete_fast64",
		"runtime.mapdelete_fast32",
		"runtime.mapaccess1",
		"runtime.mapassign_faststr",
		"runtime.concatstrings",
		"runtime.stringtoslicerune",
		"runtime.slicerunetostring",
	}
	for _, sym := range mustInvoke {
		if noUnwindFound[sym] {
			t.Errorf("lowered pipeline fixture marked panicking helper %s with FlagNoUnwind", sym)
		}
		if !deferInvokeSeen[sym] {
			t.Errorf("lowered pipeline fixture did not emit Return-Flag unwind check for %s inside defer-bearing function", sym)
		}
	}

	out := make([]string, 0, len(noUnwindFound))
	for s := range noUnwindFound {
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}
