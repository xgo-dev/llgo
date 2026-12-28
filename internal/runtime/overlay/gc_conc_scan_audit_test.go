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
	switch x := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		if id, ok := ast.Unparen(x.X).(*ast.Ident); ok {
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

func isAddrOfIdent(expr ast.Expr, name string) bool {
	addr, ok := ast.Unparen(expr).(*ast.UnaryExpr)
	if !ok || addr.Op != token.AND {
		return false
	}
	id, ok := ast.Unparen(addr.X).(*ast.Ident)
	return ok && id.Name == name
}

func isBgWorkersDecCall(ce *ast.CallExpr) bool {
	if astCallName(ce.Fun) != "rtAtomicXadd32" || len(ce.Args) != 2 {
		return false
	}
	if !isAddrOfIdent(ce.Args[0], "gcConcBgWorkers") {
		return false
	}
	delta, ok := ast.Unparen(ce.Args[1]).(*ast.UnaryExpr)
	if !ok || delta.Op != token.SUB {
		return false
	}
	lit, ok := ast.Unparen(delta.X).(*ast.BasicLit)
	return ok && lit.Kind == token.INT && lit.Value == "1"
}

func isBgWorkersCasCall(ce *ast.CallExpr) bool {
	return astCallName(ce.Fun) == "rtAtomicCas32" && len(ce.Args) == 3 && isAddrOfIdent(ce.Args[0], "gcConcBgWorkers")
}

// exprNegatedBgWorkersClaim reports whether cond has the guard form
// `... || !rtAtomicCas32(&gcConcBgWorkers, ...)` (so falling past the if-body
// guarantees the CAS succeeded and gcConcBgWorkers is held).
func exprNegatedBgWorkersClaim(expr ast.Expr) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.UnaryExpr:
		if e.Op == token.NOT {
			if ce, ok := ast.Unparen(e.X).(*ast.CallExpr); ok && isBgWorkersCasCall(ce) {
				return true
			}
		}
	case *ast.BinaryExpr:
		if e.Op == token.LOR {
			return exprNegatedBgWorkersClaim(e.X) || exprNegatedBgWorkersClaim(e.Y)
		}
	}
	return false
}

func exprPositiveBgWorkersClaim(expr ast.Expr) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.CallExpr:
		return isBgWorkersCasCall(e)
	case *ast.BinaryExpr:
		if e.Op == token.LAND {
			return exprPositiveBgWorkersClaim(e.X) || exprPositiveBgWorkersClaim(e.Y)
		}
	}
	return false
}

func auditDedicatedMarkBgWorkersOrder(fn *ast.FuncDecl) []string {
	var errs []string
	sawClaim := false
	sawScan := false

	checkExprCalls := func(n ast.Node, bgHeld bool) {
		if n == nil {
			return
		}
		ast.Inspect(n, func(cur ast.Node) bool {
			ce, ok := cur.(*ast.CallExpr)
			if !ok {
				return true
			}
			cn := astCallName(ce.Fun)
			if cn == "gcConcScanSlice" {
				sawScan = true
			} else if bgHeld && concScanForbiddenSTWCalls[cn] {
				errs = append(errs, fmt.Sprintf("%s calls %s while holding gcConcBgWorkers (before unconditional rtAtomicXadd32(&gcConcBgWorkers, -1))", fn.Name.Name, cn))
			}
			return true
		})
	}

	// Path-sensitive must-analysis tracking whether gcConcBgWorkers is held.
	// Returns (bgHeldOut, alwaysReturns).
	var walkStmts func(stmts []ast.Stmt, bgHeld bool) (bool, bool)
	walkStmts = func(stmts []ast.Stmt, bgHeld bool) (bool, bool) {
		for _, st := range stmts {
			switch s := st.(type) {
			case *ast.ExprStmt:
				if ce, ok := ast.Unparen(s.X).(*ast.CallExpr); ok && isBgWorkersDecCall(ce) {
					bgHeld = false
					continue
				}
				checkExprCalls(s.X, bgHeld)
			case *ast.BranchStmt:
				if bgHeld {
					errs = append(errs, fmt.Sprintf("%s executes %s while holding gcConcBgWorkers (may skip unconditional decrement)", fn.Name.Name, s.Tok))
				}
				return bgHeld, false
			case *ast.ReturnStmt:
				for _, r := range s.Results {
					checkExprCalls(r, bgHeld)
				}
				if bgHeld {
					errs = append(errs, fmt.Sprintf("%s returns while holding gcConcBgWorkers without unconditional rtAtomicXadd32(&gcConcBgWorkers, -1)", fn.Name.Name))
				}
				return false, true
			case *ast.BlockStmt:
				outHeld, ret := walkStmts(s.List, bgHeld)
				if ret {
					return false, true
				}
				bgHeld = outHeld
			case *ast.IfStmt:
				if s.Init != nil {
					if h, ret := walkStmts([]ast.Stmt{s.Init}, bgHeld); ret {
						return false, true
					} else {
						bgHeld = h
					}
				}
				checkExprCalls(s.Cond, bgHeld)
				negClaim := exprNegatedBgWorkersClaim(s.Cond)
				posClaim := exprPositiveBgWorkersClaim(s.Cond)
				if negClaim || posClaim {
					sawClaim = true
				}
				bodyIn := bgHeld
				elseIn := bgHeld
				if posClaim {
					bodyIn = true
				}
				if negClaim {
					elseIn = true
				}
				bodyHeld, bodyRet := walkStmts(s.Body.List, bodyIn)
				if s.Else == nil {
					if negClaim && bodyRet {
						bgHeld = true
					} else if !bodyRet {
						bgHeld = elseIn || bodyHeld
					} else {
						bgHeld = elseIn
					}
					continue
				}
				var elseStmts []ast.Stmt
				if eb, ok := s.Else.(*ast.BlockStmt); ok {
					elseStmts = eb.List
				} else {
					elseStmts = []ast.Stmt{s.Else}
				}
				elseHeld, elseRet := walkStmts(elseStmts, elseIn)
				switch {
				case bodyRet && elseRet:
					return false, true
				case bodyRet:
					bgHeld = elseHeld
				case elseRet:
					bgHeld = bodyHeld
				default:
					bgHeld = bodyHeld || elseHeld
				}
			case *ast.ForStmt:
				if s.Init != nil {
					if h, ret := walkStmts([]ast.Stmt{s.Init}, bgHeld); ret {
						return false, true
					} else {
						bgHeld = h
					}
				}
				checkExprCalls(s.Cond, bgHeld)
				bodyHeld, _ := walkStmts(s.Body.List, bgHeld)
				if s.Post != nil {
					_, _ = walkStmts([]ast.Stmt{s.Post}, bodyHeld)
				}
				bgHeld = bgHeld || bodyHeld
			case *ast.SwitchStmt:
				if s.Init != nil {
					if h, ret := walkStmts([]ast.Stmt{s.Init}, bgHeld); ret {
						return false, true
					} else {
						bgHeld = h
					}
				}
				checkExprCalls(s.Tag, bgHeld)
				hasDefault := false
				allRet := true
				anyFallHeld := false
				for _, c := range s.Body.List {
					cc := c.(*ast.CaseClause)
					if len(cc.List) == 0 {
						hasDefault = true
					}
					for _, e := range cc.List {
						checkExprCalls(e, bgHeld)
					}
					ch, cr := walkStmts(cc.Body, bgHeld)
					if !cr {
						allRet = false
						anyFallHeld = anyFallHeld || ch
					}
				}
				if hasDefault && allRet {
					return false, true
				}
				if !hasDefault {
					anyFallHeld = anyFallHeld || bgHeld
				}
				bgHeld = anyFallHeld
			case *ast.LabeledStmt:
				outHeld, ret := walkStmts([]ast.Stmt{s.Stmt}, bgHeld)
				if ret {
					return false, true
				}
				bgHeld = outHeld
			default:
				checkExprCalls(st, bgHeld)
			}
		}
		return bgHeld, false
	}

	outHeld, ret := walkStmts(fn.Body.List, false)
	if !ret && outHeld {
		errs = append(errs, fmt.Sprintf("%s exits while holding gcConcBgWorkers without unconditional rtAtomicXadd32(&gcConcBgWorkers, -1)", fn.Name.Name))
	}
	if !sawClaim || !sawScan {
		errs = append(errs, fmt.Sprintf("%s missing expected gcConcBgWorkers CAS claim or gcConcScanSlice call (sawClaim=%v sawScan=%v)", fn.Name.Name, sawClaim, sawScan))
	}
	return errs
}

// TestConcurrentGCMarkAuditHelpersRejectBadPatterns verifies that the AST audit
// helpers reject forbidden STW/termination calls (including parenthesized calls)
// in gcConcScanSlice as well as pre-scan STW calls, wrong-sign, conditional,
// jump-bypassed, or late gcConcBgWorkers decrements in gcWorkerRunDedicatedMark.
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
			"gcSTWCheck()", "(gcSTWCheck)()", "((gcSTWPark))()", "gcConcTryMarkTerm(mp)",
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
			if termWanted != 0 { gcConcTryMarkTerm(mp); return true }
			if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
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
			{"STWBetweenClaimAndScan", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				gcSTWCheck()
				_, _, _ = gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"ParenthesizedSTWBeforeDecrement", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_, _, hitSTW := gcConcScanSlice()
				if hitSTW { (gcSTWCheck)() }
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"WrongSignPlusOne", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_, _, hitSTW := gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, +1)
				if hitSTW { gcSTWCheck(); return true }
				return false
			}`},
			{"UnsignedOne", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_, _, hitSTW := gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, 1)
				if hitSTW { gcSTWCheck(); return true }
				return false
			}`},
			{"ConditionalDecrement", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				scanned, _, hitSTW := gcConcScanSlice()
				if scanned > 0 { rtAtomicXadd32(&gcConcBgWorkers, -1) }
				if hitSTW { gcSTWCheck(); return true }
				return false
			}`},
			{"OneBranchElseDecrement", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				scanned, _, hitSTW := gcConcScanSlice()
				if scanned > 0 { rtAtomicXadd32(&gcConcBgWorkers, -1) } else { x() }
				if hitSTW { gcSTWCheck(); return true }
				return false
			}`},
			{"GotoSkipsDecrement", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_, _, hitSTW := gcConcScanSlice()
				if hitSTW { goto post }
				rtAtomicXadd32(&gcConcBgWorkers, -1)
			post:
				return true
			}`},
			{"BreakSkipsDecrement", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				for {
					_, _, hitSTW := gcConcScanSlice()
					if hitSTW { break }
					rtAtomicXadd32(&gcConcBgWorkers, -1)
					return false
				}
				return true
			}`},
			{"EarlyReturnBeforeDecrement", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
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
