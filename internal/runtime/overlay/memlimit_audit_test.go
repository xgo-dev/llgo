package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
)

// TestMemLimitRuntimeInvariantsAndZeroFastPathOverhead verifies:
//  1. gc_memlimit.go never calls OS page syscalls or gcCollect while holding gcHeapLock.
//  2. gc_memlimit.go accesses gcMemLimit strictly via rtAtomicLoad64/rtAtomicStore64.
//  3. gcAllocObject and gcAllocObjectMultiM LIR fast paths contain zero references
//     to GOMEMLIMIT or CPU-limiter symbols and remain compact.
func TestMemLimitRuntimeInvariantsAndZeroFastPathOverhead(t *testing.T) {
	t.Parallel()
	spec := resolveSpec(t, "darwin", "arm64")
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:  spec,
		GoMinor: 27,
	})
	if err != nil {
		t.Fatalf("overlay.Resolve: %v", err)
	}
	var memLimitSrc string
	for _, sf := range ps.Sources {
		if sf.Name == "gc_memlimit.go" {
			memLimitSrc = string(sf.Src)
			break
		}
	}
	if memLimitSrc == "" {
		t.Fatal("missing gc_memlimit.go in resolved runtime overlay")
	}

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "gc_memlimit.go", memLimitSrc, 0)
	if err != nil {
		t.Fatalf("parse gc_memlimit.go: %v", err)
	}

	callName := func(expr ast.Expr) string {
		switch x := expr.(type) {
		case *ast.Ident:
			return x.Name
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok {
				return id.Name + "." + x.Sel.Name
			}
			return x.Sel.Name
		}
		return ""
	}
	forbiddenLocked := map[string]bool{
		"osFreePages":                 true,
		"osScavengePages":             true,
		"osAllocPages":                true,
		"gcCollect":                   true,
		"gcFreeDetachedSpansUnlocked": true,
	}

	var walkLocked func(fn string, stmts []ast.Stmt, held int) int
	walkLocked = func(fn string, stmts []ast.Stmt, held int) int {
		for _, st := range stmts {
			switch s := st.(type) {
			case *ast.ExprStmt:
				if ce, ok := s.X.(*ast.CallExpr); ok {
					switch callName(ce.Fun) {
					case "gcHeapLock.lock":
						held++
						continue
					case "gcHeapLock.unlock":
						if held > 0 {
							held--
						}
						continue
					}
				}
			case *ast.IfStmt:
				before := held
				bodyHeld := walkLocked(fn, s.Body.List, before)
				if s.Else != nil {
					if eb, ok := s.Else.(*ast.BlockStmt); ok {
						walkLocked(fn, eb.List, before)
					} else if ei, ok := s.Else.(*ast.IfStmt); ok {
						walkLocked(fn, []ast.Stmt{ei}, before)
					}
				}
				if len(s.Body.List) > 0 {
					if _, isRet := s.Body.List[len(s.Body.List)-1].(*ast.ReturnStmt); isRet {
						held = before
						continue
					}
				}
				held = bodyHeld
				continue
			case *ast.ForStmt:
				walkLocked(fn, s.Body.List, held)
				continue
			}
			if held > 0 {
				ast.Inspect(st, func(n ast.Node) bool {
					if ce, ok := n.(*ast.CallExpr); ok && forbiddenLocked[callName(ce.Fun)] {
						t.Errorf("gc_memlimit.go:%s calls %s while holding gcHeapLock", fn, callName(ce.Fun))
					}
					return true
				})
			}
		}
		return held
	}

	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		initHeld := 0
		if strings.HasSuffix(fn.Name.Name, "Locked") {
			initHeld = 1
		}
		walkLocked(fn.Name.Name, fn.Body.List, initHeld)
		walkASTWithStack(fn.Body, func(n ast.Node, stack []ast.Node) {
			id, ok := n.(*ast.Ident)
			if !ok || id.Name != "gcMemLimit" || isDeclOrKeyPosition(stack) {
				return
			}
			if okAtom, _ := isWrappedInAtomicHelper(stack); !okAtom {
				pos := fset.Position(id.Pos())
				t.Errorf("gc_memlimit.go:%d (%s): non-atomic access to gcMemLimit", pos.Line, fn.Name.Name)
			}
		})
	}

	// Verify LIR of gcAllocObject and gcAllocObjectMultiM contains zero
	// references to GOMEMLIMIT / CPU-limiter globals or helpers, and zero
	// atomic operations on the TLAB fast path.
	cgu := compileRuntimeOverlayCGU(t, spec)
	for _, sym := range []string{"runtime.gcAllocObject", "runtime.gcAllocObjectMultiM"} {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("missing LIR function %s", sym)
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op == lir.OpAtomicLoad || v.Op == lir.OpAtomicStore || v.Op == lir.OpAtomicCmpXchg || v.Op == lir.OpAtomicRMW {
					t.Errorf("%s fast path contains unexpected atomic op %v", sym, v.Op)
				}
				if strings.Contains(v.AuxSym, "MemLimit") || strings.Contains(v.AuxSym, "Limiter") || strings.Contains(v.AuxSym, "MemoryLimit") {
					t.Errorf("%s fast path must not reference %s", sym, v.AuxSym)
				}
			}
		}
	}
}
