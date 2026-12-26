package dag_test

import (
	"bytes"
	"context"
	"debug/elf"
	"debug/macho"
	"debug/pe"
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

func binarySymbolNames(t *testing.T, binPath string) []string {
	t.Helper()
	if f, err := macho.Open(binPath); err == nil {
		defer f.Close()
		if f.Symtab == nil {
			t.Fatalf("macho %s has nil symtab", binPath)
		}
		out := make([]string, 0, len(f.Symtab.Syms))
		for _, s := range f.Symtab.Syms {
			out = append(out, s.Name)
		}
		return out
	}
	if f, err := elf.Open(binPath); err == nil {
		defer f.Close()
		syms, err := f.Symbols()
		if err != nil {
			t.Fatalf("elf %s symbols: %v", binPath, err)
		}
		out := make([]string, 0, len(syms))
		for _, s := range syms {
			out = append(out, s.Name)
		}
		return out
	}
	if f, err := pe.Open(binPath); err == nil {
		defer f.Close()
		out := make([]string, 0, len(f.Symbols))
		for _, s := range f.Symbols {
			out = append(out, s.Name)
		}
		return out
	}
	t.Fatalf("unsupported binary format for symbol inspection: %s", binPath)
	return nil
}

func assertSymbolsAbsent(t *testing.T, syms []string, forbidden ...string) {
	t.Helper()
	for _, sym := range syms {
		for _, f := range forbidden {
			if strings.Contains(sym, f) {
				t.Fatalf("binary unexpectedly retained pruned symbol %q (matched %q)", sym, f)
			}
		}
	}
}

func TestE2E_FuncValStaticInitDCEShardingAndClosureGC(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)
	modDir := t.TempDir()
	outBin := filepath.Join(t.TempDir(), "funcval-dce-app")
	if spec.IsWindows() {
		outBin += ".exe"
	}

	writeTestFile(t, modDir, "go.mod", "module example.com/fvapp\n\ngo 1.24\n")
	writeTestFile(t, modDir, "dep/dep.go", `package dep

type Counter struct{ Base int }
func (c Counter) Val(x int) int  { return c.Base + x }
func (c *Counter) Ptr(x int) int { return c.Base + x*2 }
type Outer struct{ Counter }
type Cfg struct {
	Primary func(int) int
	Hooks   []func(int) int
}

//go:noinline
func LiveA(x int) int                  { return x + 10 }
//go:noinline
func LiveB(x int) int                  { return x + 20 }
//go:noinline
func DeadSecretSentinelFunc(x int) int { return x + 99999 }

var LiveSingle = LiveA
var LiveTable = [...]func(int) int{LiveA, LiveB}
var LiveSlice = []func(int) int{LiveB, LiveA}
var LiveCfg = &Cfg{Primary: LiveA, Hooks: []func(int) int{LiveB, func(x int) int { return LiveA(x) + 3 }}}
var LiveMethodVal = Counter.Val
var LiveMethodPtr = (*Counter).Ptr
var LiveMethodAuto = (*Counter).Val
var LiveMethodPromoted = Outer.Val

var DeadUnusedTable = [...]func(int) int{DeadSecretSentinelFunc}
var DeadUnusedSlice = []func(int) int{DeadSecretSentinelFunc}
var DeadUnusedLit = func(x int) int { return DeadSecretSentinelFunc(x) + 1 }
`)
	writeTestFile(t, modDir, "main.go", `package main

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

type scalarPair struct{ a, b int }
//go:noinline
func (p scalarPair) Sum(x int) int { return p.a + p.b + x }

type heapNode struct { tag int; pad [8]int }

var (
	escEmptyFn func(int) int
	escEmptyIf any
	escZeroLit func() int
	escScalar  func(int) int
	escPtrClos func(int) int
)

//go:noinline
func sharedTarget(x int) int { return x + 7 }
//go:noinline
func ShardRef0() func(int) int { return sharedTarget }
//go:noinline
func ShardRef1() func(int) int { return sharedTarget }
//go:noinline
func ShardRef2() func(int) int { return sharedTarget }
//go:noinline
func ShardRef3() func(int) int { return sharedTarget }

//go:noinline
func escapeEmptyMethod() { var e emptyImpl; escEmptyFn = e.Compute; escEmptyIf = e.Compute }
//go:noinline
func escapeZeroCaptureLit() {
	var z struct{}
	var arr [0]int
	escZeroLit = func() int { _ = z; _ = arr; return 77 }
}
//go:noinline
func makePointerClosure(v int) func(int) int {
	node := &heapNode{tag: v}
	extra := v * 2
	return func(delta int) int { extra += delta; return node.tag + extra }
}

func main() {
	c := dep.Counter{Base: 5}
	o := dep.Outer{Counter: dep.Counter{Base: 6}}
	if dep.LiveSingle(1) != 11 || dep.LiveTable[0](1) != 11 || dep.LiveTable[1](1) != 21 ||
		dep.LiveSlice[0](2) != 22 || dep.LiveCfg.Hooks[1](3) != 16 ||
		dep.LiveMethodVal(c, 4) != 9 || dep.LiveMethodPtr(&c, 4) != 13 ||
		dep.LiveMethodAuto(&c, 4) != 9 || dep.LiveMethodPromoted(o, 4) != 10 {
		panic("static funcval mismatch")
	}
	escapeEmptyMethod()
	escapeZeroCaptureLit()
	before := gcTotalAllocs
	for range 100 {
		escapeEmptyMethod()
		escapeZeroCaptureLit()
	}
	if gcTotalAllocs != before {
		panic(fmt.Sprintf("zero-sized closures allocated %d", gcTotalAllocs-before))
	}
	if escEmptyFn(5) != 16 || escEmptyIf.(func(int) int)(6) != 19 || escZeroLit() != 77 {
		panic("zero-sized closure call")
	}
	if ShardRef0()(1)+ShardRef1()(2)+ShardRef2()(3)+ShardRef3()(4) != 38 {
		panic("multi-shard $fval")
	}
	escScalar = scalarPair{a: 100, b: 200}.Sum
	escPtrClos = makePointerClosure(50)
	for i := range 64 {
		_ = make([]byte, 2048+i)
	}
	runtime.GC()
	runtime.GC()
	if escScalar(5) != 305 || escPtrClos(3) != 153 {
		panic("closure GC")
	}
	runtime.GC()
	if escPtrClos(7) != 160 {
		panic("closure GC 2")
	}
	fmt.Println("FUNCVAL-DCE-OK")
}
`)

	drv, err := dag.NewDriver(dag.DriverConfig{
		Backend:   be,
		CacheDir:  sharedE2ECache(t),
		ClangPath: be.ClangPath(),
		ShardOptions: lir.ShardOptions{
			TargetShardWeight: 20, SoloFuncWeight: 10000, MaxShards: 4, MinFuncsToShard: 4, FixedBuckets: 3,
		},
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	cfg := build.Config{Dir: modDir, Target: spec, OptLevel: build.OptO2, OutputPath: outBin}
	inspected, _, err := drv.InspectPackages(context.Background(), cfg, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages: %v", err)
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

	if _, err := drv.Build(context.Background(), cfg, "."); err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	for _, extraEnv := range [][]string{nil, {"GOGC=0"}} {
		cmd := exec.Command(outBin)
		cmd.Env = append(os.Environ(), extraEnv...)
		out, err := cmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "FUNCVAL-DCE-OK" {
			t.Fatalf("run binary (env=%v) failed: err=%v out=%q", extraEnv, err, string(out))
		}
	}
	assertSymbolsAbsent(t, binarySymbolNames(t, outBin),
		"DeadUnusedTable", "DeadUnusedSlice", "DeadUnusedLit", "DeadSecretSentinelFunc")
}

func TestE2E_SpecializeFmtBinaryJSONPrunesSubgraph(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)

	cases := []struct {
		name      string
		minRew    int
		checkWarm bool
		mainSrc   string
	}{
		{
			name:      "fmt_binary",
			minRew:    4,
			checkWarm: true,
			mainSrc: `package main

import ("encoding/binary"; "fmt")

func main() {
	buf := make([]byte, 8)
	binary.LittleEndian.PutUint64(buf, 0x0102030405060708)
	fmt.Printf("hi=%d lo=%d ok=%t\n", binary.BigEndian.Uint32(buf[0:4]), binary.BigEndian.Uint32(buf[4:8]), true)
}
`,
		},
		{
			name:   "json_marshal_unmarshal",
			minRew: 2,
			mainSrc: `package main

import ("encoding/json"; "fmt")

type Meta struct {
	Note string ` + "`json:\"note,omitempty\"`" + `
	Rev  uint32 ` + "`json:\"rev\"`" + `
}
type Item struct {
	ID    int64    ` + "`json:\"id\"`" + `
	Name  string   ` + "`json:\"name\"`" + `
	Score float64  ` + "`json:\"score\"`" + `
	Tags  []string ` + "`json:\"tags\"`" + `
	OK    bool     ` + "`json:\"ok\"`" + `
	Meta  Meta     ` + "`json:\"meta\"`" + `
}

func main() {
	in := Item{ID: 42, Name: "a<b>&\"c\"", Score: 98.75, Tags: []string{"compiler", "goir", "coro", "gc"}, OK: true, Meta: Meta{Rev: 3}}
	b, err := json.Marshal(&in)
	if err != nil { panic(err) }
	var out Item
	if err := json.Unmarshal(b, &out); err != nil { panic(err) }
	fmt.Printf("%s\nid=%d name=%s score=%.2f tags=%d ok=%t rev=%d note=%q\n",
		string(b), out.ID, out.Name, out.Score, len(out.Tags), out.OK, out.Meta.Rev, out.Meta.Note)
}
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			modDir := t.TempDir()
			writeTestFile(t, modDir, "go.mod", "module example.com/spec_"+tc.name+"\n\ngo 1.24\n")
			writeTestFile(t, modDir, "main.go", tc.mainSrc)

			want := runStockGoRunRaw(t, modDir)
			cacheDir := sharedE2ECache(t)
			if tc.checkWarm {
				cacheDir = filepath.Join(t.TempDir(), "cache")
			}
			drv := newTestDriver(t, be, cacheDir)
			cfg := build.Config{
				Dir: modDir, OutputPath: filepath.Join(t.TempDir(), tc.name), Target: spec,
				OptLevel: build.OptO2, GCProfile: "precise", CoroMode: "stackless",
			}
			res, mCold, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
			if err != nil {
				t.Fatalf("BuildWithMetrics(%s): %v", tc.name, err)
			}
			if mCold.SpecializeRewrites < tc.minRew {
				t.Fatalf("%s: SpecializeRewrites = %d, want >= %d", tc.name, mCold.SpecializeRewrites, tc.minRew)
			}
			if mCold.SpecializePackagesPruned == 0 {
				t.Fatalf("%s: expected stdlib subgraph pruning (SpecializePackagesPruned > 0)", tc.name)
			}
			if got := runNativeBinaryRaw(t, res.OutputPath); !bytes.Equal(got, want) {
				t.Fatalf("%s output mismatch vs stock Go:\ngot:\n%s\nwant:\n%s", tc.name, got, want)
			}
			if tc.checkWarm {
				_, mWarm, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
				if err != nil {
					t.Fatalf("warm BuildWithMetrics(%s): %v", tc.name, err)
				}
				if !mWarm.PlanCacheHit || mWarm.CGUsRebuilt != 0 || mWarm.Relinked {
					t.Fatalf("%s: warm rebuild expected cache hit, got %+v", tc.name, mWarm)
				}
			}
		})
	}
}
