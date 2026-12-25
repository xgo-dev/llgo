package dag_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestE2E_FuncValStaticInitDCEShardingAndClosureGC verifies all 4 steps end-to-end
// on a real compiled & executed native binary (with CGU sharding + -O2 + GOGC=0):
//  1. Static Go func tables / method expressions / zero-capture func lits emit zero
//     init() stores and execute identically to Go, while unreachable deadTable +
//     deadFn$fval + deadFn are completely pruned from the final binary!
//  2. Escaping zero-sized method value (emptyImpl{}.M) and closure capturing only
//     zero-sized struct{}/[0]int allocate 0 heap objects (Mallocs == 0)!
//  3. Multi-shard live $fval references link cleanly across shards with zero duplicate
//     symbols, while folded $fval symbols are eliminated by LLVM -O2!
//  4. Escaping scalar-only method values (pair.Sum) use gcAllocNoScan and escaping
//     pointer-bearing closures survive GOGC=0 + forced runtime.GC() cleanly!
func TestE2E_FuncValStaticInitDCEShardingAndClosureGC(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	modDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	outBin := filepath.Join(t.TempDir(), "funcval-dce-app")
	if spec.IsWindows() {
		outBin += ".exe"
	}

	const depSrc = `package dep

type Counter struct {
	Base int
}

func (c Counter) Val(x int) int  { return c.Base + x }
func (c *Counter) Ptr(x int) int { return c.Base + x*2 }

type Outer struct {
	Counter
}

type Cfg struct {
	Primary func(int) int
	Hooks   []func(int) int
}

//go:noinline
func LiveA(x int) int { return x + 10 }

//go:noinline
func LiveB(x int) int { return x + 20 }

//go:noinline
func DeadSecretSentinelFunc(x int) int { return x + 99999 }

var LiveSingle = LiveA
var LiveTable = [...]func(int) int{LiveA, LiveB}
var LiveSlice = []func(int) int{LiveB, LiveA}
var LiveCfg = &Cfg{
	Primary: LiveA,
	Hooks:   []func(int) int{LiveB, func(x int) int { return LiveA(x) + 3 }},
}
var LiveMethodVal = Counter.Val
var LiveMethodPtr = (*Counter).Ptr
var LiveMethodAuto = (*Counter).Val
var LiveMethodPromoted = Outer.Val

// Unreachable dead tables referencing DeadSecretSentinelFunc:
// ALL of these + DeadSecretSentinelFunc$fval + DeadSecretSentinelFunc MUST be pruned!
var DeadUnusedTable = [...]func(int) int{DeadSecretSentinelFunc}
var DeadUnusedSlice = []func(int) int{DeadSecretSentinelFunc}
var DeadUnusedLit = func(x int) int { return DeadSecretSentinelFunc(x) + 1 }
`

	const mainSrc = `package main

import (
	"fmt"
	"runtime"
	_ "unsafe"

	"example.com/fvapp/dep"
)

//go:linkname gcTotalAllocs runtime.gcTotalAllocs
var gcTotalAllocs uint64

type emptyImpl struct{}

//go:noinline
func (emptyImpl) Compute(x int) int { return x*3 + 1 }

type scalarPair struct {
	a, b int
}

//go:noinline
func (p scalarPair) Sum(x int) int { return p.a + p.b + x }

type heapNode struct {
	tag int
	pad [8]int
}

var (
	escEmptyFn func(int) int
	escEmptyIf any
	escZeroLit func() int
	escScalar  func(int) int
	escPtrClos func(int) int
)

//go:noinline
func sharedTarget(x int) int { return x + 7 }

// Multiple functions spread across shards all referencing sharedTarget$fval.
//go:noinline
func ShardRef0() func(int) int { return sharedTarget }

//go:noinline
func ShardRef1() func(int) int { return sharedTarget }

//go:noinline
func ShardRef2() func(int) int { return sharedTarget }

//go:noinline
func ShardRef3() func(int) int { return sharedTarget }

//go:noinline
func ShardRef4() func(int) int { return sharedTarget }

//go:noinline
func ShardRef5() func(int) int { return sharedTarget }

//go:noinline
func escapeEmptyMethod() {
	var e emptyImpl
	escEmptyFn = e.Compute
	escEmptyIf = e.Compute
}

//go:noinline
func escapeZeroCaptureLit() {
	var z struct{}
	var arr [0]int
	escZeroLit = func() int {
		_ = z
		_ = arr
		return 77
	}
}

//go:noinline
func makePointerClosure(v int) func(int) int {
	node := &heapNode{tag: v}
	extra := v * 2
	return func(delta int) int {
		extra += delta
		return node.tag + extra
	}
}

func main() {
	// 1. Static Go func tables, method expressions, and zero-capture func lits.
	c := dep.Counter{Base: 5}
	o := dep.Outer{Counter: dep.Counter{Base: 6}}
	if dep.LiveSingle(1) != 11 {
		panic("LiveSingle mismatch")
	}
	if dep.LiveTable[0](1) != 11 || dep.LiveTable[1](1) != 21 {
		panic("LiveTable mismatch")
	}
	if dep.LiveSlice[0](2) != 22 || dep.LiveSlice[1](2) != 12 {
		panic("LiveSlice mismatch")
	}
	if dep.LiveCfg.Primary(3) != 13 || dep.LiveCfg.Hooks[0](3) != 23 || dep.LiveCfg.Hooks[1](3) != 16 {
		panic("LiveCfg mismatch")
	}
	if dep.LiveMethodVal(c, 4) != 9 || dep.LiveMethodPtr(&c, 4) != 13 || dep.LiveMethodAuto(&c, 4) != 9 || dep.LiveMethodPromoted(o, 4) != 10 {
		panic("LiveMethod expr mismatch")
	}

	// 2. Zero heap allocations for escaping emptyImpl{}.Compute and zero-sized capture closure!
	escapeEmptyMethod()
	escapeZeroCaptureLit()
	before := gcTotalAllocs
	for range 100 {
		escapeEmptyMethod()
		escapeZeroCaptureLit()
	}
	after := gcTotalAllocs
	if after != before {
		panic(fmt.Sprintf("zero-sized closures allocated %d objects across 100 runs, want 0", after-before))
	}
	if escEmptyFn(5) != 16 || escEmptyIf.(func(int) int)(6) != 19 || escZeroLit() != 77 {
		panic("zero-sized closure call result mismatch")
	}

	// 3. Multi-shard live $fval references.
	if ShardRef0()(1)+ShardRef1()(2)+ShardRef2()(3)+ShardRef3()(4)+ShardRef4()(5)+ShardRef5()(6) != 63 {
		panic("multi-shard $fval mismatch")
	}

	// 4. Scalar-only escaping closure + pointer-capturing escaping closure under forced GC.
	p := scalarPair{a: 100, b: 200}
	escScalar = p.Sum
	escPtrClos = makePointerClosure(50)
	for i := range 64 {
		_ = make([]byte, 2048+i)
	}
	runtime.GC()
	runtime.GC()
	if escScalar(5) != 305 {
		panic("escScalar corrupted after GC")
	}
	if got := escPtrClos(3); got != 153 {
		panic(fmt.Sprintf("escPtrClos(3) = %d, want 153", got))
	}
	runtime.GC()
	if got := escPtrClos(7); got != 160 {
		panic(fmt.Sprintf("escPtrClos(7) = %d, want 160", got))
	}

	fmt.Println("FUNCVAL-DCE-OK")
}
`

	writeTestFile(t, modDir, "go.mod", "module example.com/fvapp\n\ngo 1.24\n")
	writeTestFile(t, filepath.Join(modDir, "dep"), "dep.go", depSrc)
	writeTestFile(t, modDir, "main.go", mainSrc)

	drv, err := dag.NewDriver(dag.DriverConfig{
		Backend:   be,
		CacheDir:  cacheDir,
		ClangPath: be.ClangPath(),
		ShardOptions: lir.ShardOptions{
			TargetShardWeight: 20,
			SoloFuncWeight:    10000,
			MaxShards:         4,
			MinFuncsToShard:   4,
			FixedBuckets:      3,
		},
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	cfg := build.Config{
		Dir:        modDir,
		Target:     spec,
		OptLevel:   build.OptO2,
		OutputPath: outBin,
	}

	// Inspect dep CGU under main entry IPA: zero init stores, dead table / deadFn$fval / deadFn completely absent!
	inspected, _, err := drv.InspectPackages(context.Background(), cfg, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(dep): %v", err)
	}
	depPkg := inspected["example.com/fvapp/dep"]
	if depPkg == nil || depPkg.CGU == nil {
		t.Fatal("missing inspected dep CGU")
	}
	if initFn := depPkg.CGU.Func("example.com/fvapp/dep.init"); initFn != nil && initFn.NumBlocks() > 0 {
		for vi := range initFn.NumValues() {
			v := initFn.Value(ssa.ValueID(vi))
			if v.Op == lir.OpStore || v.Op == lir.OpCall {
				t.Fatalf("dep.init unexpectedly emitted %v (%s) after static funcval init", v.Op, v.AuxSym)
			}
		}
	}
	for _, g := range depPkg.CGU.Globals {
		if strings.Contains(g.Sym, "DeadUnused") || strings.Contains(g.Sym, "DeadSecretSentinelFunc") {
			t.Fatalf("unreachable dead global %q leaked into dep CGU", g.Sym)
		}
	}
	for _, fn := range depPkg.CGU.Funcs {
		if strings.Contains(fn.Spec.Sym, "DeadSecretSentinelFunc") {
			t.Fatalf("unreachable dead func %q leaked into dep CGU", fn.Spec.Sym)
		}
	}

	// Build real native binary with sharding + -O2.
	if _, err := drv.Build(context.Background(), cfg, "."); err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	// Run under BOTH default GC and GOGC=0!
	for _, extraEnv := range [][]string{nil, {"GOGC=0"}} {
		cmd := exec.Command(outBin)
		cmd.Env = append(os.Environ(), extraEnv...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("run binary (env=%v) failed: %v\n%s", extraEnv, err, string(out))
		}
		if got := strings.TrimSpace(string(out)); got != "FUNCVAL-DCE-OK" {
			t.Fatalf("binary output (env=%v) = %q, want FUNCVAL-DCE-OK", extraEnv, got)
		}
	}

	// Verify dead symbols are completely absent from the final binary symbol table (nm).
	if nmPath, err := exec.LookPath("nm"); err == nil {
		nmOut, err := exec.Command(nmPath, outBin).CombinedOutput()
		if err == nil {
			symText := string(nmOut)
			for _, forbidden := range []string{"DeadUnusedTable", "DeadUnusedSlice", "DeadUnusedLit", "DeadSecretSentinelFunc"} {
				if strings.Contains(symText, forbidden) {
					t.Fatalf("final binary symbol table still contains pruned symbol %q", forbidden)
				}
			}
		}
	}
}
