package overlay

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDarwinYieldExtPollHandoffAndPanicTraceInvariants(t *testing.T) {
	readOverlaySrc := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("_files", "runtime", name))
		if err != nil {
			t.Fatalf("read runtime/%s: %v", name, err)
		}
		return strings.ReplaceAll(string(b), "\r\n", "\n")
	}
	parseOverlayFunc := func(name, fnName string) *ast.FuncDecl {
		t.Helper()
		src := readOverlaySrc(name)
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse runtime/%s: %v", name, err)
		}
		for _, decl := range file.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Name.Name == fnName {
				return fd
			}
		}
		t.Fatalf("runtime/%s missing func %s", name, fnName)
		return nil
	}

	// 1. Darwin osYield must yield via darwinNanosleep (avoiding XNU's 10ms
	//    sched_yield priority depression) and must not invoke darwinSchedYield.
	osYieldFn := parseOverlayFunc("os_darwin.go", "osYield")
	sawNanosleep := false
	ast.Inspect(osYieldFn.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if id.Name == "darwinNanosleep" {
				sawNanosleep = true
			}
			if id.Name == "darwinSchedYield" {
				t.Error("runtime/os_darwin.go:osYield must not call darwinSchedYield")
			}
		}
		return true
	})
	if !sawNanosleep {
		t.Error("runtime/os_darwin.go:osYield must yield via darwinNanosleep")
	}

	// 2. rtRunCoroChain must hand off to rtWakeExtPoller inside its hop loop
	//    using strong SeqCst owner visibility when foreign waiters exist and
	//    no thread owns rtNetpollOwner.
	runChainFn := parseOverlayFunc("sched_coro.go", "rtRunCoroChain")
	sawLoopExtWaiters, sawLoopSeqOwner, sawLoopWakeExt := false, false, false
	ast.Inspect(runChainFn.Body, func(n ast.Node) bool {
		fl, ok := n.(*ast.ForStmt)
		if !ok {
			return true
		}
		ast.Inspect(fl.Body, func(bn ast.Node) bool {
			if id, ok := bn.(*ast.Ident); ok {
				switch id.Name {
				case "rtExtWaiters":
					sawLoopExtWaiters = true
				case "rtWakeExtPoller":
					sawLoopWakeExt = true
				}
			}
			if call, ok := bn.(*ast.CallExpr); ok {
				if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "rtAtomicLoadSeq32" && len(call.Args) == 1 {
					if u, ok := call.Args[0].(*ast.UnaryExpr); ok {
						if id, ok := u.X.(*ast.Ident); ok && id.Name == "rtNetpollOwner" {
							sawLoopSeqOwner = true
						}
					}
				}
			}
			return true
		})
		return true
	})
	if !sawLoopExtWaiters || !sawLoopSeqOwner || !sawLoopWakeExt {
		t.Errorf("runtime/sched_coro.go:rtRunCoroChain missing hop-loop SeqCst ext-waiter handoff (ext=%v seqOwner=%v wake=%v)",
			sawLoopExtWaiters, sawLoopSeqOwner, sawLoopWakeExt)
	}

	// 3. rtWorkerNetpollBlock else-branch must clear rtNetpollOwner with a
	//    Dekker fence before checking handoff, and must not clear rtNetpollOwner
	//    a second time via rtNetpollReleaseOwner(true).
	netpollSrc := readOverlaySrc("netpoll_batch.go")
	elseNeedle := "rtAtomicStore32(&rtNetpollOwner, 0)\n\t\trtAtomicFence()\n\t\tif exitingMain"
	idx := strings.Index(netpollSrc, elseNeedle)
	if idx < 0 {
		t.Error("runtime/netpoll_batch.go:rtWorkerNetpollBlock must clear rtNetpollOwner + rtAtomicFence before checking handoff")
	} else if end := strings.Index(netpollSrc[idx:], "\n\t}\n"); end > 0 && strings.Contains(netpollSrc[idx:idx+end], "rtNetpollReleaseOwner") {
		t.Error("runtime/netpoll_batch.go:rtWorkerNetpollBlock else-branch must not call rtNetpollReleaseOwner after clearing rtNetpollOwner")
	}

	// 4. callers.go must clamp return PCs at pe.fnAddr+pe.fnSize so raw return
	//    PCs after trailing noreturn calls resolve in runtime.FuncForPC.
	callersSrc := readOverlaySrc("callers.go")
	if !strings.Contains(callersSrc, "if pe.fnSize >= 2 && outPC >= pe.fnAddr+uintptr(pe.fnSize)") {
		t.Error("runtime/callers.go must clamp trailing noreturn return PCs within pe.fnAddr+pe.fnSize")
	}

	// 5. pclntab_panic.go must size rtPanicOverflowRing >= 32 and claim free
	//    slots via CAS before falling back to ring eviction.
	panicSrc := readOverlaySrc("pclntab_panic.go")
	if !strings.Contains(panicSrc, "rtPanicOverflowSize = 32") || !strings.Contains(panicSrc, "rtAtomicCasPtr(&cand.ex, nil, claimed)") {
		t.Error("runtime/pclntab_panic.go must use rtPanicOverflowSize = 32 and lock-free free-slot claiming")
	}
}
