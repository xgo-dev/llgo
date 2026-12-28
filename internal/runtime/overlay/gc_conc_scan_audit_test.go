package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

var concScanForbiddenSTWCalls = map[string]bool{
	"gcSTWCheck":                true,
	"gcSTWPark":                 true,
	"gcConcTryMarkTerm":         true,
	"gcFinishConcurrentMarkSTW": true,
	"gcStopTheWorld":            true,
}

var bgWorkersReadCalls = map[string]bool{
	"rtAtomicLoad32":        true,
	"rtAtomicLoadSeq32":     true,
	"rtAtomicLoadRelaxed32": true,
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

func isIntLitOne(expr ast.Expr) bool {
	lit, ok := ast.Unparen(expr).(*ast.BasicLit)
	return ok && lit.Kind == token.INT && lit.Value == "1"
}

func isIdentName(expr ast.Expr, name string) bool {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	return ok && id.Name == name
}

func isIdentPlusOne(newExpr ast.Expr, oldName string) bool {
	be, ok := ast.Unparen(newExpr).(*ast.BinaryExpr)
	if !ok || be.Op != token.ADD {
		return false
	}
	return (isIdentName(be.X, oldName) && isIntLitOne(be.Y)) ||
		(isIntLitOne(be.X) && isIdentName(be.Y, oldName))
}

func isBgWorkersDecCall(ce *ast.CallExpr) bool {
	if astCallName(ce.Fun) != "rtAtomicXadd32" || len(ce.Args) != 2 {
		return false
	}
	if !isAddrOfIdent(ce.Args[0], "gcConcBgWorkers") {
		return false
	}
	delta, ok := ast.Unparen(ce.Args[1]).(*ast.UnaryExpr)
	return ok && delta.Op == token.SUB && isIntLitOne(delta.X)
}

// isBgWorkersCasCall requires the expected value (arg 1) to be a captured local
// *ast.Ident and the new value (arg 2) to be strictly that identifier + 1.
func isBgWorkersCasCall(ce *ast.CallExpr) bool {
	if astCallName(ce.Fun) != "rtAtomicCas32" || len(ce.Args) != 3 {
		return false
	}
	if !isAddrOfIdent(ce.Args[0], "gcConcBgWorkers") {
		return false
	}
	oldID, ok := ast.Unparen(ce.Args[1]).(*ast.Ident)
	return ok && isIdentPlusOne(ce.Args[2], oldID.Name)
}

func exprContainsAnyBgWorkersCas(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if ce, ok := n.(*ast.CallExpr); ok && astCallName(ce.Fun) == "rtAtomicCas32" && len(ce.Args) >= 1 && isAddrOfIdent(ce.Args[0], "gcConcBgWorkers") {
			found = true
			return false
		}
		return true
	})
	return found
}

// exprNegatedBgWorkersClaim accepts ONLY strictly unary `!rtAtomicCas32(&gcConcBgWorkers, cur, cur+1)`
// or `preGuard || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1)` where nothing is
// evaluated after the CAS in IfStmt.Cond (rejecting trailing `||`/`&&` operands).
func exprNegatedBgWorkersClaim(expr ast.Expr) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.UnaryExpr:
		if e.Op == token.NOT {
			if ce, ok := ast.Unparen(e.X).(*ast.CallExpr); ok && isBgWorkersCasCall(ce) {
				return true
			}
		}
	case *ast.BinaryExpr:
		if e.Op == token.LOR && !exprContainsAnyBgWorkersCas(e.X) {
			return exprNegatedBgWorkersClaim(e.Y)
		}
	}
	return false
}

func exprPositiveBgWorkersClaim(expr ast.Expr) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.CallExpr:
		return isBgWorkersCasCall(e)
	case *ast.BinaryExpr:
		if e.Op == token.LAND && !exprContainsAnyBgWorkersCas(e.X) {
			return exprPositiveBgWorkersClaim(e.Y)
		}
	}
	return false
}

func auditDedicatedMarkBgWorkersOrder(fn *ast.FuncDecl) []string {
	var errs []string
	sawClaim := false
	sawScan := false

	checkExprCalls := func(n ast.Node, bgHeld, allowCasClaim bool) {
		if n == nil {
			return
		}
		ast.Inspect(n, func(cur ast.Node) bool {
			if _, isLit := cur.(*ast.FuncLit); isLit {
				errs = append(errs, fmt.Sprintf("%s must not contain closure literal", fn.Name.Name))
				return false
			}
			ce, ok := cur.(*ast.CallExpr)
			if !ok {
				return true
			}
			cn := astCallName(ce.Fun)
			if cn == "gcConcScanSlice" {
				sawScan = true
				if !bgHeld {
					errs = append(errs, fmt.Sprintf("%s calls gcConcScanSlice without holding gcConcBgWorkers", fn.Name.Name))
				}
				return true
			}
			if bgHeld && concScanForbiddenSTWCalls[cn] {
				errs = append(errs, fmt.Sprintf("%s calls %s while holding gcConcBgWorkers (before unconditional rtAtomicXadd32(&gcConcBgWorkers, -1))", fn.Name.Name, cn))
			}
			if len(ce.Args) >= 1 && isAddrOfIdent(ce.Args[0], "gcConcBgWorkers") {
				if bgWorkersReadCalls[cn] {
					return true
				}
				if allowCasClaim && isBgWorkersCasCall(ce) {
					return true
				}
				errs = append(errs, fmt.Sprintf("%s performs unrecognized gcConcBgWorkers mutation via %s", fn.Name.Name, cn))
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
					if !bgHeld {
						errs = append(errs, fmt.Sprintf("%s decrements gcConcBgWorkers without active claim (double/extra decrement)", fn.Name.Name))
					}
					bgHeld = false
					continue
				}
				checkExprCalls(s.X, bgHeld, false)
			case *ast.BranchStmt:
				if bgHeld {
					errs = append(errs, fmt.Sprintf("%s executes %s while holding gcConcBgWorkers (may skip unconditional decrement)", fn.Name.Name, s.Tok))
				}
				return bgHeld, false
			case *ast.ReturnStmt:
				for _, r := range s.Results {
					checkExprCalls(r, bgHeld, false)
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
				negClaim := exprNegatedBgWorkersClaim(s.Cond)
				posClaim := exprPositiveBgWorkersClaim(s.Cond)
				validClaim := negClaim || posClaim
				checkExprCalls(s.Cond, bgHeld, validClaim)
				if exprContainsAnyBgWorkersCas(s.Cond) && !validClaim {
					errs = append(errs, fmt.Sprintf("%s uses unsupported gcConcBgWorkers CAS condition form (trailing operand or non-ident +1 delta)", fn.Name.Name))
				}
				if validClaim {
					if bgHeld {
						errs = append(errs, fmt.Sprintf("%s claims gcConcBgWorkers while already held (double claim)", fn.Name.Name))
					}
					sawClaim = true
				}
				bodyIn, elseIn := bgHeld, bgHeld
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
						if bodyHeld != elseIn {
							errs = append(errs, fmt.Sprintf("%s has disagreeing gcConcBgWorkers hold state across if branch join", fn.Name.Name))
						}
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
					if bodyHeld != elseHeld {
						errs = append(errs, fmt.Sprintf("%s has disagreeing gcConcBgWorkers hold state across if/else branch join", fn.Name.Name))
					}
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
				entryHeld := bgHeld
				checkExprCalls(s.Cond, entryHeld, false)
				bodyHeld, bodyRet := walkStmts(s.Body.List, entryHeld)
				if !bodyRet {
					postHeld := bodyHeld
					if s.Post != nil {
						postHeld, _ = walkStmts([]ast.Stmt{s.Post}, bodyHeld)
					}
					if postHeld != entryHeld {
						errs = append(errs, fmt.Sprintf("%s for loop changes gcConcBgWorkers ownership across iterations (entry=%v, after-post=%v)", fn.Name.Name, entryHeld, postHeld))
					}
					if s.Cond == nil && entryHeld {
						errs = append(errs, fmt.Sprintf("%s has unbounded for loop while holding gcConcBgWorkers", fn.Name.Name))
					}
				} else if s.Cond == nil {
					return false, true
				}
				bgHeld = entryHeld
			case *ast.SwitchStmt:
				if s.Init != nil {
					if h, ret := walkStmts([]ast.Stmt{s.Init}, bgHeld); ret {
						return false, true
					} else {
						bgHeld = h
					}
				}
				checkExprCalls(s.Tag, bgHeld, false)
				hasDefault, allRet := false, true
				haveFall, firstFallHeld, anyFallHeld := false, false, false
				for _, c := range s.Body.List {
					cc := c.(*ast.CaseClause)
					if len(cc.List) == 0 {
						hasDefault = true
					}
					for _, e := range cc.List {
						checkExprCalls(e, bgHeld, false)
					}
					ch, cr := walkStmts(cc.Body, bgHeld)
					if !cr {
						allRet = false
						if !haveFall {
							haveFall, firstFallHeld = true, ch
						} else if ch != firstFallHeld {
							errs = append(errs, fmt.Sprintf("%s has disagreeing gcConcBgWorkers hold state across switch branch join", fn.Name.Name))
						}
						anyFallHeld = anyFallHeld || ch
					}
				}
				if hasDefault && allRet {
					return false, true
				}
				if !hasDefault {
					if haveFall && bgHeld != firstFallHeld {
						errs = append(errs, fmt.Sprintf("%s has disagreeing gcConcBgWorkers hold state across switch fallthrough join", fn.Name.Name))
					}
					anyFallHeld = anyFallHeld || bgHeld
				}
				bgHeld = anyFallHeld
			case *ast.AssignStmt, *ast.DeclStmt, *ast.IncDecStmt, *ast.EmptyStmt, *ast.SendStmt:
				checkExprCalls(st, bgHeld, false)
			default:
				if bgHeld {
					errs = append(errs, fmt.Sprintf("%s uses unsupported statement %T while holding gcConcBgWorkers", fn.Name.Name, st))
				}
				checkExprCalls(st, bgHeld, false)
			}
		}
		return bgHeld, false
	}

	outHeld, ret := walkStmts(fn.Body.List, false)
	if !ret && outHeld {
		errs = append(errs, fmt.Sprintf("%s exits while holding gcConcBgWorkers without unconditional rtAtomicXadd32(&gcConcBgWorkers, -1)", fn.Name.Name))
	}
	if !sawClaim || !sawScan {
		errs = append(errs, fmt.Sprintf("%s missing expected gcConcBgWorkers CAS(+1) claim or gcConcScanSlice call (sawClaim=%v sawScan=%v)", fn.Name.Name, sawClaim, sawScan))
	}
	return errs
}

// TestConcurrentGCMarkAuditHelpersRejectBadPatterns verifies that the AST audit
// helpers reject forbidden STW/termination calls (including parenthesized calls)
// in gcConcScanSlice as well as pre-scan STW calls, disagreeing branch joins,
// unbound CAS operands, closures, unrecognized mutations, unsupported
// statements, and conditional/jump-bypassed/late gcConcBgWorkers decrements.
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
			cur := rtAtomicLoadRelaxed32(&gcConcBgWorkers)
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
			name    string
			wantSub string
			src     string
		}{
			{"DecrementBeforeScan", "without holding gcConcBgWorkers", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				_, _, _ = gcConcScanSlice()
				return false
			}`},
			{"DisagreeingIfBranchBeforeScan", "disagreeing gcConcBgWorkers hold state", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				if cond { rtAtomicXadd32(&gcConcBgWorkers, -1) }
				_, _, _ = gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"DisagreeingSwitchBranch", "disagreeing gcConcBgWorkers hold state", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				switch mode {
				case 1:
					rtAtomicXadd32(&gcConcBgWorkers, -1)
				default:
				}
				_, _, _ = gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"UnboundCasExpectedExpr", "unsupported gcConcBgWorkers CAS condition", `func gcWorkerRunDedicatedMark() bool {
				if !rtAtomicCas32(&gcConcBgWorkers, load(), load()+1) { return false }
				_, _, _ = gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"ClosureHidesScan", "closure literal", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_ = func() { gcConcScanSlice() }
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"AssignedDecrementMutation", "unrecognized gcConcBgWorkers mutation", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_, _, _ = gcConcScanSlice()
				_ = rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"StoreMutationRejected", "unrecognized gcConcBgWorkers mutation", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_, _, _ = gcConcScanSlice()
				rtAtomicStore32(&gcConcBgWorkers, 0)
				return false
			}`},
			{"TrailingOperandAfterCas", "unsupported gcConcBgWorkers CAS condition", `func gcWorkerRunDedicatedMark() bool {
				if !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) || gcConcTryMarkTerm(mp) { return false }
				_, _, _ = gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"NoOpCasNotClaim", "unsupported gcConcBgWorkers CAS condition", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur) { return false }
				_, _, _ = gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"WrongCasDelta", "unsupported gcConcBgWorkers CAS condition", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+2) { return false }
				_, _, _ = gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"UnsupportedRangeWhileHeld", "unsupported statement", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				for range items {}
				_, _, _ = gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"UnsupportedSelectWhileHeld", "unsupported statement", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				select { default: }
				_, _, _ = gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"STWBetweenClaimAndScan", "while holding gcConcBgWorkers", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				gcSTWCheck()
				_, _, _ = gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"ParenthesizedSTWBeforeDecrement", "while holding gcConcBgWorkers", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_, _, hitSTW := gcConcScanSlice()
				if hitSTW { (gcSTWCheck)() }
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"WrongSignPlusOne", "unrecognized gcConcBgWorkers mutation", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_, _, hitSTW := gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, +1)
				if hitSTW { gcSTWCheck(); return true }
				return false
			}`},
			{"ConditionalDecrement", "disagreeing gcConcBgWorkers hold state", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				scanned, _, hitSTW := gcConcScanSlice()
				if scanned > 0 { rtAtomicXadd32(&gcConcBgWorkers, -1) }
				if hitSTW { gcSTWCheck(); return true }
				return false
			}`},
			{"GotoSkipsDecrement", "executes goto", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_, _, hitSTW := gcConcScanSlice()
				if hitSTW { goto post }
				rtAtomicXadd32(&gcConcBgWorkers, -1)
			post:
				return true
			}`},
			{"BreakSkipsDecrement", "executes break", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				for {
					_, _, hitSTW := gcConcScanSlice()
					if hitSTW { break }
					rtAtomicXadd32(&gcConcBgWorkers, -1)
					return false
				}
				return true
			}`},
			{"EarlyReturnBeforeDecrement", "returns while holding gcConcBgWorkers", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_, _, hitSTW := gcConcScanSlice()
				if hitSTW { return true }
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"DoubleDecrement", "without active claim", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_, _, _ = gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"ExtraDecrementOnHitSTW", "without active claim", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_, _, hitSTW := gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				if hitSTW {
					rtAtomicXadd32(&gcConcBgWorkers, -1)
					gcSTWCheck()
					return true
				}
				return false
			}`},
			{"DoubleClaim", "while already held", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_, _, _ = gcConcScanSlice()
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"MissingDecrement", "returns while holding gcConcBgWorkers", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_, _, _ = gcConcScanSlice()
				return false
			}`},
			{"ForLoopBodyExtraDecrement", "for loop changes gcConcBgWorkers ownership", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_, _, _ = gcConcScanSlice()
				for i := 0; i < 2; i++ {
					rtAtomicXadd32(&gcConcBgWorkers, -1)
				}
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"ForLoopPostExtraDecrement", "for loop changes gcConcBgWorkers ownership", `func gcWorkerRunDedicatedMark() bool {
				if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
				_, _, _ = gcConcScanSlice()
				for i := 0; i < 2; rtAtomicXadd32(&gcConcBgWorkers, -1) {
					i++
				}
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
			{"ForLoopClaimInsideLoop", "for loop changes gcConcBgWorkers ownership", `func gcWorkerRunDedicatedMark() bool {
				for i := 0; i < 2; i++ {
					if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) { return false }
					_, _, _ = gcConcScanSlice()
				}
				rtAtomicXadd32(&gcConcBgWorkers, -1)
				return false
			}`},
		}
		for _, bc := range badCases {
			t.Run(bc.name, func(t *testing.T) {
				fn := parseFunc(t, bc.src)
				errs := auditDedicatedMarkBgWorkersOrder(fn)
				if len(errs) == 0 {
					t.Fatalf("expected auditDedicatedMarkBgWorkersOrder to reject %s", bc.name)
				}
				joined := strings.Join(errs, "; ")
				if !strings.Contains(joined, bc.wantSub) {
					t.Errorf("%s errors = %q, want substring %q", bc.name, joined, bc.wantSub)
				}
			})
		}
	})
}
