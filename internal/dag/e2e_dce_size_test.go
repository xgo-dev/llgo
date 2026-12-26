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
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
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

func buildDCEModule(t *testing.T, be *llvm.Backend, spec *target.Spec, modName string, files map[string]string) (string, *dag.BuildMetrics) {
	t.Helper()
	drv := newTestDriver(t, be, sharedE2ECache(t))
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/"+modName+"\n\ngo 1.24\n")
	for rel, src := range files {
		writeTestFile(t, modDir, rel, src)
	}
	outBin := filepath.Join(t.TempDir(), modName)
	_, metrics, err := drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		Target:     spec,
		OutputPath: outBin,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, ".")
	if err != nil {
		t.Fatalf("BuildWithMetrics(%s): %v", modName, err)
	}
	return outBin, metrics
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

func TestE2E_MinimalDirectMainStripsRuntimeStartup(t *testing.T) {
	spec, be := requireNativeToolchain(t)

	for _, tc := range []struct {
		name      string
		src       string
		wantOut   string
		rawStdout bool
	}{
		{"hello", "package main\nfunc main() { println(\"hello\") }\n", "hello", false},
		{"fmt_const", "package main\nimport \"fmt\"\nfunc main() { fmt.Printf(\"%d %s\\n\", 42, \"ok\") }\n", "42 ok", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, _ := buildDCEModule(t, be, spec, "min_"+tc.name, map[string]string{"main.go": tc.src})
			var got string
			if tc.rawStdout {
				got = strings.TrimSpace(string(runNativeBinaryRaw(t, bin)))
			} else {
				got = runNativeBinary(t, bin)
			}
			if got != tc.wantOut {
				t.Fatalf("%s output = %q, want %q", tc.name, got, tc.wantOut)
			}
			assertSymbolsAbsent(t, binarySymbolNames(t, bin),
				"runtime.init", "runtime.rtInitMainThread", "runtime.rtAllP",
				"runtime.rtAllocWorkerM", "runtime.rtSysmonEntry", "runtime.rtWorkerEntryPC",
				"runtime.gcScanAllRoots")
		})
	}

	t.Run("FullRuntimeInitPreservedWhenUsed", func(t *testing.T) {
		bin, _ := buildDCEModule(t, be, spec, "full_rt", map[string]string{
			"main.go": `package main

import ("fmt"; "os"; "runtime")

func catchPanic() (ok bool) {
	defer func() { ok = recover() != nil }()
	panic("boom")
}

func main() {
	ch := make(chan int, 1)
	go func() { ch <- len(os.Args) }()
	s := make([]int, 4)
	s[0] = <-ch
	runtime.GC()
	if !catchPanic() || s[0] < 1 {
		panic("runtime check failed")
	}
	fmt.Printf("rt-ok %d\n", s[0])
}
`,
		})
		if got := strings.TrimSpace(string(runNativeBinaryRaw(t, bin))); got != "rt-ok 1" {
			t.Fatalf("output = %q, want rt-ok 1", got)
		}
		sawRTInit := false
		for _, sym := range binarySymbolNames(t, bin) {
			if strings.Contains(sym, "runtime.init") {
				sawRTInit = true
				break
			}
		}
		if !sawRTInit {
			t.Fatal("full runtime binary must retain runtime.init")
		}
	})
}

func TestE2E_ReflectMethodPruningAndMethodByName(t *testing.T) {
	spec, be := requireNativeToolchain(t)

	t.Run("NumMethodAndBoundedIfacePruneDeadBodies", func(t *testing.T) {
		bin, _ := buildDCEModule(t, be, spec, "rta_nummethod", map[string]string{
			"lib/lib.go": `package lib

type Remote struct{ N int }

//go:noinline
func (r Remote) First(ch chan int) int { return r.N + <-ch }
//go:noinline
func (r Remote) Second() int { return r.N + 2 }
//go:noinline
func (r *Remote) ThirdPtr(ch chan int) int { return r.N + <-ch }
//go:noinline
func (r *Remote) secret() int { return r.N + 9 }
`,
			"main.go": `package main

import ("example.com/rta_nummethod/lib"; "reflect")

type IntCloner interface{ Clone() int }
type Good struct{ V int }
func (g *Good) Clone() int      { return g.V * 2 }
func (g *Good) DeadMethod() int { return 999 }
type Other struct{ S string }
func (o *Other) Clone() string { return o.S + "!" }

type TwoIface interface { One(); Two() int }
type MixedIface interface { Pub() int; priv() int }
type impl struct{}
func (impl) One() {}
func (impl) Two() int { return 2 }

func checkAny(x any) (int, bool) {
	if c, ok := x.(IntCloner); ok {
		return c.Clone(), true
	}
	return 0, false
}

func main() {
	g, o := &Good{V: 21}, &Other{S: "nope"}
	if v, ok := checkAny(g); !ok || v != 42 { panic("assert *Good") }
	if _, ok := checkAny(o); ok { panic("assert *Other") }
	icT := reflect.TypeFor[IntCloner]()
	if !reflect.TypeOf(g).Implements(icT) || reflect.TypeOf(o).Implements(icT) { panic("Implements") }

	var r lib.Remote
	n1, n2, n3, n4 := reflect.TypeOf(r).NumMethod(), reflect.ValueOf(r).NumMethod(),
		reflect.TypeOf(&r).NumMethod(), reflect.ValueOf(&r).NumMethod()
	var x TwoIface = impl{}
	i0 := reflect.TypeOf((*any)(nil)).Elem().NumMethod()
	i2 := reflect.TypeOf((*TwoIface)(nil)).Elem().NumMethod()
	im := reflect.TypeOf((*MixedIface)(nil)).Elem().NumMethod()
	iv := reflect.ValueOf(&x).Elem().NumMethod()
	println(n1, n2, n3, n4, i0, i2, im, iv, reflect.TypeOf(g).NumMethod())
}
`,
		})
		if got := runNativeBinary(t, bin); got != "2 2 3 3 0 2 2 2 2" {
			t.Fatalf("output = %q, want %q", got, "2 2 3 3 0 2 2 2 2")
		}
		syms := binarySymbolNames(t, bin)
		assertSymbolsAbsent(t, syms,
			"Remote).First", "Remote).Second", "Remote).ThirdPtr", "Remote).secret", "Good).DeadMethod")
	})

	t.Run("MethodByNameRetainsAndCallsMethod", func(t *testing.T) {
		bin, _ := buildDCEModule(t, be, spec, "rta_mbn", map[string]string{
			"main.go": `package main

import "reflect"

type Calc struct{ Base int }
//go:noinline
func (c *Calc) Add(x int) int { return c.Base + x }
//go:noinline
func (c *Calc) Mul(x int) int { return c.Base * x }
func (c *Calc) hidden() int   { return -1 }

func main() {
	c := &Calc{Base: 10}
	rt, rv := reflect.TypeOf(c), reflect.ValueOf(c)
	if rv.MethodByName("NoSuch").IsValid() { panic("unexpected NoSuch") }
	tm, ok := rt.MethodByName("Add")
	if !ok || tm.Type.NumIn() != 2 || tm.Func.Pointer() == 0 { panic("Type.MethodByName") }
	res := rv.MethodByName("Add").Call([]reflect.Value{reflect.ValueOf(32)})
	println(rt.NumMethod(), rv.NumMethod(), res[0].Int())
}
`,
		})
		if got := runNativeBinary(t, bin); got != "2 2 42" {
			t.Fatalf("output = %q, want 2 2 42", got)
		}
	})
}

func TestE2E_ABIRTTIAndTypelinksDCE(t *testing.T) {
	spec, be := requireNativeToolchain(t)

	t.Run("TypeAssertBranchDCEAndStructFieldsPruning", func(t *testing.T) {
		bin, _ := buildDCEModule(t, be, spec, "abi_rtti_dce", map[string]string{
			"main.go": `package main

import "runtime"

type UnseenRecord struct {
	Tag   string ` + "`" + `json:"unseen_tag"` + "`" + `
	Value int
	Next  *UnseenRecord
}

//go:noinline
func deadFloatHelper(f float64) int      { return int(f * 1000) }
//go:noinline
func deadComplexHelper(c complex128) int { return int(real(c) + imag(c)) }
//go:noinline
func liveIntHelper(n int) int            { return n + 1 }

//go:noinline
func dispatch(x any) int {
	switch v := x.(type) {
	case float64:
		return deadFloatHelper(v)
	case complex128:
		return deadComplexHelper(v)
	case int:
		return liveIntHelper(v)
	default:
		return -1
	}
}

//go:noinline
func assertPanicDirect(x any) (panicked bool) {
	defer func() { panicked = recover() != nil }()
	_ = x.(float64)
	return false
}

func main() {
	r1 := &UnseenRecord{Tag: string([]byte{'a', 'b'}), Value: 7}
	r2 := &UnseenRecord{Tag: string([]byte{'a', 'b'}), Value: 7}
	r1.Next, r2.Next = r2, r2
	runtime.GC()
	m := map[UnseenRecord]int{*r1: 99}
	if !(*r1 == *r2 && m[*r1] == 99 && r1.Next.Tag == "ab") { panic("UnseenRecord") }
	got := dispatch(41)
	if got != 42 || !assertPanicDirect(41) { panic("dispatch") }
	println("abi-dce-ok", got, m[*r1])
}
`,
		})
		if got := runNativeBinary(t, bin); got != "abi-dce-ok 42 99" {
			t.Fatalf("output = %q, want abi-dce-ok 42 99", got)
		}
		syms := binarySymbolNames(t, bin)
		sawLive := false
		for _, sym := range syms {
			if strings.Contains(sym, "main.liveIntHelper") {
				sawLive = true
			}
			if strings.Contains(sym, "UnseenRecord") && strings.Contains(sym, "$fields") {
				t.Fatalf("unobserved struct UnseenRecord retained $fields symbol %q", sym)
			}
		}
		if !sawLive {
			t.Fatal("expected liveIntHelper symbol in binary")
		}
		assertSymbolsAbsent(t, syms, "main.deadFloatHelper", "main.deadComplexHelper")
	})

	t.Run("DynamicFmtStripsAllTypelinks", func(t *testing.T) {
		bin, _ := buildDCEModule(t, be, spec, "fmt_no_tl", map[string]string{
			"main.go": `package main
import ("fmt"; "os")
func main() {
	f := "%d %s\n"
	if len(os.Args) > 99 { f = os.Args[1] }
	fmt.Printf(f, 42, "ok")
}
`,
		})
		if got := strings.TrimSpace(string(runNativeBinaryRaw(t, bin))); got != "42 ok" {
			t.Fatalf("output = %q, want 42 ok", got)
		}
		assertSymbolsAbsent(t, binarySymbolNames(t, bin), "$typelinks", "$registerTypelinks")
	})

	t.Run("ReflectConstructorsTypelinksAndGCDataDedup", func(t *testing.T) {
		bin, _ := buildDCEModule(t, be, spec, "reflect_gcdata", map[string]string{
			"main.go": `package main

import ("bytes"; "encoding/json"; "reflect"; "text/template")

type Target struct{ N int }
func (z Target) ValAdd(x int) int { return z.N + x }
func (z *Target) Bump()           { z.N++ }
type View struct {
	Name  string   ` + "`" + `json:"name"` + "`" + `
	Items []string ` + "`" + `json:"items"` + "`" + `
}
var globalBox any = float32(2.5)

func panicFloat() (got float64) {
	defer func() {
		if r := recover(); r != nil {
			if f, ok := r.(float64); ok { got = f }
		}
	}()
	panic(float64(1.5))
}

func main() {
	zt := reflect.TypeOf(Target{})
	pzt := reflect.PointerTo(zt)
	if pzt.NumMethod() != 2 { panic("PointerTo NumMethod") }
	zp := reflect.New(zt)
	zp.MethodByName("Bump").Call(nil)
	if zp.Elem().Field(0).Int() != 1 { panic("Bump") }

	intT := reflect.TypeOf(int(0))
	if reflect.ValueOf(Target{}).MethodByName("ValAdd").Type() != reflect.FuncOf([]reflect.Type{intT}, []reflect.Type{intT}, false) {
		panic("FuncOf")
	}
	s1T := reflect.SliceOf(intT)
	s2T := reflect.SliceOf(s1T)
	v2, v1 := reflect.MakeSlice(s2T, 1, 1), reflect.MakeSlice(s1T, 2, 2)
	v1.Index(0).SetInt(7)
	v1.Index(1).SetInt(9)
	v2.Index(0).Set(v1)
	got2 := v2.Interface().([][]int)
	if len(got2) != 1 || got2[0][1] != 9 { panic("SliceOf") }

	var arr [2]int
	if reflect.ValueOf(&arr).Elem().Slice(0, 1).Type() != s1T || reflect.ArrayOf(2, intT) != reflect.TypeOf(arr) {
		panic("ArrayOf")
	}
	mv := reflect.MakeMap(reflect.MapOf(reflect.TypeOf(""), intT))
	mv.SetMapIndex(reflect.ValueOf("k"), reflect.ValueOf(11))
	gm := mv.Interface().(map[string]int)
	cv := reflect.MakeChan(reflect.ChanOf(reflect.BothDir, intT), 1)
	cv.Send(reflect.ValueOf(13))
	if <-cv.Interface().(chan int) != 13 { panic("ChanOf") }

	st := reflect.StructOf([]reflect.StructField{{Name: "A", Type: intT, Tag: ` + "`" + `json:"a"` + "`" + `}})
	sv := reflect.New(st)
	sv.Elem().Field(0).SetInt(21)
	if jb, err := json.Marshal(sv.Interface()); err != nil || string(jb) != ` + "`" + `{"a":21}` + "`" + ` { panic("StructOf json") }

	tmpl := template.Must(template.New("t").Parse("{{.Name}}:{{range .Items}}{{.}}{{end}}"))
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, View{Name: "ok", Items: []string{"x", "y"}}); err != nil { panic(err) }
	if f64, f32 := panicFloat(), globalBox.(float32); f64 != 1.5 || f32 != 2.5 { panic("float box") }
	println("reflect-ok", buf.String(), gm["k"], got2[0][1])
}
`,
		})
		if got := runNativeBinary(t, bin); got != "reflect-ok ok:xy 11 9" {
			t.Fatalf("output = %q, want reflect-ok ok:xy 11 9", got)
		}
		sawDedupGCData := false
		for _, sym := range binarySymbolNames(t, bin) {
			if strings.Contains(sym, "rtti.gcdata.01") {
				sawDedupGCData = true
			}
			if strings.HasSuffix(sym, "$gcdata") {
				t.Fatalf("binary retained legacy per-type gcdata symbol %q", sym)
			}
		}
		if !sawDedupGCData {
			t.Fatal("expected deduplicated rtti.gcdata.01 symbol in binary")
		}
	})
}

func TestE2E_FuncValStaticInitDCEShardingAndClosureGC(t *testing.T) {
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
