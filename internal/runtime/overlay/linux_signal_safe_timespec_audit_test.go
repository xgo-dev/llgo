package overlay_test

import (
	"go/ast"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
)

// TestLinuxSignalSafeTimespecAndPprofAudit enforces that Linux clock/sleep/futex
// primitives allocate linuxTimespec strictly on the stack with zero heap
// allocations, zero shared per-M/global timespec scratch buffers, and sound
// non-readonly vDSO clock_gettime parameter attributes, and that Unix CPU
// profiling avoids SIGPROF handler/stop races.
func TestLinuxSignalSafeTimespecAndPprofAudit(t *testing.T) {
	t.Parallel()

	tsFuncs := []string{
		"runtime.osNanotime",
		"runtime.osSignalNanotime",
		"runtime.osWalltime",
		"runtime.osSleepNs",
		"runtime.osFutexWait",
	}
	forbiddenCalls := map[string]bool{
		"runtime.gcAlloc":           true,
		"runtime.gcAllocNoScan":     true,
		"runtime.gcAllocObject":     true,
		"runtime.gcAllocObjectSlow": true,
		"runtime.rtAllocZeroed":     true,
	}
	sigHandlerFuncs := []string{
		"runtime.rtProfSigHandler",
		"runtime.rtProfRecordSample",
		"runtime.rtSigHandler",
		"runtime.osSignalNanotime",
	}
	forbiddenSigCalls := map[string]bool{
		"runtime.gcWriteBarrier":            true,
		"runtime.gcWriteBarrierRange":       true,
		"__llgo.inline.gcWriteBarrier":      true,
		"__llgo.inline.gcWriteBarrierRange": true,
		"__llgo.pm.gcWriteBarrier":          true,
		"__llgo.pm.gcWriteBarrierRange":     true,
		"runtime.rtAtomicStorePtrWB":        true,
		"runtime.rtAtomicStoreRelaxedPtrWB": true,
		"(*runtime.rtMutex).lock":           true,
		"(*runtime.rtMutex).lockSlow":       true,
		"runtime.gcAlloc":                   true,
		"runtime.gcAllocNoScan":             true,
		"runtime.gcAllocObject":             true,
		"runtime.gcAllocObjectSlow":         true,
		"runtime.rtAllocZeroed":             true,
		"runtime.vdsoCallClockGettime":      true,
		"runtime.vdsoClockGettime":          true,
		"runtime.osNanotime":                true,
	}
	forbiddenSigLLVMSubstrs := []string{
		`@"runtime.gcWriteBarrier"(`,
		`@"runtime.gcWriteBarrierRange"(`,
		`@"__llgo.inline.gcWriteBarrier"(`,
		`@"__llgo.inline.gcWriteBarrierRange"(`,
		`@"__llgo.pm.gcWriteBarrier"(`,
		`@"__llgo.pm.gcWriteBarrierRange"(`,
		`@"runtime.rtAtomicStorePtrWB"(`,
		`@"runtime.rtAtomicStoreRelaxedPtrWB"(`,
		`@"(*runtime.rtMutex).lock"(`,
		`@"(*runtime.rtMutex).lockSlow"(`,
		`@"runtime.gcAlloc"(`,
		`@"runtime.gcAllocNoScan"(`,
		`@"runtime.gcAllocObject"(`,
		`@"runtime.gcAllocObjectSlow"(`,
		`@"runtime.rtAllocZeroed"(`,
		`@"runtime.vdsoCallClockGettime"(`,
		`@"runtime.vdsoClockGettime"(`,
		`@"runtime.osNanotime"(`,
	}

	// 1. Source/AST audit across linux/arm64, linux/amd64, linux/386.
	for _, goarch := range []string{"arm64", "amd64", "386"} {
		t.Run("ast_linux_"+goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, "linux", goarch)
			idx := parseRuntimeOverlayAST(t, overlay.Config{Target: spec, GoMinor: 27, Freestanding: false})

			for _, file := range []string{"os_linux.go", "sched.go"} {
				src := idx.sources[file]
				if src == "" {
					t.Fatalf("missing overlay source %s", file)
				}
				for _, bad := range []string{"scratchTS", "linuxBootTS", "linuxTSPtr"} {
					if strings.Contains(src, bad) {
						t.Errorf("linux/%s %s must not reference %s", goarch, file, bad)
					}
				}
			}

			// Verify async-signal handlers carry //go:nosplit and //go:nowritebarrierrec.
			for _, fnName := range []string{
				"rtProfSigHandler",
				"rtProfExtractRegs",
				"rtProfRecordSample",
				"rtSigHandler",
				"osSignalNanotime",
			} {
				info := idx.byName[fnName]
				if info == nil || info.decl.Body == nil {
					t.Errorf("linux/%s missing %s", goarch, fnName)
					continue
				}
				if !info.noSplit {
					t.Errorf("linux/%s %s (%s) must carry //go:nosplit", goarch, fnName, info.file)
				}
				if !info.noWBRec {
					t.Errorf("linux/%s %s (%s) must carry //go:nowritebarrierrec", goarch, fnName, info.file)
				}
				if !info.noRace {
					t.Errorf("linux/%s %s (%s) must carry //go:norace", goarch, fnName, info.file)
				}
			}

			// Verify rtProfSigHandler re-checks rtProfActive after incrementing rtProfInHandler.
			sigFn := idx.byName["rtProfSigHandler"]
			if sigFn == nil || sigFn.decl.Body == nil {
				t.Fatalf("linux/%s missing rtProfSigHandler", goarch)
			}
			sawXadd := false
			sawRecheckAfterXadd := false
			ast.Inspect(sigFn.decl.Body, func(n ast.Node) bool {
				ce, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				id, ok := ce.Fun.(*ast.Ident)
				if !ok {
					return true
				}
				if id.Name == "rtAtomicXadd32" && len(ce.Args) >= 1 && exprMentionsIdent(ce.Args[0], "rtProfInHandler") {
					sawXadd = true
				}
				if sawXadd && id.Name == "rtAtomicLoadSeq32" && len(ce.Args) >= 1 && exprMentionsIdent(ce.Args[0], "rtProfActive") {
					sawRecheckAfterXadd = true
				}
				return true
			})
			if !sawXadd || !sawRecheckAfterXadd {
				t.Errorf("linux/%s rtProfSigHandler must increment rtProfInHandler and then SeqCst re-check rtProfActive (xadd=%v recheck=%v)",
					goarch, sawXadd, sawRecheckAfterXadd)
			}

			// Verify rtProfStopTimer drains rtProfInHandler and never resets SIGPROF to rtSigDFL.
			stopFn := idx.byName["rtProfStopTimer"]
			if stopFn == nil || stopFn.decl.Body == nil {
				t.Fatalf("linux/%s missing rtProfStopTimer", goarch)
			}
			sawDrain := false
			sawMakeDFL := false
			ast.Inspect(stopFn.decl.Body, func(n ast.Node) bool {
				ce, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				id, ok := ce.Fun.(*ast.Ident)
				if !ok {
					return true
				}
				if id.Name == "rtAtomicLoadSeq32" && len(ce.Args) >= 1 && exprMentionsIdent(ce.Args[0], "rtProfInHandler") {
					sawDrain = true
				}
				if id.Name == "osSigActionMake" && len(ce.Args) >= 2 && exprMentionsIdent(ce.Args[1], "rtSigDFL") {
					sawMakeDFL = true
				}
				return true
			})
			if !sawDrain || sawMakeDFL {
				t.Errorf("linux/%s rtProfStopTimer must drain rtProfInHandler and never install rtSigDFL (drain=%v makeDFL=%v)",
					goarch, sawDrain, sawMakeDFL)
			}

			// Verify rtPprofReadProfile reads rtProfDataLen atomically before osFutexWait.
			readFn := idx.byName["rtPprofReadProfile"]
			if readFn == nil || readFn.decl.Body == nil {
				t.Fatalf("linux/%s missing rtPprofReadProfile", goarch)
			}
			sawAtomicDataLen := false
			ast.Inspect(readFn.decl.Body, func(n ast.Node) bool {
				ce, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				id, ok := ce.Fun.(*ast.Ident)
				if ok && id.Name == "rtAtomicLoadSeq32" && len(ce.Args) >= 1 && exprMentionsIdent(ce.Args[0], "rtProfDataLen") {
					sawAtomicDataLen = true
				}
				return true
			})
			if !sawAtomicDataLen {
				t.Errorf("linux/%s rtPprofReadProfile must check rtProfDataLen atomically via rtAtomicLoadSeq32", goarch)
			}
		})
	}

	// 2. Full non-freestanding (real vDSO) LIR + post-O2 LLVM IR audit on linux/arm64 and linux/amd64,
	//    plus freestanding LIR audit on linux/386.
	for _, tc := range []struct {
		goarch       string
		freestanding bool
		checkLLVMIR  bool
	}{
		{goarch: "arm64", freestanding: false, checkLLVMIR: true},
		{goarch: "amd64", freestanding: false, checkLLVMIR: true},
		{goarch: "386", freestanding: true, checkLLVMIR: false},
	} {
		t.Run("ir_linux_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, "linux", tc.goarch)
			var cgu *lir.CGU
			var ir string
			if tc.checkLLVMIR {
				art := getSharedRuntimeIR(t, spec, fullOpenWorldConfig(backend.OptO2), backend.OptO2)
				cgu = art.pipe.cgu
				ir = art.ir
			} else {
				cgu = compileRuntimeOverlayCGU(t, spec)
			}

			for _, sym := range tsFuncs {
				fn := cgu.Func(sym)
				if fn == nil {
					t.Errorf("linux/%s missing LIR function %s", tc.goarch, sym)
					continue
				}
				for _, callee := range collectLIRCalls(fn) {
					if forbiddenCalls[callee] {
						t.Errorf("linux/%s LIR %s emits forbidden heap allocation call %s", tc.goarch, sym, callee)
					}
				}
				for bi := range fn.NumBlocks() {
					blk := fn.BlockAt(bi)
					for vi := range blk.NumValues() {
						v := blk.Value(vi)
						if v.Op == lir.OpSymAddr && (v.AuxSym == "runtime.linuxBootTS" || v.AuxSym == "runtime.gTLS") {
							t.Errorf("linux/%s LIR %s must not touch %s (must use stack-local linuxTimespec)",
								tc.goarch, sym, v.AuxSym)
						}
					}
				}
			}

			if !tc.checkLLVMIR {
				return
			}
			if strings.Contains(ir, "linuxBootTS") || strings.Contains(ir, "linuxTSPtr") {
				t.Errorf("linux/%s LLVM IR still references linuxBootTS/linuxTSPtr", tc.goarch)
			}
			for _, sym := range tsFuncs {
				body := extractLLVMFuncBody(ir, `@"`+sym+`"`)
				if body == "" {
					t.Errorf("linux/%s missing LLVM IR definition for %s", tc.goarch, sym)
					continue
				}
				if !strings.Contains(body, "alloca ") {
					t.Errorf("linux/%s LLVM IR %s expected stack alloca for linuxTimespec:\n%s", tc.goarch, sym, body)
				}
				for _, bad := range []string{`@"runtime.gcAlloc"(`, `@"runtime.gcAllocNoScan"(`, `@"runtime.gcAllocObject"(`} {
					if strings.Contains(body, bad) {
						t.Errorf("linux/%s LLVM IR %s calls %s", tc.goarch, sym, bad)
					}
				}
				if sym == "runtime.osNanotime" || sym == "runtime.osSignalNanotime" || sym == "runtime.osWalltime" {
					if strings.Contains(body, "ret i64 0\n") || strings.Contains(body, "ret { i64, i32 } zeroinitializer\n") {
						t.Errorf("linux/%s LLVM IR %s folded return value to 0 (possible readonly misannotation):\n%s",
							tc.goarch, sym, body)
					}
				}
			}

			// Verify async-signal handlers emit ZERO calls (direct or transitive
			// in LIR, and in post-O2 LLVM IR) to gcWriteBarrier, rtMutex.lock,
			// gcAlloc, or vdsoCallClockGettime.
			for _, root := range sigHandlerFuncs {
				if cgu.Func(root) == nil {
					t.Errorf("linux/%s missing LIR function %s", tc.goarch, root)
					continue
				}
				visited := map[string]bool{root: true}
				queue := []string{root}
				for head := 0; head < len(queue); head++ {
					cur := queue[head]
					fn := cgu.Func(cur)
					if fn == nil {
						continue
					}
					for _, callee := range collectLIRCalls(fn) {
						if forbiddenSigCalls[callee] {
							t.Errorf("linux/%s LIR %s transitively calls forbidden async-signal-unsafe %s (via %s)",
								tc.goarch, root, callee, cur)
						}
						if !visited[callee] && cgu.Func(callee) != nil {
							visited[callee] = true
							queue = append(queue, callee)
						}
					}
				}
				body := extractLLVMFuncBody(ir, `@"`+root+`"`)
				if body == "" {
					t.Errorf("linux/%s missing LLVM IR definition for %s", tc.goarch, root)
					continue
				}
				for _, bad := range forbiddenSigLLVMSubstrs {
					if strings.Contains(body, bad) {
						t.Errorf("linux/%s LLVM IR %s calls forbidden async-signal-unsafe %s", tc.goarch, root, bad)
					}
				}
			}
			// Verify vdsoClockGettime and vdsoCallClockGettime never mark the output *linuxTimespec param readonly.
			for _, vdsoSym := range []string{"runtime.vdsoClockGettime", "runtime.vdsoCallClockGettime"} {
				body := extractLLVMFuncBody(ir, `@"`+vdsoSym+`"`)
				if body == "" {
					continue
				}
				header, _, _ := strings.Cut(body, "\n")
				if strings.Contains(header, "readonly") {
					t.Errorf("linux/%s LLVM IR %s header must NOT mark output timespec parameter readonly:\n%s",
						tc.goarch, vdsoSym, header)
				}
			}
		})
	}
}

func exprMentionsIdent(expr ast.Expr, name string) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == name {
			found = true
			return false
		}
		return true
	})
	return found
}
