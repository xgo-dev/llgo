package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

var concScanForbiddenSTWCalls = map[string]bool{
	"gcSTWCheck":                true,
	"gcSTWPark":                 true,
	"gcConcTryMarkTerm":         true,
	"gcFinishConcurrentMarkSTW": true,
	"gcStopTheWorld":            true,
}

func astCallName(expr ast.Expr) string {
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

func auditConcScanSliceNoSTW(fn *ast.FuncDecl) []string {
	var errs []string
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if ce, ok := n.(*ast.CallExpr); ok {
			cn := astCallName(ce.Fun)
			if concScanForbiddenSTWCalls[cn] {
				errs = append(errs, fmt.Sprintf("%s must not invoke %s while holding curBuf or worker counters", fn.Name.Name, cn))
			}
		}
		return true
	})
	return errs
}

func isBgWorkersDecCall(ce *ast.CallExpr) bool {
	if astCallName(ce.Fun) != "rtAtomicXadd32" || len(ce.Args) != 2 {
		return false
	}
	addr, ok := ce.Args[0].(*ast.UnaryExpr)
	if !ok || addr.Op != token.AND {
		return false
	}
	id, ok := addr.X.(*ast.Ident)
	if !ok || id.Name != "gcConcBgWorkers" {
		return false
	}
	delta, ok := ce.Args[1].(*ast.UnaryExpr)
	if !ok || delta.Op != token.SUB {
		return false
	}
	lit, ok := delta.X.(*ast.BasicLit)
	return ok && lit.Kind == token.INT && lit.Value == "1"
}

func auditDedicatedMarkBgWorkersOrder(fn *ast.FuncDecl) []string {
	var errs []string
	sawAnyScan := false

	checkExprCalls := func(n ast.Node, scanHeld bool) bool {
		if n == nil {
			return false
		}
		calledScan := false
		ast.Inspect(n, func(cur ast.Node) bool {
			ce, ok := cur.(*ast.CallExpr)
			if !ok {
				return true
			}
			cn := astCallName(ce.Fun)
			if cn == "gcConcScanSlice" {
				calledScan = true
				sawAnyScan = true
			} else if scanHeld && concScanForbiddenSTWCalls[cn] {
				errs = append(errs, fmt.Sprintf("%s calls %s before unconditional rtAtomicXadd32(&gcConcBgWorkers, -1)", fn.Name.Name, cn))
			}
			return true
		})
		return calledScan
	}

	// Path-sensitive must-analysis: returns (scanHeldOut, alwaysReturns).
	var walkStmts func(stmts []ast.Stmt, scanHeld bool) (bool, bool)
	walkStmts = func(stmts []ast.Stmt, scanHeld bool) (bool, bool) {
		for _, st := range stmts {
			switch s := st.(type) {
			case *ast.ExprStmt:
				if ce, ok := s.X.(*ast.CallExpr); ok && isBgWorkersDecCall(ce) {
					scanHeld = false
					continue
				}
				if checkExprCalls(s.X, scanHeld) {
					scanHeld = true
				}
			case *ast.ReturnStmt:
				for _, r := range s.Results {
					if checkExprCalls(r, scanHeld) {
						scanHeld = true
					}
				}
				if scanHeld {
					errs = append(errs, fmt.Sprintf("%s returns after gcConcScanSlice without unconditional rtAtomicXadd32(&gcConcBgWorkers, -1)", fn.Name.Name))
				}
				return false, true
			case *ast.BlockStmt:
				outHeld, ret := walkStmts(s.List, scanHeld)
				if ret {
					return false, true
				}
				scanHeld = outHeld
			case *ast.IfStmt:
				if s.Init != nil {
					if h, ret := walkStmts([]ast.Stmt{s.Init}, scanHeld); ret {
						return false, true
					} else {
						scanHeld = h
					}
				}
				if checkExprCalls(s.Cond, scanHeld) {
					scanHeld = true
				}
				bodyHeld, bodyRet := walkStmts(s.Body.List, scanHeld)
				if s.Else == nil {
					if !bodyRet {
						scanHeld = scanHeld || bodyHeld
					}
					continue
				}
				var elseStmts []ast.Stmt
				if eb, ok := s.Else.(*ast.BlockStmt); ok {
					elseStmts = eb.List
				} else {
					elseStmts = []ast.Stmt{s.Else}
				}
				elseHeld, elseRet := walkStmts(elseStmts, scanHeld)
				switch {
				case bodyRet && elseRet:
					return false, true
				case bodyRet:
					scanHeld = elseHeld
				case elseRet:
					scanHeld = bodyHeld
				default:
					scanHeld = bodyHeld || elseHeld
				}
			case *ast.ForStmt:
				if s.Init != nil {
					if h, ret := walkStmts([]ast.Stmt{s.Init}, scanHeld); ret {
						return false, true
					} else {
						scanHeld = h
					}
				}
				if checkExprCalls(s.Cond, scanHeld) {
					scanHeld = true
				}
				bodyHeld, _ := walkStmts(s.Body.List, scanHeld)
				if s.Post != nil {
					_, _ = walkStmts([]ast.Stmt{s.Post}, bodyHeld)
				}
				scanHeld = scanHeld || bodyHeld
			case *ast.SwitchStmt:
				if s.Init != nil {
					if h, ret := walkStmts([]ast.Stmt{s.Init}, scanHeld); ret {
						return false, true
					} else {
						scanHeld = h
					}
				}
				if checkExprCalls(s.Tag, scanHeld) {
					scanHeld = true
				}
				hasDefault := false
				allRet := true
				anyFallHeld := false
				for _, c := range s.Body.List {
					cc := c.(*ast.CaseClause)
					if len(cc.List) == 0 {
						hasDefault = true
					}
					for _, e := range cc.List {
						if checkExprCalls(e, scanHeld) {
							scanHeld = true
						}
					}
					ch, cr := walkStmts(cc.Body, scanHeld)
					if !cr {
						allRet = false
						anyFallHeld = anyFallHeld || ch
					}
				}
				if hasDefault && allRet {
					return false, true
				}
				if !hasDefault {
					anyFallHeld = anyFallHeld || scanHeld
				}
				scanHeld = anyFallHeld
			default:
				if checkExprCalls(st, scanHeld) {
					scanHeld = true
				}
			}
		}
		return scanHeld, false
	}

	outHeld, ret := walkStmts(fn.Body.List, false)
	if !ret && outHeld {
		errs = append(errs, fmt.Sprintf("%s exits after gcConcScanSlice without unconditional rtAtomicXadd32(&gcConcBgWorkers, -1)", fn.Name.Name))
	}
	if !sawAnyScan {
		errs = append(errs, fmt.Sprintf("%s missing expected gcConcScanSlice call", fn.Name.Name))
	}
	return errs
}

// TestConcurrentGCMarkAuditHelpersRejectBadPatterns verifies that the AST audit
// helpers reject forbidden STW/termination calls in gcConcScanSlice as well as
// wrong-sign, conditional, or late gcConcBgWorkers decrements in
// gcWorkerRunDedicatedMark.
func TestConcurrentGCMarkAuditHelpersRejectBadPatterns(t *testing.T) {
	t.Parallel()
	parseFunc := func(t *testing.T, body string) *ast.FuncDecl {
		t.Helper()
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, "snippet.go", "package runtime\n"+body, 0)
		if err != nil {
			t.Fatalf("parse snippet: %v", err)
		}
		return af.Decls[0].(*ast.FuncDecl)
	}

	t.Run("ScanSliceForbiddenCalls", func(t *testing.T) {
		good := parseFunc(t, `func gcConcScanSlice() { gcWorkFlushLocal(mp) }`)
		if errs := auditConcScanSliceNoSTW(good); len(errs) != 0 {
			t.Fatalf("clean gcConcScanSlice rejected: %v", errs)
		}
		for _, badCall := range []string{
			"gcSTWCheck()", "gcSTWPark()", "gcConcTryMarkTerm(mp)",
			"gcFinishConcurrentMarkSTW(mp)", "gcStopTheWorld(mp)",
		} {
			fn := parseFunc(t, "func gcConcScanSlice() { "+badCall+" }")
			if errs := auditConcScanSliceNoSTW(fn); len(errs) == 0 {
				t.Errorf("expected auditConcScanSliceNoSTW to reject %s", badCall)
			}
		}
	})

	t.Run("DedicatedMarkBgWorkersOrder", func(t *testing.T) {
		good := parseFunc(t, `func gcWorkerRunDedicatedMark() bool {
			scanned, wantTerm, hitSTW := gcConcScanSlice()
			if scanned > 0 { x() }
			rtAtomicXadd32(&gcConcBgWorkers, -1)
			if hitSTW { gcSTWCheck(); return true }
			if wantTerm { gcConcTryMarkTerm(mp); return true }
			return false
		}`)
		if errs := auditDedicatedMarkBgWorkersOrder(good); len(errs) != 0 {
			t.Fatalf("clean gcWorkerRunDedicatedMark rejected: %v", errs)
		}

		badCases := []struct {
			name string
			src  string
		}{
			{"WrongSignPlusOne", `func gcWorkerRunDedicatedMark() bool {
				_, _, hitSTW := gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, +1)
				if hitSTW { gcSTWCheck(); return true }
				return false
			}`},
			{"UnsignedOne", `func gcWorkerRunDedicatedMark() bool {
				_, _, hitSTW := gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, 1)
				if hitSTW { gcSTWCheck(); return true }
				return false
			}`},
			{"ConditionalDecrement", `func gcWorkerRunDedicatedMark() bool {
				scanned, _, hitSTW := gcConcScanSlice()
				if scanned > 0 { rtAtomicXadd32(&gcConcBgWorkers, -1) }
				if hitSTW { gcSTWCheck(); return true }
				return false
			}`},
			{"OneBranchElseDecrement", `func gcWorkerRunDedicatedMark() bool {
				scanned, _, hitSTW := gcConcScanSlice()
				if scanned > 0 { rtAtomicXadd32(&gcConcBgWorkers, -1) } else { x() }
				if hitSTW { gcSTWCheck(); return true }
				return false
			}`},
			{"STWBeforeDecrement", `func gcWorkerRunDedicatedMark() bool {
				_, _, hitSTW := gcConcScanSlice()
				if hitSTW { gcSTWCheck() }
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"EarlyReturnBeforeDecrement", `func gcWorkerRunDedicatedMark() bool {
				_, _, hitSTW := gcConcScanSlice()
				if hitSTW { return true }
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
		}
		for _, bc := range badCases {
			t.Run(bc.name, func(t *testing.T) {
				fn := parseFunc(t, bc.src)
				if errs := auditDedicatedMarkBgWorkersOrder(fn); len(errs) == 0 {
					t.Errorf("expected auditDedicatedMarkBgWorkersOrder to reject %s", bc.name)
				}
			})
		}
	})
}
