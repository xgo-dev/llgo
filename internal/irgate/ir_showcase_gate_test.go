package irgate_test

import (
	"context"
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/specialize"
	"github.com/xgo-dev/llgo/target"
)

func verifyArtifactsParallel(clangPath string, arts map[string]*dag.PackageArtifact) error {
	if len(arts) == 0 {
		return fmt.Errorf("zero package artifacts emitted")
	}
	keys := make([]string, 0, len(arts))
	for k := range arts {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	sem := make(chan struct{}, max(runtime.GOMAXPROCS(0), 2))
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []string
	)
	for _, pkgPath := range keys {
		art := arts[pkgPath]
		if art == nil || strings.TrimSpace(art.IR) == "" {
			mu.Lock()
			errs = append(errs, fmt.Sprintf("%s: empty IR", pkgPath))
			mu.Unlock()
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(name, ir string) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := verifyLLVMIRModule(clangPath, name, ir); err != nil {
				mu.Lock()
				errs = append(errs, err.Error())
				mu.Unlock()
			}
		}(pkgPath, art.IR)
	}
	wg.Wait()
	if len(errs) > 0 {
		slices.Sort(errs)
		return fmt.Errorf("%s", strings.Join(errs, "\n"))
	}
	return nil
}

func hasNoResume(mod *parsedIRModule, name string) bool {
	return mod.funcs[name+"$resume"] == nil && mod.funcs[name+"$sb$resume"] == nil
}

func checkPoisonAndNonCoroUndef(mods map[string]*parsedIRModule) []string {
	var errs []string
	labels := make([]string, 0, len(mods))
	for k := range mods {
		labels = append(labels, k)
	}
	slices.Sort(labels)
	for _, label := range labels {
		mod := mods[label]
		for _, name := range mod.order {
			fn := mod.funcs[name]
			if fn.hasPoisonRet {
				errs = append(errs, fmt.Sprintf("%s:%s returns poison", label, name))
			}
			isSuspending := strings.HasSuffix(name, "$resume") ||
				mod.funcs[name+"$resume"] != nil ||
				mod.funcs[name+"$sb$resume"] != nil
			if !isSuspending {
				if base, ok := strings.CutSuffix(name, "$go"); ok &&
					(mod.funcs[base+"$resume"] != nil || mod.funcs[base+"$sb$resume"] != nil) {
					isSuspending = true
				}
			}
			if !isSuspending && fn.hasUndefRet {
				errs = append(errs, fmt.Sprintf("%s:%s (non-suspending) returns undef", label, name))
			}
		}
	}
	return errs
}

const syntaxBuiltinsShowcaseSrc = `package main

import (
	_ "embed"
	"structs"
	"unsafe"
)

//go:embed data.txt
var embeddedText string

type hostLayoutRec struct {
	_ structs.HostLayout
	a byte
	b int32
	c int64
}

type numConstraint interface {
	~int | ~int64 | ~float64
}

type genBox[T any] struct{ v T }

func (b *genBox[T]) Set(v T) { b.v = v }
func (b genBox[T]) Get() T   { return b.v }

type genGetter[T any] interface{ Get() T }

func sumGeneric[T numConstraint](xs []T) T {
	var acc T
	for _, x := range xs {
		acc += x
	}
	return acc
}

func makeGenAdder[T numConstraint](base T) func(T) T {
	type localState struct{ cur T }
	st := localState{cur: base}
	return func(d T) T {
		st.cur += d
		return st.cur
	}
}

//go:noinline
func ShowcaseBuiltins(a, b int, x, y float64) int {
	s := make([]int, 2, 4)
	s[0], s[1] = a, b
	s = append(s, min(a, b), max(a, b))
	sub := s[1:3:3]
	dst := make([]int, len(sub))
	copy(dst, sub)
	clear(dst)
	m := map[int]int{1: a, 2: b}
	delete(m, 1)
	clear(m)
	c := complex(x, y)
	p := new(int)
	*p = int(min(x, y)+max(x, y)+real(c)+imag(c)) + len(s) + cap(sub) + len(m)
	return *p
}

//go:noinline
func ShowcaseTypesHostLayout(v any) int {
	var z struct{}
	var r hostLayoutRec
	sz := int(unsafe.Sizeof(z) + unsafe.Sizeof(r) + unsafe.Alignof(r) + unsafe.Offsetof(r.c))
	switch t := v.(type) {
	case int:
		return sz + t
	case genGetter[int]:
		return sz + t.Get()
	default:
		if n, ok := v.(int64); ok {
			return sz + int(n)
		}
		return sz + len(embeddedText)
	}
}

//go:noinline
func ShowcaseSliceBCE(xs []int) int {
	acc := 0
	for i := 0; i < len(xs); i++ {
		acc += xs[i]
	}
	return acc
}

//go:noinline
func ShowcaseGenerics(xs []int64) int64 {
	add := makeGenAdder[int64](sumGeneric(xs))
	box := &genBox[int64]{}
	box.Set(add(7))
	var g genGetter[int64] = box
	return g.Get()
}

func main() {
	_ = ShowcaseBuiltins(3, 5, 1.5, -2.5)
	_ = ShowcaseTypesHostLayout(42)
	_ = ShowcaseSliceBCE([]int{1, 2, 3, 4})
	_ = ShowcaseGenerics([]int64{1, 2, 3})
}
`

const controlDeferIterShowcaseSrc = `package main

import (
	"iter"
	"sync"
)

//go:noinline
func ShowcaseRangeIter(s string) int {
	total := 0
	for i := range 4 {
		total += i
	}
	for _, r := range s {
		total += int(r)
	}
	seq := iter.Seq[int](func(yield func(int) bool) {
		defer func() { total += 100 }()
		for i := 1; i <= 5; i++ {
			if !yield(i) {
				return
			}
		}
	})
	for v := range seq {
		total += v
		if v == 2 {
			break
		}
	}
	seq2 := iter.Seq2[int, int](func(yield func(int, int) bool) {
		for i := 0; i < 3; i++ {
			if !yield(i, i*2) {
				return
			}
		}
	})
	for k, v := range seq2 {
		total += k + v
	}
	return total
}

//go:noinline
func ShowcaseDeferRecover(x int) (res int) {
	defer func() {
		if r := recover(); r != nil {
			res += 50
		}
	}()
	defer func() { res += 10 }()
	res = x
	if x < 0 {
		panic("neg")
	}
	return res
}

//go:noinline
func ShowcaseClosures(base int) int {
	acc := base
	add := func(d int) int {
		acc += d
		return acc
	}
	return add(3) + add(4)
}

//go:noinline
func ShowcaseSelectGo(seed int) int {
	ch := make(chan int, 1)
	var mu sync.Mutex
	acc := seed
	go func() {
		mu.Lock()
		acc++
		mu.Unlock()
		ch <- acc
		close(ch)
	}()
	select {
	case v := <-ch:
		return v
	default:
		return <-ch
	}
}

func main() {
	_ = ShowcaseRangeIter("hi")
	_ = ShowcaseDeferRecover(5)
	_ = ShowcaseClosures(10)
	_ = ShowcaseSelectGo(1)
}
`

const specZeroReflectSrc = `package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
)

type wireMsg struct {
	Tag   string ` + "`json:\"tag\"`" + `
	Count int    ` + "`json:\"count\"`" + `
	OK    bool   ` + "`json:\"ok\"`" + `
}

//go:noinline
func FmtConstOnly(name string, n int) string {
	return fmt.Sprintf("hi=%s n=%d ok=%t", name, n, true)
}

//go:noinline
func SpecZeroReflect(tag string, n int) int {
	s := FmtConstOnly(tag, n)
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], uint32(n))
	u := binary.LittleEndian.Uint32(b[:])
	raw, _ := json.Marshal(wireMsg{Tag: tag, Count: n, OK: true})
	var out wireMsg
	_ = json.Unmarshal(raw, &out)
	return len(s) + int(u) + out.Count
}

func main() {
	fmt.Println("spec-ready", SpecZeroReflect("llgo", 7))
}
`

const intrinsicsSpecialFuncsShowcaseSrc = `package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"reflect"
	"sync/atomic"
	"unsafe"
)

type f64Caller interface{ Call(float64) float64 }
type f64Wrap struct{ fn func(float64) float64 }

func (w f64Wrap) Call(x float64) float64 { return w.fn(x) }

type jsonItem struct {
	ID   int    ` + "`json:\"id\"`" + `
	Name string ` + "`json:\"name\"`" + `
}

//go:noinline
func ShowcaseMathBitsAtomicPure(x float64, u uint64, ap *int64, ai *atomic.Int64) int64 {
	s := math.Sqrt(math.Abs(x))
	bc := bits.OnesCount64(u) + int(bits.RotateLeft64(u, 3)&7)
	v := atomic.AddInt64(ap, 1)
	if atomic.CompareAndSwapInt64(ap, v, v+1) {
		v = ai.Add(2)
	}
	return int64(s) + int64(bc) + v
}

//go:noinline
func ShowcaseSpecialFuncs5Forms(x float64, u uint64, ap *int64, ai *atomic.Int64, raw4 []byte) int {
	var fvSqrt func(float64) float64 = math.Sqrt
	var ifSqrt f64Caller = f64Wrap{fn: math.Sqrt}
	var anySqrt any = math.Sqrt
	clSqrt := func(v float64) float64 { return math.Sqrt(v) + math.FMA(v, 1.0, 2.0) }
	rvSqrt := reflect.ValueOf(math.Sqrt).Call([]reflect.Value{reflect.ValueOf(x)})

	var fvAbs func(float64) float64 = math.Abs
	rvAbs := reflect.ValueOf(math.Abs).Call([]reflect.Value{reflect.ValueOf(-x)})

	var fvPop func(uint64) int = bits.OnesCount64
	rvPop := reflect.ValueOf(bits.OnesCount64).Call([]reflect.Value{reflect.ValueOf(u)})

	var fvAtom func(*int64, int64) int64 = atomic.AddInt64
	mvAtom := ai.Add
	rvAtom := reflect.ValueOf(ai).MethodByName("Add").Call([]reflect.Value{reflect.ValueOf(int64(1))})

	dynFmt := fmt.Sprintf("%+v|%T", jsonItem{ID: 1, Name: "ok"}, x)
	mvBin := binary.LittleEndian.Uint32
	jBytes, _ := json.Marshal(jsonItem{ID: 2, Name: "j"})
	arr := [2]byte{'a', 'b'}
	up := unsafe.Add(unsafe.Pointer(&arr[0]), 1)
	us := unsafe.String((*byte)(up), 1)

	return int(fvSqrt(x)+ifSqrt.Call(x)+anySqrt.(func(float64) float64)(x)+clSqrt(x)+rvSqrt[0].Float()+fvAbs(-x)+rvAbs[0].Float()) +
		fvPop(u) + int(rvPop[0].Int()) +
		int(fvAtom(ap, 1)+mvAtom(1)+rvAtom[0].Int()) +
		len(dynFmt) + int(mvBin(raw4)) + len(jBytes) + len(us)
}

func main() {
	var a int64
	var ai atomic.Int64
	raw4 := []byte{1, 2, 3, 4}
	_ = ShowcaseMathBitsAtomicPure(9.0, 0x55, &a, &ai)
	_ = ShowcaseSpecialFuncs5Forms(16.0, 0x33, &a, &ai, raw4)
}
`

const simdShowcaseSrc = `package main

import "simd/archsimd"

type simdAdder interface {
	Add(archsimd.Int32x4, archsimd.Int32x4) archsimd.Int32x4
}

type simdAdderImpl struct{}

func (simdAdderImpl) Add(a, b archsimd.Int32x4) archsimd.Int32x4 { return a.Add(b) }

//go:noinline
func applyVecFn(fn func(archsimd.Int32x4, archsimd.Int32x4) archsimd.Int32x4, a, b archsimd.Int32x4) archsimd.Int32x4 {
	return fn(a, b)
}

//go:noinline
func ShowcaseSIMDDirectAndMasks(pa, pb *[4]int32, p16a, p16b *[8]int16, pf *[4]float32, out *[4]int32, out16 *[8]int16, fout *[4]float32) {
	a := archsimd.LoadInt32x4Array(pa)
	b := archsimd.LoadInt32x4Array(pb)
	sum := a.Add(b).Max(b)
	m := a.Greater(b)
	sum.IfElse(m, b).StoreArray(out)
	archsimd.LoadInt16x8Array(p16a).AddSaturated(archsimd.LoadInt16x8Array(p16b)).StoreArray(out16)
	archsimd.LoadFloat32x4Array(pf).Sqrt().StoreArray(fout)
}

//go:noinline
func ShowcaseSIMD5FormsAndFMV(pa, pb *[4]int32, out *[4]int32) {
	a := archsimd.LoadInt32x4Array(pa)
	b := archsimd.LoadInt32x4Array(pb)
	if archsimd.X86.AVX() {
		r1 := applyVecFn(archsimd.Int32x4.Add, a, b)
		var adder simdAdder = simdAdderImpl{}
		r2 := adder.Add(r1, b)
		cl := func(x archsimd.Int32x4) archsimd.Int32x4 { return r2.Add(x) }
		cl(a).StoreArray(out)
		return
	}
	a.StoreArray(out)
}

func main() {
	var a, b, out [4]int32
	var a16, b16, out16 [8]int16
	var pf, fout [4]float32
	ShowcaseSIMDDirectAndMasks(&a, &b, &a16, &b16, &pf, &out, &out16, &fout)
	ShowcaseSIMD5FormsAndFMV(&a, &b, &out)
}
`

type showcaseEnv struct {
	drv       *dag.Driver
	clangPath string
	linSpec   *target.Spec
	cacheDir  string
}

func newShowcaseEnv(t *testing.T) *showcaseEnv {
	t.Helper()
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	t.Cleanup(func() { _ = be.Close() })
	cacheDir := sharedE2ECache(t)
	drv := newTestDriver(t, be, cacheDir)
	t.Cleanup(func() { _ = drv.Close() })

	// Pin linux/amd64 with TrimPath so normalized golden snapshots are 100%
	// byte-identical across Linux, macOS arm64, and Windows amd64 CI hosts.
	linSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(linux/amd64): %v", err)
	}
	return &showcaseEnv{
		drv:       drv,
		clangPath: be.ClangPath(),
		linSpec:   linSpec,
		cacheDir:  cacheDir,
	}
}

func (env *showcaseEnv) inspectO2(t *testing.T, dir string) map[string]*dag.PackageArtifact {
	t.Helper()
	arts, _, err := env.drv.InspectPackages(context.Background(), build.Config{
		Dir:      dir,
		Target:   env.linSpec,
		OptLevel: build.OptO2,
		TrimPath: true,
		CacheDir: env.cacheDir,
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(-O2): %v", err)
	}
	return arts
}

func TestIRShowcaseFullSnapshot(t *testing.T) {
	env := newShowcaseEnv(t)

	t.Run("syntax_builtins", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, dir, "go.mod", "module example.com/syntaxbuiltins\n\ngo 1.24\n")
		writeTestFile(t, dir, "data.txt", "llgo-ir-embed-ok")
		writeTestFile(t, dir, "main.go", syntaxBuiltinsShowcaseSrc)

		arts := env.inspectO2(t, dir)
		verifyErr := verifyArtifactsParallel(env.clangPath, arts)
		mod := parseIRModule(arts["main"].IR)
		poisonErrs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"syntaxO2": mod})

		bceFn := mod.funcs["main.ShowcaseSliceBCE"]
		var checks []irCheckResult
		add := func(id string, passed bool, detail string) {
			checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
		}
		add("syntax_builtins:opt_verify_O2_all_modules", verifyErr == nil, fmt.Sprintf("%v", verifyErr))
		add("syntax_builtins:zero_poison_and_noncoro_undef", len(poisonErrs) == 0, strings.Join(poisonErrs, "; "))
		add("syntax_builtins:bce_loop_zero_bounds_panic",
			bceFn != nil && !strings.Contains(bceFn.raw, "panicIndex"),
			"ShowcaseSliceBCE must eliminate slice bounds-check panics")
		add("syntax_builtins:pure_funcs_no_resume_coro",
			hasNoResume(mod, "main.ShowcaseBuiltins") &&
				hasNoResume(mod, "main.ShowcaseSliceBCE") &&
				hasNoResume(mod, "main.ShowcaseGenerics"),
			"pure builtins/BCE/generics functions must not split into $resume/$sb$resume coroutines")

		snap := buildFullIRSnapshot(mod, []string{
			"main.ShowcaseBuiltins",
			"main.ShowcaseTypesHostLayout",
			"main.ShowcaseSliceBCE",
			"main.ShowcaseGenerics",
		})
		assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "syntax_builtins.ir.snap"), snap)
		enforceIRRatchet(t, "IR Showcase: syntax_builtins", checks, nil)
	})

	t.Run("control_defer_iter", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, dir, "go.mod", "module example.com/controldeferiter\n\ngo 1.24\n")
		writeTestFile(t, dir, "main.go", controlDeferIterShowcaseSrc)

		arts := env.inspectO2(t, dir)
		verifyErr := verifyArtifactsParallel(env.clangPath, arts)
		mod := parseIRModule(arts["main"].IR)
		poisonErrs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"ctrlO2": mod})

		deferFn := mod.funcs["main.ShowcaseDeferRecover"]
		deferRecFn := mod.funcs["main.ShowcaseDeferRecover$func1"]
		var checks []irCheckResult
		add := func(id string, passed bool, detail string) {
			checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
		}
		add("control_defer_iter:opt_verify_O2_all_modules", verifyErr == nil, fmt.Sprintf("%v", verifyErr))
		add("control_defer_iter:zero_poison_and_noncoro_undef", len(poisonErrs) == 0, strings.Join(poisonErrs, "; "))
		add("control_defer_iter:defer_recover_lpad_and_gorecover",
			deferFn != nil && strings.Contains(deferFn.raw, "landingpad") &&
				deferRecFn != nil && slices.Contains(deferRecFn.calls, "runtime.gorecover"),
			"ShowcaseDeferRecover must emit landingpad and ShowcaseDeferRecover$func1 must call runtime.gorecover")
		add("control_defer_iter:pure_closure_no_resume",
			hasNoResume(mod, "main.ShowcaseClosures"),
			"ShowcaseClosures must not split into $resume/$sb$resume")

		snap := buildFullIRSnapshot(mod, []string{
			"main.ShowcaseRangeIter",
			"main.ShowcaseDeferRecover",
			"main.ShowcaseDeferRecover$func1",
			"main.ShowcaseClosures",
			"main.ShowcaseSelectGo",
		})
		assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "control_defer_iter.ir.snap"), snap)
		enforceIRRatchet(t, "IR Showcase: control_defer_iter", checks, nil)
	})

	t.Run("cgo_cinterop", func(t *testing.T) {
		runCGoCInteropShowcase(t, env)
	})

	t.Run("intrinsics_specialfuncs", func(t *testing.T) {
		var checks []irCheckResult
		add := func(id string, passed bool, detail string) {
			checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
		}

		// 1. Fast AST-level fmt_const specialization check (< 2ms): zero reflect, < 5 user funcs.
		fmtFset := token.NewFileSet()
		const fmtOnlyMini = "package main\nimport \"fmt\"\nfunc FmtConstOnly(s string, n int) string { return fmt.Sprintf(\"hi=%s n=%d ok=%t\", s, n, true) }\nfunc main() { fmt.Println(FmtConstOnly(\"llgo\", 42)) }\n"
		fmtAST, err := goparser.ParseFile(fmtFset, "main.go", fmtOnlyMini, 0)
		if err != nil {
			t.Fatalf("parse fmt_const mini: %v", err)
		}
		fmtSpecRes, fmtSpecErr := specialize.AnalyzeAndRewrite(fmtFset, nil, "main", []*ast.File{fmtAST}, specialize.DefaultOptions(env.linSpec))
		fmtDeclCnt := 0
		if fmtSpecErr == nil && fmtSpecRes != nil {
			for _, f := range fmtSpecRes.Files {
				for _, d := range f.Decls {
					if _, ok := d.(*ast.FuncDecl); ok {
						fmtDeclCnt++
					}
				}
			}
		}
		add("specialize:fmt_const_prunes_fmt_and_tiny_funcs",
			fmtSpecErr == nil && fmtSpecRes != nil && fmtSpecRes.Stats.FmtCallsRewritten == 2 &&
				slices.Contains(fmtSpecRes.PrunedImports, "fmt") && fmtDeclCnt > 0 && fmtDeclCnt < 5,
			fmt.Sprintf("err=%v rewrites=%d pruned=%v funcs=%d", fmtSpecErr, fmtSpecRes.Stats.FmtCallsRewritten, fmtSpecRes.PrunedImports, fmtDeclCnt))

		// 2. Combined fmt + encoding/binary + encoding/json zero-reflect specialization (-O0 and -O2).
		specDir := t.TempDir()
		writeTestFile(t, specDir, "go.mod", "module example.com/specgate\n\ngo 1.24\n")
		writeTestFile(t, specDir, "main.go", specZeroReflectSrc)
		specArtsO0, _, err := env.drv.InspectPackages(context.Background(), build.Config{
			Dir:      specDir,
			Target:   env.linSpec,
			OptLevel: build.OptO0,
			TrimPath: true,
			CacheDir: env.cacheDir,
		}, false, ".")
		if err != nil {
			t.Fatalf("InspectPackages(spec_zero_reflect -O0): %v", err)
		}
		specArtsO2 := env.inspectO2(t, specDir)
		specVerifyO0Err := verifyArtifactsParallel(env.clangPath, specArtsO0)
		specVerifyO2Err := verifyArtifactsParallel(env.clangPath, specArtsO2)
		specO0 := parseIRModule(specArtsO0["main"].IR)
		specMod := parseIRModule(specArtsO2["main"].IR)
		_, hasFmtPkg := specArtsO2["fmt"]
		_, hasBinPkg := specArtsO2["encoding/binary"]
		_, hasJSONPkg := specArtsO2["encoding/json"]
		_, hasReflectPkg := specArtsO2["reflect"]
		add("specialize:opt_verify_O0_all_modules", specVerifyO0Err == nil, fmt.Sprintf("%v", specVerifyO0Err))
		add("specialize:opt_verify_O2_all_modules", specVerifyO2Err == nil, fmt.Sprintf("%v", specVerifyO2Err))
		add("specialize:fmt_binary_json_prunes_reflect",
			!specMod.hasReflect && !hasReflectPkg && !hasFmtPkg && !hasBinPkg && !hasJSONPkg,
			fmt.Sprintf("modReflect=%v pkgs(reflect=%v fmt=%v binary=%v json=%v)", specMod.hasReflect, hasReflectPkg, hasFmtPkg, hasBinPkg, hasJSONPkg))

		// 3. Hardware math/bits/atomic + 5-form specialfuncs + lowered 1-insn math.Sqrt/math.Abs bodies.
		dir := t.TempDir()
		writeTestFile(t, dir, "go.mod", "module example.com/intrinsicsshow\n\ngo 1.24\n")
		writeTestFile(t, dir, "main.go", intrinsicsSpecialFuncsShowcaseSrc)
		arts := env.inspectO2(t, dir)
		verifyErr := verifyArtifactsParallel(env.clangPath, arts)
		mainMod := parseIRModule(arts["main"].IR)
		mathPkgMod := parseIRModule(arts["math"].IR)
		poisonErrs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{
			"specO0": specO0, "specO2": specMod, "intrMain": mainMod, "mathPkg": mathPkgMod,
		})

		mathFn := mainMod.funcs["main.ShowcaseMathBitsAtomicPure"]
		sqrtBody := mathPkgMod.funcs["math.Sqrt"]
		absBody := mathPkgMod.funcs["math.Abs"]
		add("intrinsics:opt_verify_O2_all_modules", verifyErr == nil, fmt.Sprintf("%v", verifyErr))
		add("intrinsics:zero_poison_and_noncoro_undef", len(poisonErrs) == 0, strings.Join(poisonErrs, "; "))
		add("intrinsics:math_bits_atomic_hw_intrinsics",
			mathFn != nil &&
				slices.Contains(mathFn.intrinsics, "llvm.sqrt.f64") &&
				slices.Contains(mathFn.intrinsics, "llvm.fabs.f64") &&
				slices.Contains(mathFn.intrinsics, "llvm.ctpop.i64") &&
				slices.Contains(mathFn.intrinsics, "llvm.fshl.i64") &&
				strings.Contains(mathFn.raw, "atomicrmw") &&
				strings.Contains(mathFn.raw, "cmpxchg"),
			"ShowcaseMathBitsAtomicPure must emit hardware LLVM ops for sqrt/fabs/ctpop/fshl/atomic")
		add("intrinsics:math_pure_no_resume_coro",
			hasNoResume(mainMod, "main.ShowcaseMathBitsAtomicPure"),
			"pure math/bits/atomic function must not split into $resume/$sb$resume")
		add("intrinsics:math_sqrt_body_single_hw_insn",
			sqrtBody != nil && slices.Contains(sqrtBody.intrinsics, "llvm.sqrt.f64") &&
				len(sqrtBody.calls) == 0 && strings.Count(sqrtBody.raw, "\n") <= 8,
			fmt.Sprintf("math.Sqrt body must lower to 1 llvm.sqrt.f64 insn (lines=%d calls=%v)",
				strings.Count(func() string {
					if sqrtBody == nil {
						return ""
					}
					return sqrtBody.raw
				}(), "\n"), func() []string {
					if sqrtBody == nil {
						return nil
					}
					return sqrtBody.calls
				}()))
		add("intrinsics:math_abs_body_single_hw_insn",
			absBody != nil && slices.Contains(absBody.intrinsics, "llvm.fabs.f64") &&
				len(absBody.calls) == 0 && strings.Count(absBody.raw, "\n") <= 8,
			"math.Abs body must lower to 1 llvm.fabs.f64 insn")
		add("intrinsics:rtcontract_intrinsics_nonempty",
			len(rtcontract.HardwareIntrinsicSyms()) >= 60 &&
				rtcontract.HasHardwareIntrinsic("math.Sqrt", env.linSpec) &&
				rtcontract.HasHardwareIntrinsic("math/bits.OnesCount64", env.linSpec) &&
				rtcontract.HasHardwareIntrinsic("sync/atomic.AddInt64", env.linSpec),
			fmt.Sprintf("HardwareIntrinsicSyms=%d", len(rtcontract.HardwareIntrinsicSyms())))

		snap := buildFullIRSnapshot(mainMod, []string{
			"main.ShowcaseMathBitsAtomicPure",
			"main.ShowcaseSpecialFuncs5Forms",
		}) +
			"; --- Lowered Stdlib Hardware Intrinsic Bodies (package math) ---\n\n" +
			normalizeFuncBodyIR(sqrtBody.raw) + "\n\n" +
			normalizeFuncBodyIR(absBody.raw) + "\n\n" +
			"; --- Package Specialization: fmt_const (zero reflect) ---\n\n" +
			normalizeFuncBodyIR(specMod.funcs["main.FmtConstOnly"].raw) + "\n\n" +
			"; --- Package Specialization: fmt + encoding/binary + encoding/json (zero reflect) ---\n\n" +
			normalizeFuncBodyIR(specMod.funcs["main.SpecZeroReflect"].raw) + "\n"
		assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "intrinsics_specialfuncs.ir.snap"), snap)
		enforceIRRatchet(t, "IR Showcase: intrinsics_specialfuncs", checks, nil)
	})

	t.Run("async_coloring", func(t *testing.T) {
		runAsyncColoringShowcase(t, env)
	})

	t.Run("coro_defer_unwind", func(t *testing.T) {
		runCoroDeferUnwindShowcase(t, env)
	})

	t.Run("simd_archsimd", func(t *testing.T) {
		runSIMDShowcase(t, env)
	})

	t.Run("runtime_sched_core", func(t *testing.T) {
		runRuntimeSchedCoreShowcase(t, env)
	})
}
