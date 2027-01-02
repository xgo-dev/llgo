package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

// TestRuntimePerfTheoreticalLimitGate deterministically locks core runtime
// allocator, GC concurrency, RSS, heap-bitmap, and wakeup invariants so
// regressions in web throughput, P99 latency, MaxRSS, or small-object boxing
// fail fast at unit-test time.
func TestRuntimePerfTheoreticalLimitGate(t *testing.T) {
	t.Parallel()

	resolve := func(goos, goarch string) map[string]string {
		t.Helper()
		ps, err := overlay.Resolve("runtime", overlay.Config{
			Target:  &target.Spec{GOOS: goos, GOARCH: goarch},
			GoMinor: 27,
		})
		if err != nil {
			t.Fatalf("Resolve(runtime, %s/%s): %v", goos, goarch, err)
		}
		out := make(map[string]string, len(ps.Sources))
		for _, sf := range ps.Sources {
			out[sf.Name] = strings.ReplaceAll(string(sf.Src), "\r\n", "\n")
		}
		return out
	}

	darwinSrc := resolve("darwin", "arm64")
	linuxSrc := resolve("linux", "amd64")

	// 1. Sharded per-bin gcCentral leaf lock: strict non-nesting with gcHeapLock
	//    and zero OS memory syscalls while holding a per-bin central lock.
	centralSrc := linuxSrc["gc_central.go"]
	if centralSrc == "" {
		t.Fatal("missing runtime overlay source gc_central.go")
	}
	if !strings.Contains(centralSrc, "gcCentral [gcNumBins]gcCentralBin") ||
		!strings.Contains(centralSrc, "gcCentralPadBytes") {
		t.Fatal("gc_central.go must define cache-line-padded gcCentral [gcNumBins]gcCentralBin")
	}

	// Verify desktop padding == 96 bytes (128B cache-line isolation) and freestanding == 0.
	checkConstInt := func(src, file, name string, want int64) {
		t.Helper()
		f, err := parser.ParseFile(token.NewFileSet(), file, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, sp := range gd.Specs {
				vs, ok := sp.(*ast.ValueSpec)
				if !ok || len(vs.Names) == 0 || vs.Names[0].Name != name {
					continue
				}
				lit, ok := vs.Values[0].(*ast.BasicLit)
				if !ok {
					t.Fatalf("%s:%s must be an integer literal", file, name)
				}
				got, err := strconv.ParseInt(lit.Value, 0, 64)
				if err != nil {
					t.Fatalf("parse %s:%s=%q: %v", file, name, lit.Value, err)
				}
				if got != want {
					t.Fatalf("%s:%s = %d, want %d", file, name, got, want)
				}
				return
			}
		}
		t.Fatalf("%s missing const %s", file, name)
	}
	checkConstInt(linuxSrc["tables_default.go"], "tables_default.go", "gcCentralPadBytes", 96)

	// AST audit: no runtime function may hold gcHeapLock and gcCentral[...].lock
	// simultaneously or call OS memory syscalls while holding gcCentral[...].lock.
	for name, src := range linuxSrc {
		if !strings.HasPrefix(name, "gc_") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			var hasHeapLock, hasCentralLock, hasOSSyscall bool
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				ce, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch fun := ce.Fun.(type) {
				case *ast.SelectorExpr:
					if id, ok := fun.X.(*ast.Ident); ok && id.Name == "gcHeapLock" && fun.Sel.Name == "lock" {
						hasHeapLock = true
					}
					if fun.Sel.Name == "lock" {
						if sel, ok := fun.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "lock" {
							hasCentralLock = true
						} else if idx, ok := fun.X.(*ast.IndexExpr); ok {
							if id, ok := idx.X.(*ast.Ident); ok && id.Name == "gcCentral" {
								hasCentralLock = true
							}
						} else if id, ok := fun.X.(*ast.Ident); ok && (id.Name == "cb" || id.Name == "c") {
							if strings.Contains(src, "&gcCentral[") {
								hasCentralLock = true
							}
						}
					}
				case *ast.Ident:
					switch fun.Name {
					case "osMmap", "osMunmap", "osMadviseDontNeed":
						hasOSSyscall = true
					}
				}
				return true
			})
			if hasHeapLock && hasCentralLock && fd.Name.Name != "gcAllocSmallSpan" {
				t.Errorf("%s:%s touches both gcHeapLock and gcCentral lock; keep locks strictly non-nested", name, fd.Name.Name)
			}
			if hasCentralLock && hasOSSyscall {
				t.Errorf("%s:%s performs OS memory syscall while touching gcCentral lock", name, fd.Name.Name)
			}
		}
	}

	// 2. Right-sized native OS small spans (16 KiB for cls <= 15, 64 KiB for cls >= 16).
	heapSrc := linuxSrc["gc_heap.go"]
	if !strings.Contains(heapSrc, "gcSmallSpan16K") ||
		!strings.Contains(heapSrc, "cls <= 15") ||
		!strings.Contains(heapSrc, "return gcSmallSpan16K") {
		t.Fatal("gc_heap.go:gcSmallSpanBytes lost 16 KiB small-span sizing for cls <= 15 (<= 2048 B)")
	}

	// 3. Time-aware idle-span aging with immediate reclamation on forced cycles.
	sweepSrc := linuxSrc["gc_sweep.go"]
	sweepConcSrc := linuxSrc["gc_sweep_conc.go"]
	if !strings.Contains(heapSrc, "idleSinceNs") ||
		!strings.Contains(sweepSrc, "gcIdleAgeMinNs") ||
		!strings.Contains(sweepSrc, "gcSweepTrimForced") ||
		!strings.Contains(sweepConcSrc, "gcSweepTrimForced") {
		t.Fatal("gc_heap.go/gc_sweep.go/gc_sweep_conc.go lost time-aware idle-span aging or forced-cycle immediate reclamation")
	}

	// 4. Bounded concurrent mark worker wakeup (never blindly wake rtNumProcs()-1).
	concSrc := linuxSrc["gc_mark_concurrent.go"]
	if !strings.Contains(concSrc, "func gcWakeMarkWorkers()") ||
		!strings.Contains(concSrc, "gcWorkFullCnt") ||
		!strings.Contains(concSrc, "gcConcTargetWorkers") {
		t.Fatal("gc_mark_concurrent.go:gcWakeMarkWorkers lost bounded wakeup by work/target")
	}
	if idx := strings.Index(concSrc, "func gcWakeMarkWorkers()"); idx >= 0 {
		end := strings.Index(concSrc[idx+1:], "\nfunc ")
		body := concSrc[idx:]
		if end > 0 {
			body = concSrc[idx : idx+1+end]
		}
		if strings.Contains(body, "rtNumProcs()-1") || strings.Contains(body, "rtNumProcs() - 1") {
			t.Fatal("gc_mark_concurrent.go:gcWakeMarkWorkers must not unconditionally wake rtNumProcs()-1 threads")
		}
	}

	// 5. Darwin osFutexWake early-exit on -ENOENT (r < 0 && r != -darwinEINTR).
	darwinOSSrc := darwinSrc["os_darwin.go"]
	if !strings.Contains(darwinOSSrc, "r < 0 && r != -darwinEINTR") {
		t.Fatal("os_darwin.go:osFutexWake lost early-exit on zero remaining waiters")
	}

	// 6. Fast small-object & slice heapBits + pure-pointer skip + word-aligned convTCopy.
	hbSrc := linuxSrc["gc_heapbits.go"]
	for _, want := range []string{
		"func rtTypeNeedsSmallHeapBits(",
		"for ; off+elemWords <= nWords; off += elemWords",
		"*gcHeapBitsWord(sp.heapBits, i) = ^uint64(0)",
	} {
		if !strings.Contains(hbSrc, want) {
			t.Fatalf("gc_heapbits.go missing expected fast-path invariant %q", want)
		}
	}
	if !strings.Contains(linuxSrc["alloc.go"], "rtTypeNeedsSmallHeapBits(rt)") ||
		!strings.Contains(linuxSrc["gc_uninit.go"], "rtTypeNeedsSmallHeapBits(rt)") {
		t.Fatal("alloc.go and gc_uninit.go must guard gcSetSmallHeapBits with rtTypeNeedsSmallHeapBits(rt)")
	}
	if !strings.Contains(linuxSrc["core.go"], "func convTCopy(") {
		t.Fatal("core.go lost word-aligned inline convTCopy fast path")
	}
}
