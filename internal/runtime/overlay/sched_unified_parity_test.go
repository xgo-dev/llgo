package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func parseConstIntMap(src string) (map[string]int64, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "consts.go", src, 0)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64)
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, sp := range gd.Specs {
			vs, ok := sp.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, id := range vs.Names {
				if i >= len(vs.Values) {
					continue
				}
				if bl, ok := vs.Values[i].(*ast.BasicLit); ok && bl.Kind == token.INT {
					if v, perr := strconv.ParseInt(bl.Value, 0, 64); perr == nil {
						out[id.Name] = v
					}
				}
			}
		}
	}
	return out, nil
}

func collectFuncIdents(fn *ast.FuncDecl) (idents map[string]bool, sels map[string]bool, calls map[string]bool) {
	idents = make(map[string]bool)
	sels = make(map[string]bool)
	calls = make(map[string]bool)
	if fn == nil || fn.Body == nil {
		return
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			idents[x.Name] = true
		case *ast.SelectorExpr:
			sels[x.Sel.Name] = true
		case *ast.CallExpr:
			switch fnExpr := x.Fun.(type) {
			case *ast.Ident:
				calls[fnExpr.Name] = true
			case *ast.SelectorExpr:
				calls[fnExpr.Sel.Name] = true
			}
		}
		return true
	})
	return
}

func auditSchedCoreZeroBrainSplit(modelSrc string, rtFiles map[string]string) []string {
	var errs []string
	modelConsts, err := parseConstIntMap(modelSrc)
	if err != nil {
		return []string{fmt.Sprintf("parse formal model: %v", err)}
	}
	schedSrc, ok := rtFiles["sched.go"]
	if !ok {
		return []string{"missing runtime/sched.go"}
	}
	rtConsts, err := parseConstIntMap(schedSrc)
	if err != nil {
		return []string{fmt.Sprintf("parse runtime/sched.go: %v", err)}
	}

	constPairs := [][2]string{
		{"modelGExecStackless", "gExecStackless"},
		{"modelGExecDirectThread", "gExecDirectThread"},
		{"modelGExecStackful", "gExecStackful"},
		{"modelGRoleNormal", "gRoleNormal"},
		{"modelGRoleMain", "gRoleMain"},
		{"modelGRoleForeignExt", "gRoleForeignExt"},
		{"modelGParkNone", "gParkNone"},
		{"modelGParkParking", "gParkParking"},
		{"modelGParkWaiting", "gParkWaiting"},
		{"modelGParkWoken", "gParkWoken"},
	}
	for _, pair := range constPairs {
		mv, mok := modelConsts[pair[0]]
		rv, rok := rtConsts[pair[1]]
		if !mok {
			errs = append(errs, fmt.Sprintf("formal model missing const %s", pair[0]))
		} else if !rok {
			errs = append(errs, fmt.Sprintf("runtime/sched.go missing const %s", pair[1]))
		} else if mv != rv {
			errs = append(errs, fmt.Sprintf("constant drift: %s=%d != runtime %s=%d", pair[0], mv, pair[1], rv))
		}
	}

	// Parse every runtime file and verify:
	//  1. Zero legacy isMainCoro references or g.isMain field accesses.
	//  2. Zero duplicated inline suspendability / direct-park flag checks outside
	//     single-source helpers (rtCanSuspendOn, usesDirectPark).
	//  3. Required 1:1 transition structures in rtNeedsDirectMPark, rtIsExtG,
	//     rtWakeExtPoller, rtNetpollReleaseOwner, rtSysmonNeedsPoller,
	//     rtSysmonPollerStalled, and rtWorkerLoop.
	funcs := make(map[string]*ast.FuncDecl)
	fileCallsCanSuspendOn := make(map[string]bool)
	names := make([]string, 0, len(rtFiles))
	for name := range rtFiles {
		names = append(names, name)
	}
	slices.Sort(names)

	fset := token.NewFileSet()
	for _, name := range names {
		f, perr := parser.ParseFile(fset, name, rtFiles[name], 0)
		if perr != nil {
			errs = append(errs, fmt.Sprintf("parse %s: %v", name, perr))
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				if x.Name == "isMainCoro" {
					errs = append(errs, fmt.Sprintf("%s: forbidden legacy identifier isMainCoro", name))
				}
			case *ast.SelectorExpr:
				if x.Sel.Name == "isMain" {
					// Only mState.isMain is allowed (g uses immutable g.role).
					base := ""
					switch b := x.X.(type) {
					case *ast.Ident:
						base = b.Name
					case *ast.SelectorExpr:
						base = b.Sel.Name
					}
					if base != "mp" && base != "gMainM" && base != "dispM" && base != "m" {
						errs = append(errs, fmt.Sprintf("%s: unexpected .isMain access on %q (use g.role for *g)", name, base))
					}
				}
			}
			return true
		})

		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			fnName := fn.Name.Name
			funcs[fnName] = fn
			_, _, calls := collectFuncIdents(fn)
			if calls["rtCanSuspendOn"] {
				fileCallsCanSuspendOn[name] = true
			}
			// Forbid duplicated inline suspendability/direct-park boolean predicates
			// outside the single-source helpers (rtCanSuspendOn, usesDirectPark).
			if fnName != "rtCanSuspendOn" && fnName != "usesDirectPark" {
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					be, ok := n.(*ast.BinaryExpr)
					if !ok || (be.Op != token.LAND && be.Op != token.LOR) {
						return true
					}
					exprSels := make(map[string]bool)
					ast.Inspect(be, func(sub ast.Node) bool {
						if se, ok := sub.(*ast.SelectorExpr); ok {
							exprSels[se.Sel.Name] = true
						}
						return true
					})
					if exprSels["activeLoop"] && exprSels["lockedCount"] {
						errs = append(errs, fmt.Sprintf("%s:%s duplicates activeLoop+lockedCount predicate (use rtCanSuspendOn)", name, fnName))
						return false
					}
					if exprSels["execKind"] && exprSels["lockedCount"] {
						errs = append(errs, fmt.Sprintf("%s:%s duplicates execKind+lockedCount predicate (use rtCanSuspendOn or usesDirectPark)", name, fnName))
						return false
					}
					return true
				})
			}
		}
	}

	for _, reqFile := range []string{"chan_sudog.go", "select.go", "select_slow.go", "netpoll.go", "sched_coro.go"} {
		if _, exists := rtFiles[reqFile]; exists && !fileCallsCanSuspendOn[reqFile] {
			errs = append(errs, fmt.Sprintf("%s must route suspendability through single-source rtCanSuspendOn", reqFile))
		}
	}

	// Verify 1:1 structural parity for core scheduler transitions.
	checkFunc := func(name string, require func(idents, sels, calls map[string]bool)) {
		fn, ok := funcs[name]
		if !ok {
			errs = append(errs, fmt.Sprintf("missing core runtime function %s", name))
			return
		}
		idents, sels, calls := collectFuncIdents(fn)
		require(idents, sels, calls)
	}
	checkFunc("rtNeedsDirectMPark", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtNeedsDirectMPark"]
		hasNegatedCall := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			u, ok := n.(*ast.UnaryExpr)
			if !ok || u.Op != token.NOT {
				return true
			}
			c, ok := u.X.(*ast.CallExpr)
			if !ok {
				return true
			}
			if id, ok := c.Fun.(*ast.Ident); ok && id.Name == "rtCanSuspendOn" {
				hasNegatedCall = true
			}
			return true
		})
		if !hasNegatedCall {
			errs = append(errs, "rtNeedsDirectMPark must negate rtCanSuspendOn via unary !rtCanSuspendOn")
		}
	})
	checkFunc("rtIsExtG", func(idents, sels, calls map[string]bool) {
		if !idents["gRoleForeignExt"] || !sels["role"] {
			errs = append(errs, "rtIsExtG must check gp.role == gRoleForeignExt")
		}
	})
	checkFunc("rtWakeExtPoller", func(idents, sels, calls map[string]bool) {
		if !idents["rtMainParked"] || !calls["rtWakeMainM"] {
			errs = append(errs, "rtWakeExtPoller must wake parked gMainM (rtMainParked -> rtWakeMainM)")
		}
	})
	checkFunc("rtNetpollReleaseOwner", func(idents, sels, calls map[string]bool) {
		if !calls["rtExtTimerWaiterCount"] || !calls["rtWakeExtPoller"] {
			errs = append(errs, "rtNetpollReleaseOwner must hand off pending external timer waiters via rtWakeExtPoller")
		}
		fn := funcs["rtNetpollReleaseOwner"]
		extInElse := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ifs, ok := n.(*ast.IfStmt)
			if !ok || ifs.Else == nil {
				return true
			}
			ast.Inspect(ifs.Else, func(en ast.Node) bool {
				if id, ok := en.(*ast.Ident); ok && id.Name == "rtExtTimerWaiterCount" {
					extInElse = true
				}
				return true
			})
			return true
		})
		if extInElse {
			errs = append(errs, "rtNetpollReleaseOwner must check external timer waiters independently of rtPollWaiterCount else branch")
		}
	})
	checkFunc("rtShrinkDetachRetiredPsSTW", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtShrinkDetachRetiredPsSTW"]
		guarded := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ifs, ok := n.(*ast.IfStmt)
			if !ok {
				return true
			}
			condHasMPID := false
			ast.Inspect(ifs.Cond, func(cn ast.Node) bool {
				if se, ok := cn.(*ast.SelectorExpr); ok && se.Sel.Name == "id" {
					condHasMPID = true
				}
				return true
			})
			bodyHasDetached := false
			ast.Inspect(ifs.Body, func(bn ast.Node) bool {
				if id, ok := bn.(*ast.Ident); ok && id.Name == "rtDetachedMs" {
					bodyHasDetached = true
				}
				return true
			})
			if condHasMPID && bodyHasDetached {
				guarded = true
			}
			return true
		})
		if !guarded {
			errs = append(errs, "rtShrinkDetachRetiredPsSTW must guard rtDetachedMs accounting with mp.id >= 0")
		}
	})
	for _, fnName := range []string{"rtSysmonNeedsPoller", "rtSysmonPollerStalled"} {
		checkFunc(fnName, func(idents, sels, calls map[string]bool) {
			if !idents["rtTimedParkers"] {
				errs = append(errs, fmt.Sprintf("%s must check rtTimedParkers == 0", fnName))
			}
			if calls["rtIdleWorkerCount"] || idents["rtMainParked"] {
				errs = append(errs, fmt.Sprintf("%s must not assume rtIdleWorkerCount/rtMainParked implies a finite timer deadline", fnName))
			}
		})
	}
	checkFunc("rtWorkerLoop", func(idents, sels, calls map[string]bool) {
		if !idents["rtTimedParkers"] {
			errs = append(errs, "rtWorkerLoop must maintain rtTimedParkers around timed osFutexWait")
		}
	})
	checkFunc("rtExtCallbackCleanupBeforeIdle", func(idents, sels, calls map[string]bool) {
		if !calls["rtExtClearTLS"] {
			errs = append(errs, "rtExtCallbackCleanupBeforeIdle must detach mp.tls via rtExtClearTLS before mCStateIdle")
		}
	})
	checkFunc("rtPreemptSetSTW", func(idents, sels, calls map[string]bool) {
		if !sels["tlsGate"] {
			errs = append(errs, "rtPreemptSetSTW must pin gcExtThreadNode.tlsGate around foreign mp.tls write")
		}
	})
	return errs
}

// TestFormalSchedCoreZeroBrainSplitParity enforces 1:1 constant and structural
// parity between internal/runtime/gc/sched_unified_core_model_test.go and the
// live runtime overlay files, proving zero duplicated 5-flag predicates remain
// and verifying all self-mutants are rejected.
func TestFormalSchedCoreZeroBrainSplitParity(t *testing.T) {
	modelBytes, err := os.ReadFile(filepath.Join("..", "gc", "sched_unified_core_model_test.go"))
	if err != nil {
		t.Fatalf("read formal model: %v", err)
	}
	normalizeLF := func(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }
	modelSrc := normalizeLF(string(modelBytes))
	rtDir := filepath.Join("_files", "runtime")
	entries, err := os.ReadDir(rtDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", rtDir, err)
	}
	rtFiles := make(map[string]string)
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") || strings.HasSuffix(ent.Name(), "_test.go") {
			continue
		}
		b, rerr := os.ReadFile(filepath.Join(rtDir, ent.Name()))
		if rerr != nil {
			t.Fatalf("read %s: %v", ent.Name(), rerr)
		}
		rtFiles[ent.Name()] = normalizeLF(string(b))
	}

	if errs := auditSchedCoreZeroBrainSplit(modelSrc, rtFiles); len(errs) != 0 {
		t.Fatalf("zero-brain-split parity check failed:\n  %s", strings.Join(errs, "\n  "))
	}
	t.Logf("Zero-brain-split parity audit PASSED across %d runtime files (10 constants, 0 duplicated predicates, 1:1 poller/park transitions)", len(rtFiles))

	cloneMap := func(m map[string]string) map[string]string {
		out := make(map[string]string, len(m))
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	replaceOnce := func(t *testing.T, files map[string]string, name, oldStr, newStr string) {
		t.Helper()
		src, ok := files[name]
		if !ok {
			t.Fatalf("missing runtime file %s", name)
		}
		if !strings.Contains(src, oldStr) {
			t.Fatalf("mutant needle not found in %s: %q", name, oldStr)
		}
		files[name] = strings.Replace(src, oldStr, newStr, 1)
	}

	mutants := []struct {
		name      string
		mutate    func(t *testing.T, model string, files map[string]string) (string, map[string]string)
		wantMatch string
	}{
		{
			name: "Mutant_ConstantDrift",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched.go", "gExecDirectThread uint32 = 0", "gExecDirectThread uint32 = 9")
				return model, f
			},
			wantMatch: "constant drift",
		},
		{
			name: "Mutant_NeedsDirectMParkInvertedPolarity",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_main.go", "!rtCanSuspendOn(mp, gp)", "rtCanSuspendOn(mp, gp)")
				return model, f
			},
			wantMatch: "rtNeedsDirectMPark must negate rtCanSuspendOn",
		},
		{
			name: "Mutant_NetpollReleaseMaskedByOrdinaryPoll",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_main.go",
					"\tif rtPollWaiterCount() > 0 {\n\t\trtWakeP()\n\t}\n\tif rtExtPollWaiterCount() > 0 || (rtExtTimerWaiterCount() > 0 && rtAtomicLoad64(&rtTimerActiveMask) != 0) {\n\t\trtWakeExtPoller()\n\t}",
					"\tif rtPollWaiterCount() > 0 {\n\t\trtWakeP()\n\t} else if rtExtTimerWaiterCount() > 0 && rtAtomicLoad64(&rtTimerActiveMask) != 0 {\n\t\trtWakeExtPoller()\n\t}")
				return model, f
			},
			wantMatch: "rtNetpollReleaseOwner must check external timer waiters independently",
		},
		{
			name: "Mutant_ShrinkDetachedMsIncludesForeignM",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go", "if mp.id >= 0 {", "if true {")
				return model, f
			},
			wantMatch: "rtShrinkDetachRetiredPsSTW must guard rtDetachedMs accounting with mp.id >= 0",
		},
		{
			name: "Mutant_DuplicatedActiveLoopLockedPredicate",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				f["select.go"] += "\nfunc badSelectCheck(mp *mState, gp *g) bool { return mp.activeLoop && gp.lockedCount == 0 }\n"
				return model, f
			},
			wantMatch: "duplicates activeLoop+lockedCount",
		},
		{
			name: "Mutant_LegacyIsMainCoroReintroduced",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				f["netpoll.go"] += "\nfunc badLegacy(gp *g) bool { return gp.isMainCoro != 0 }\n"
				return model, f
			},
			wantMatch: "forbidden legacy identifier isMainCoro",
		},
		{
			name: "Mutant_WakeExtPollerOmitsMainM",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				const needle = "if rtAtomicLoadSeq32(&rtMainParked) != 0 {\n\t\trtWakeMainM()\n\t\treturn\n\t}"
				replaceOnce(t, f, "sched_main.go", needle, "")
				return model, f
			},
			wantMatch: "rtWakeExtPoller must wake parked gMainM",
		},
		{
			name: "Mutant_SysmonRevertsToIdleWorkerHeuristic",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_sysmon.go", "rtAtomicLoadSeq32(&rtTimedParkers) == 0", "rtIdleWorkerCount() == 0")
				return model, f
			},
			wantMatch: "rtSysmonNeedsPoller must check rtTimedParkers",
		},
		{
			name: "Mutant_ExtIdleOmitsClearTLS",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "cgo_ext_thread.go", "rtExtClearTLS(mp)", "_ = mp")
				return model, f
			},
			wantMatch: "rtExtCallbackCleanupBeforeIdle must detach mp.tls",
		},
	}

	// Verify CRLF checkouts (e.g. Windows core.autocrlf) normalize cleanly so
	// every mutant mutates the source and gets rejected identically.
	crlfModel := normalizeLF(strings.ReplaceAll(modelSrc, "\n", "\r\n"))
	crlfFiles := make(map[string]string, len(rtFiles))
	for k, v := range rtFiles {
		crlfFiles[k] = normalizeLF(strings.ReplaceAll(v, "\n", "\r\n"))
	}

	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			m, f := tc.mutate(t, crlfModel, crlfFiles)
			if m == crlfModel && maps.Equal(f, crlfFiles) {
				t.Fatalf("mutant %s was a no-op", tc.name)
			}
			errs := auditSchedCoreZeroBrainSplit(m, f)
			for _, e := range errs {
				if strings.Contains(e, tc.wantMatch) {
					t.Logf("mutant %s rejected cleanly: %s", tc.name, e)
					return
				}
			}
			t.Fatalf("mutant %s was NOT caught (want %q, got %v)", tc.name, tc.wantMatch, errs)
		})
	}
}
