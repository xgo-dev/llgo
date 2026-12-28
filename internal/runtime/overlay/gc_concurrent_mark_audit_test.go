package overlay_test

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TestConcurrentGCMarkStaticInvariants verifies cross-target overlay selection,
// bare-metal freestanding compilation (-gc=compact -scheduler=none and
// -gc=compact -scheduler=cooperative), lock/syscall safety, division-free math,
// lock-free write-barrier hot paths, and zero fast-path allocation regression.
func TestConcurrentGCMarkStaticInvariants(t *testing.T) {
	t.Parallel()

	t.Run("OverlayResolutionAndBareMetalCompile", func(t *testing.T) {
		t.Parallel()

		concFiles := []string{"gc_workbuf.go", "gc_wbbuf.go", "gc_mark_concurrent.go"}
		hostCases := []struct{ goos, goarch string }{
			{"darwin", "arm64"},
			{"linux", "amd64"},
			{"linux", "arm64"},
			{"windows", "amd64"},
			{"wasip1", "wasm"},
		}
		for _, hc := range hostCases {
			spec := resolveSpec(t, hc.goos, hc.goarch)
			ps, err := overlay.Resolve("runtime", overlay.Config{Target: spec, GoMinor: 27})
			if err != nil {
				t.Fatalf("Resolve(%s/%s): %v", hc.goos, hc.goarch, err)
			}
			names := make([]string, 0, len(ps.Sources))
			for _, sf := range ps.Sources {
				names = append(names, sf.Name)
			}
			for _, want := range concFiles {
				if !slices.Contains(names, want) {
					t.Errorf("%s/%s: missing %s", hc.goos, hc.goarch, want)
				}
			}
			if slices.Contains(names, "gc_conc_stub.go") {
				t.Errorf("%s/%s: unexpected gc_conc_stub.go", hc.goos, hc.goarch)
			}
		}

		cm4, err := target.Resolve("", "", "cortex-m4")
		if err != nil {
			t.Fatalf("target.Resolve(cortex-m4): %v", err)
		}
		bmCases := []struct {
			name        string
			gcProfile   string
			scheduler   string
			capsProfile gc.Profile
			wantFiles   []string
			forbidFiles []string
			compileLIR  bool
		}{
			{
				name:        "compact_sched_none",
				gcProfile:   "compact",
				scheduler:   "none",
				capsProfile: gc.ProfileTiny,
				wantFiles:   []string{"gc_heap.go", "gc_workbuf.go", "gc_wbbuf.go", "gc_mark_concurrent.go"},
				forbidFiles: []string{"gc_conc_stub.go", "alloc_bump.go"},
				compileLIR:  true,
			},
			{
				name:        "compact_cooperative",
				gcProfile:   "compact",
				scheduler:   "cooperative",
				capsProfile: gc.ProfileTiny,
				wantFiles:   []string{"gc_heap.go", "gc_workbuf.go", "gc_wbbuf.go", "gc_mark_concurrent.go"},
				forbidFiles: []string{"gc_conc_stub.go", "alloc_bump.go"},
				compileLIR:  true,
			},
			{
				name:        "nogc_cooperative",
				gcProfile:   "none",
				scheduler:   "cooperative",
				capsProfile: gc.ProfileNoGC,
				wantFiles:   []string{"alloc_bump.go", "sched.go", "gc_conc_stub.go"},
				forbidFiles: []string{"gc_workbuf.go", "gc_wbbuf.go", "gc_mark_concurrent.go"},
				compileLIR:  false,
			},
			{
				name:        "nogc_sched_none",
				gcProfile:   "none",
				scheduler:   "none",
				capsProfile: gc.ProfileNoGC,
				wantFiles:   []string{"alloc_bump.go", "sched_baremetal.go"},
				forbidFiles: []string{"gc_workbuf.go", "gc_wbbuf.go", "gc_mark_concurrent.go", "gc_conc_stub.go"},
				compileLIR:  false,
			},
		}
		for _, bc := range bmCases {
			t.Run(bc.name, func(t *testing.T) {
				cfg := overlay.Config{
					Target:    cm4,
					GoMinor:   27,
					GCProfile: bc.gcProfile,
					Scheduler: bc.scheduler,
				}
				ps, err := overlay.Resolve("runtime", cfg)
				if err != nil {
					t.Fatalf("Resolve(cortex-m4/%s): %v", bc.name, err)
				}
				names := make([]string, 0, len(ps.Sources))
				for _, sf := range ps.Sources {
					names = append(names, sf.Name)
				}
				for _, want := range bc.wantFiles {
					if !slices.Contains(names, want) {
						t.Errorf("cortex-m4/%s: missing %s", bc.name, want)
					}
				}
				for _, forbid := range bc.forbidFiles {
					if slices.Contains(names, forbid) {
						t.Errorf("cortex-m4/%s: unexpected %s", bc.name, forbid)
					}
				}
				rep, err := overlay.AuditLinknames(cfg)
				if err != nil {
					t.Fatalf("AuditLinknames(cortex-m4/%s): %v", bc.name, err)
				}
				if len(rep.MissingCompilerABI) > 0 {
					t.Fatalf("cortex-m4/%s: missing compiler ABI symbols: %v", bc.name, rep.MissingCompilerABI)
				}
				if bc.compileLIR {
					art := getSharedRuntimePipeline(t, cm4, runtimePipelineConfig{
						freestanding:  true,
						goMinor:       27,
						gcProfile:     bc.gcProfile,
						scheduler:     bc.scheduler,
						optLevel:      backend.OptO2,
						gcCapsProfile: bc.capsProfile,
					})
					if art == nil || art.cgu == nil {
						t.Fatalf("cortex-m4/%s: nil LIR CGU", bc.name)
					}
				}
			})
		}
	})

	t.Run("LockSafetyDivisionFreeAndHotPaths", func(t *testing.T) {
		t.Parallel()
		spec := resolveSpec(t, "darwin", "arm64")
		ps, err := overlay.Resolve("runtime", overlay.Config{Target: spec, GoMinor: 27})
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		byName := make(map[string]string, len(ps.Sources))
		for _, sf := range ps.Sources {
			byName[sf.Name] = string(sf.Src)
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

		osCalls := map[string]bool{
			"osAllocPages":    true,
			"osFreePages":     true,
			"osScavengePages": true,
		}
		lockAcq := map[string]bool{
			"gcHeapLock.lock":     true,
			"gcWorkSlabLock.lock": true,
			"gcWBSlabLock.lock":   true,
		}
		lockRel := map[string]bool{
			"gcHeapLock.unlock":     true,
			"gcWorkSlabLock.unlock": true,
			"gcWBSlabLock.unlock":   true,
		}
		var auditLockedOS func(file, fn string, stmts []ast.Stmt, held int) int
		auditLockedOS = func(file, fn string, stmts []ast.Stmt, held int) int {
			for _, st := range stmts {
				switch s := st.(type) {
				case *ast.ExprStmt:
					if ce, ok := s.X.(*ast.CallExpr); ok {
						name := callName(ce.Fun)
						if lockAcq[name] {
							held++
							continue
						}
						if lockRel[name] {
							if held > 0 {
								held--
							}
							continue
						}
					}
				case *ast.IfStmt:
					before := held
					bodyHeld := auditLockedOS(file, fn, s.Body.List, before)
					if s.Else != nil {
						if eb, ok := s.Else.(*ast.BlockStmt); ok {
							auditLockedOS(file, fn, eb.List, before)
						} else if ei, ok := s.Else.(*ast.IfStmt); ok {
							auditLockedOS(file, fn, []ast.Stmt{ei}, before)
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
					auditLockedOS(file, fn, s.Body.List, held)
					continue
				}
				if held > 0 {
					ast.Inspect(st, func(n ast.Node) bool {
						if ce, ok := n.(*ast.CallExpr); ok && osCalls[callName(ce.Fun)] {
							t.Errorf("%s:%s calls %s while holding runtime lock", file, fn, callName(ce.Fun))
						}
						return true
					})
				}
			}
			return held
		}

		noOSAllocFuncs := map[string]bool{
			"gcConcSetupMarkSTW":         true,
			"gcWorkSeedFromMarkStackSTW": true,
			"gcWBFlushM":                 true,
			"gcWBBufferPtr":              true,
			"gcWBBufferPair":             true,
		}
		wbHotFuncs := map[string]bool{
			"gcWBBufferPtr":  true,
			"gcWBBufferPair": true,
		}

		for _, file := range []string{"gc_workbuf.go", "gc_wbbuf.go", "gc_mark_concurrent.go"} {
			src := byName[file]
			if src == "" {
				t.Fatalf("missing %s", file)
			}
			fset := token.NewFileSet()
			af, err := parser.ParseFile(fset, file, src, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", file, err)
			}
			for _, decl := range af.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				auditLockedOS(file, fn.Name.Name, fn.Body.List, 0)
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if be, ok := n.(*ast.BinaryExpr); ok {
						if be.Op == token.QUO || be.Op == token.REM {
							t.Errorf("%s:%s uses integer division/modulo (%s); keep shift-only", file, fn.Name.Name, be.Op)
						}
					}
					if ce, ok := n.(*ast.CallExpr); ok {
						cn := callName(ce.Fun)
						if noOSAllocFuncs[fn.Name.Name] && osCalls[cn] {
							t.Errorf("%s:%s must not call %s", file, fn.Name.Name, cn)
						}
						if wbHotFuncs[fn.Name.Name] && (lockAcq[cn] || cn == "gcFindObject" || cn == "gcWorkAllocSlab") {
							t.Errorf("%s:%s hot path must not call %s", file, fn.Name.Name, cn)
						}
						if fn.Name.Name == "gcConcScanSlice" && (cn == "gcSTWCheck" || cn == "gcSTWPark") {
							t.Errorf("%s:%s must not park for STW via %s while holding curBuf or worker counters", file, fn.Name.Name, cn)
						}
					}
					return true
				})
				if fn.Name.Name == "gcWorkerRunDedicatedMark" {
					sawScan, sawDecBg := false, false
					for _, st := range fn.Body.List {
						ast.Inspect(st, func(n ast.Node) bool {
							ce, ok := n.(*ast.CallExpr)
							if !ok {
								return true
							}
							cn := callName(ce.Fun)
							if cn == "gcConcScanSlice" {
								sawScan = true
							} else if sawScan && cn == "rtAtomicXadd32" && len(ce.Args) >= 1 {
								if ue, ok := ce.Args[0].(*ast.UnaryExpr); ok {
									if id, ok := ue.X.(*ast.Ident); ok && id.Name == "gcConcBgWorkers" {
										sawDecBg = true
									}
								}
							} else if sawScan && !sawDecBg && (cn == "gcSTWCheck" || cn == "gcSTWPark" || cn == "gcConcTryMarkTerm") {
								t.Errorf("%s:%s calls %s before decrementing gcConcBgWorkers", file, fn.Name.Name, cn)
							}
							return true
						})
					}
					if !sawScan || !sawDecBg {
						t.Errorf("%s:%s missing expected gcConcScanSlice -> gcConcBgWorkers decrement sequence (sawScan=%v sawDecBg=%v)", file, fn.Name.Name, sawScan, sawDecBg)
					}
				}
			}
		}

		// Verify gcAllocObject LIR fast path has zero atomics and zero concurrent-mark symbols.
		cgu := compileRuntimeOverlayCGU(t, spec)
		allocFn := cgu.Func("runtime.gcAllocObject")
		if allocFn == nil {
			t.Fatal("missing runtime.gcAllocObject in LIR")
		}
		for bi := range allocFn.NumBlocks() {
			blk := allocFn.Block(ssa.BlockID(bi))
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op == lir.OpAtomicLoad || v.Op == lir.OpAtomicStore || v.Op == lir.OpAtomicCmpXchg || v.Op == lir.OpAtomicRMW {
					t.Errorf("runtime.gcAllocObject fast path contains unexpected atomic op %v", v.Op)
				}
				sym := v.AuxSym
				if strings.Contains(sym, "gcConc") || strings.Contains(sym, "gcWork") || strings.Contains(sym, "gcWB") {
					t.Errorf("runtime.gcAllocObject fast path unexpectedly references %s", sym)
				}
			}
		}
	})
}

var (
	concTestLLGOOnce sync.Once
	concTestLLGOBin  string
	concTestLLGOErr  error
	concTestCacheDir string
)

func getConcTestLLGO(t *testing.T) (string, string) {
	t.Helper()
	if runtime.GOOS == "windows" || runtime.GOARCH == "wasm" {
		t.Skip("compiled native concurrent GC stress test requires unix host")
	}
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skipf("clang unavailable: %v", err)
	}
	concTestLLGOOnce.Do(func() {
		repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
		if err != nil {
			concTestLLGOErr = fmt.Errorf("resolve repo root: %w", err)
			return
		}
		tmpDir, err := os.MkdirTemp("", "llgo-conc-gc-test-*")
		if err != nil {
			concTestLLGOErr = fmt.Errorf("mkdirtemp: %w", err)
			return
		}
		binPath := filepath.Join(tmpDir, "llgo")
		cacheDir := filepath.Join(tmpDir, "cache")
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			concTestLLGOErr = fmt.Errorf("mkdir cache: %w", err)
			return
		}
		cmd := exec.Command("go", "build", "-o", binPath, "./cmd/llgo")
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "GOWORK=off")
		out, err := cmd.CombinedOutput()
		if err != nil {
			concTestLLGOErr = fmt.Errorf("go build ./cmd/llgo: %v\n%s", err, string(out))
			return
		}
		concTestLLGOBin = binPath
		concTestCacheDir = cacheDir
	})
	if concTestLLGOErr != nil {
		t.Fatalf("build llgo compiler: %v", concTestLLGOErr)
	}
	return concTestLLGOBin, concTestCacheDir
}

func compileLLGOProgram(t *testing.T, llgoBin, cacheDir, mainSrc string) string {
	t.Helper()
	workDir := t.TempDir()
	goMod := "module concgctest\n\ngo 1.24\n"
	if err := os.WriteFile(filepath.Join(workDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "main.go"), []byte(mainSrc), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	outBin := filepath.Join(workDir, "prog")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, llgoBin, "build", "-o", outBin, ".")
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(), "LLGO_CACHE="+cacheDir, "GOWORK=off")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("llgo build failed: %v\n%s", err, out.String())
	}
	return outBin
}

func runCompiledProgram(t *testing.T, bin string, args []string, extraEnv []string, timeout time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(os.Environ(), extraEnv...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("run %s %v (env=%v) failed: %v\noutput:\n%s", filepath.Base(bin), args, extraEnv, err, out.String())
	}
	return out.String()
}

func parseKeyValueMetrics(t *testing.T, out string) map[string]uint64 {
	t.Helper()
	m := make(map[string]uint64)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "METRIC ") {
			continue
		}
		for _, tok := range strings.Fields(line[len("METRIC "):]) {
			k, v, ok := strings.Cut(tok, "=")
			if !ok {
				continue
			}
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				t.Fatalf("bad metric %q in line %q: %v", tok, line, err)
			}
			m[k] = n
		}
	}
	return m
}
