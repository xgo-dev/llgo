package dag_test

import (
	"context"
	"fmt"
	"os"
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
	"go/ast"
	goparser "go/parser"
	"go/token"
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

const langShowcaseSrc = `package main

import (
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"iter"
	"math"
	"math/bits"
	"reflect"
	"structs"
	"sync"
	"sync/atomic"
	"unsafe"
)

//go:embed data.txt
var embeddedText string

//go:linkname cStrlen C.strlen
//llgo:nonblocking
func cStrlen(s *byte) uintptr

//llgo:link cFastAbs C.abs
//llgo:nonblocking
func cFastAbs(x int32) int32 { return 0 }

//go:linkname cSnprintf C.snprintf
func cSnprintf(dst *byte, cap uintptr, format *byte, __llgo_va_list ...any) int32

//go:linkname srcFile llgo.file
var srcFile *byte

//go:linkname srcLine llgo.line
var srcLine int32

//llgo:cdecl
type cdeclUnary func(int32) int32

//llgo:cdecl
//export showcase_cdecl_inc
func ShowcaseCdeclInc(x int32) int32 { return x + 1 }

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

type f64Caller interface{ Call(float64) float64 }
type f64Wrap struct{ fn func(float64) float64 }

func (w f64Wrap) Call(x float64) float64 { return w.fn(x) }

type jsonItem struct {
	ID   int    ` + "`json:\"id\"`" + `
	Name string ` + "`json:\"name\"`" + `
}

//go:noinline
func invokeCStrlen(fn func(*byte) uintptr, p *byte) uintptr {
	return fn(p)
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
func ShowcaseGenerics(xs []int64) int64 {
	add := makeGenAdder[int64](sumGeneric(xs))
	box := &genBox[int64]{}
	box.Set(add(7))
	var g genGetter[int64] = box
	return g.Get()
}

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

//go:noinline
func ShowcaseNonBlockingC(p *byte) int {
	return int(cStrlen(p)) + int(cFastAbs(-9)) + int(srcLine) + int(cStrlen(srcFile))
}

//go:noinline
func ShowcaseCInteropVariadicAndFuncVal(dst, format *byte, x int32) int {
	n := int(cSnprintf(dst, 64, format, x))
	var rawAny any = cStrlen
	cb := cdeclUnary(ShowcaseCdeclInc)
	if rawAny == nil {
		return 0
	}
	return n + int(invokeCStrlen(cStrlen, format)) + int(cb(x))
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

	return int(fvSqrt(x)+ifSqrt.Call(x)+anySqrt.(func(float64) float64)(x)+clSqrt(x)+rvSqrt[0].Float()) +
		fvPop(u) + int(rvPop[0].Int()) +
		int(fvAtom(ap, 1)+mvAtom(1)+rvAtom[0].Int()) +
		len(dynFmt) + int(mvBin(raw4)) + len(jBytes) + len(us)
}

func main() {
	var a int64
	var ai atomic.Int64
	var buf [64]byte
	fmtStr := [4]byte{'%', 'd', '\n', 0}
	raw4 := []byte{1, 2, 3, 4}
	_ = ShowcaseBuiltins(3, 5, 1.5, -2.5)
	_ = ShowcaseTypesHostLayout(42)
	_ = ShowcaseGenerics([]int64{1, 2, 3})
	_ = ShowcaseRangeIter("hi")
	_ = ShowcaseDeferRecover(5)
	_ = ShowcaseSelectGo(1)
	_ = ShowcaseNonBlockingC(&fmtStr[0])
	_ = ShowcaseCInteropVariadicAndFuncVal(&buf[0], &fmtStr[0], 7)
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

// irShowcaseGapManifest tracks confirmed IR quality gaps discovered on dev so
// fixing any gap triggers unexpected-pass and locks it permanently green.
var irShowcaseGapManifest = []irGapEntry{
	{
		id:     "showcase:math_pure_no_resume_coro",
		reason: "IPA marks math.Sqrt as MaySuspend despite hardware llvm.sqrt.f64 lowering, causing a spurious $resume split and runtime.coroAllocFrame in ShowcaseMathBitsAtomicPure",
	},
}

func TestIRShowcaseFullSnapshot(t *testing.T) {
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	t.Cleanup(func() { _ = be.Close() })
	drv := newTestDriver(t, be, sharedE2ECache(t))
	t.Cleanup(func() { _ = drv.Close() })
	clangPath := be.ClangPath()

	// Pin linux/amd64 with TrimPath so normalized golden snapshots are 100%
	// byte-identical across Linux, macOS arm64, and Windows amd64 CI hosts.
	linSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(linux/amd64): %v", err)
	}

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
	fmtSpecRes, fmtSpecErr := specialize.AnalyzeAndRewrite(fmtFset, nil, "main", []*ast.File{fmtAST}, specialize.DefaultOptions(linSpec))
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
	specArtsO0, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:      specDir,
		Target:   linSpec,
		OptLevel: build.OptO0,
		TrimPath: true,
		CacheDir: sharedE2ECache(t),
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(spec_zero_reflect -O0): %v", err)
	}
	specArts, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:      specDir,
		Target:   linSpec,
		OptLevel: build.OptO2,
		TrimPath: true,
		CacheDir: sharedE2ECache(t),
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(spec_zero_reflect -O2): %v", err)
	}
	specVerifyO0Err := verifyArtifactsParallel(clangPath, specArtsO0)
	specVerifyO2Err := verifyArtifactsParallel(clangPath, specArts)
	specMod := parseIRModule(specArts["main"].IR)
	_, hasFmtPkg := specArts["fmt"]
	_, hasBinPkg := specArts["encoding/binary"]
	_, hasJSONPkg := specArts["encoding/json"]
	_, hasReflectPkg := specArts["reflect"]
	add("specialize:opt_verify_O0_all_modules", specVerifyO0Err == nil, fmt.Sprintf("%v", specVerifyO0Err))
	add("specialize:opt_verify_O2_all_modules", specVerifyO2Err == nil, fmt.Sprintf("%v", specVerifyO2Err))
	add("specialize:fmt_binary_json_prunes_reflect",
		!specMod.hasReflect && !hasReflectPkg && !hasFmtPkg && !hasBinPkg && !hasJSONPkg,
		fmt.Sprintf("modReflect=%v pkgs(reflect=%v fmt=%v binary=%v json=%v)", specMod.hasReflect, hasReflectPkg, hasFmtPkg, hasBinPkg, hasJSONPkg))

	// 3. Comprehensive all-feature language + special-funcs 5-form showcase (-O2).
	showDir := t.TempDir()
	writeTestFile(t, showDir, "go.mod", "module example.com/langshowcase\n\ngo 1.24\n")
	writeTestFile(t, showDir, "data.txt", "llgo-ir-embed-ok")
	writeTestFile(t, showDir, "main.go", langShowcaseSrc)

	artsO2, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:      showDir,
		Target:   linSpec,
		OptLevel: build.OptO2,
		TrimPath: true,
		CacheDir: sharedE2ECache(t),
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(lang_showcase -O2): %v", err)
	}

	verifyO2Err := verifyArtifactsParallel(clangPath, artsO2)
	add("showcase:opt_verify_O2_all_modules", verifyO2Err == nil, fmt.Sprintf("%v", verifyO2Err))

	mainO2 := parseIRModule(artsO2["main"].IR)
	specO0 := parseIRModule(specArtsO0["main"].IR)

	// Enforce zero poison returns everywhere, and zero undef returns on all
	// non-suspending functions (functions without a companion $resume split).
	var poisonUndefErrs []string
	for label, mod := range map[string]*parsedIRModule{"specO0": specO0, "specO2": specMod, "showO2": mainO2} {
		for _, name := range mod.order {
			fn := mod.funcs[name]
			if fn.hasPoisonRet {
				poisonUndefErrs = append(poisonUndefErrs, fmt.Sprintf("%s:%s returns poison", label, name))
			}
			isSuspending := strings.HasSuffix(name, "$resume") || mod.funcs[name+"$resume"] != nil
			if !isSuspending && fn.hasUndefRet {
				poisonUndefErrs = append(poisonUndefErrs, fmt.Sprintf("%s:%s (non-suspending) returns undef", label, name))
			}
		}
	}
	add("showcase:zero_poison_and_noncoro_undef_returns", len(poisonUndefErrs) == 0, strings.Join(poisonUndefErrs, "; "))

	nbFn := mainO2.funcs["main.ShowcaseNonBlockingC"]
	cVarFn := mainO2.funcs["main.ShowcaseCInteropVariadicAndFuncVal"]
	mathFn := mainO2.funcs["main.ShowcaseMathBitsAtomicPure"]
	add("showcase:c_nonblocking_zero_exitsyscall",
		nbFn != nil && !nbFn.hasExitSys && slices.Contains(nbFn.calls, "strlen"),
		"ShowcaseNonBlockingC must call @strlen with zero exitsyscall")
	add("showcase:c_variadic_snprintf_sig",
		cVarFn != nil && strings.Contains(artsO2["main"].IR, "declare i32 @snprintf(ptr, i64, ptr, ...)"),
		"variadic C.snprintf must emit (ptr, i64, ptr, ...)")
	add("showcase:c_funcval_gowrap_emitted",
		mainO2.funcs["strlen$gowrap"] != nil,
		"escaping Go funcval of C.strlen must synthesize strlen$gowrap")
	add("showcase:math_bits_atomic_hw_intrinsics",
		mathFn != nil &&
			slices.Contains(mathFn.intrinsics, "llvm.sqrt.f64") &&
			slices.Contains(mathFn.intrinsics, "llvm.fabs.f64") &&
			slices.Contains(mathFn.intrinsics, "llvm.ctpop.i64") &&
			slices.Contains(mathFn.intrinsics, "llvm.fshl.i64") &&
			strings.Contains(mathFn.raw, "atomicrmw") &&
			strings.Contains(mathFn.raw, "cmpxchg"),
		"ShowcaseMathBitsAtomicPure must emit hardware LLVM ops for sqrt/fabs/ctpop/fshl/atomic")
	add("showcase:math_pure_no_resume_coro",
		mainO2.funcs["main.ShowcaseMathBitsAtomicPure$resume"] == nil,
		"pure math/bits/atomic function split into spurious $resume coroutine")
	add("showcase:rtcontract_intrinsics_nonempty",
		len(rtcontract.HardwareIntrinsicSyms()) >= 60 &&
			rtcontract.HasHardwareIntrinsic("math.Sqrt", linSpec) &&
			rtcontract.HasHardwareIntrinsic("math/bits.OnesCount64", linSpec) &&
			rtcontract.HasHardwareIntrinsic("sync/atomic.AddInt64", linSpec),
		fmt.Sprintf("HardwareIntrinsicSyms=%d", len(rtcontract.HardwareIntrinsicSyms())))

	// 4. Full normalized LLVM IR golden snapshot comparison (main showcase + specializations).
	snapshotFuncs := []string{
		"main.ShowcaseBuiltins",
		"main.ShowcaseTypesHostLayout",
		"main.ShowcaseGenerics",
		"main.ShowcaseRangeIter",
		"main.ShowcaseDeferRecover",
		"main.ShowcaseSelectGo",
		"main.ShowcaseNonBlockingC",
		"main.ShowcaseCInteropVariadicAndFuncVal",
		"main.ShowcaseMathBitsAtomicPure",
		"main.ShowcaseSpecialFuncs5Forms",
		"showcase_cdecl_inc",
		"strlen$gowrap",
	}
	snapText := buildFullIRSnapshot(mainO2, snapshotFuncs) +
		"; --- Package Specialization: fmt_const (zero reflect) ---\n\n" +
		normalizeFuncBodyIR(specMod.funcs["main.FmtConstOnly"].raw) + "\n\n" +
		"; --- Package Specialization: fmt + encoding/binary + encoding/json (zero reflect) ---\n\n" +
		normalizeFuncBodyIR(specMod.funcs["main.SpecZeroReflect"].raw) + "\n"
	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "lang_showcase.ir.snap"), snapText)

	// 5. Go 1.27+ simd/archsimd IR verification & full normalized golden snapshot.
	if _, statErr := os.Stat(filepath.Join(runtime.GOROOT(), "src", "simd", "archsimd")); statErr == nil {
		t.Setenv("GOEXPERIMENT", "simd")
		simdDir := t.TempDir()
		writeTestFile(t, simdDir, "go.mod", "module example.com/simdshowcase\n\ngo 1.27\n")
		writeTestFile(t, simdDir, "main.go", simdShowcaseSrc)
		simdArts, _, err := drv.InspectPackages(context.Background(), build.Config{
			Dir:      simdDir,
			Target:   linSpec,
			OptLevel: build.OptO2,
			TrimPath: true,
			CacheDir: sharedE2ECache(t),
		}, false, ".")
		if err != nil {
			t.Fatalf("InspectPackages(simd_showcase -O2): %v", err)
		}
		simdVerifyErr := verifyArtifactsParallel(clangPath, simdArts)
		simdMod := parseIRModule(simdArts["main"].IR)
		simdDirectFn := simdMod.funcs["main.ShowcaseSIMDDirectAndMasks"]
		add("simd_showcase:opt_verify_O2_all_modules", simdVerifyErr == nil, fmt.Sprintf("%v", simdVerifyErr))
		add("simd_showcase:hw_vector_ops_emitted",
			simdDirectFn != nil &&
				strings.Contains(simdDirectFn.raw, "add <4 x i32>") &&
				strings.Contains(simdDirectFn.raw, "llvm.smax.v4i32") &&
				strings.Contains(simdDirectFn.raw, "llvm.sadd.sat.v8i16") &&
				strings.Contains(simdDirectFn.raw, "llvm.sqrt.v4f32"),
			"ShowcaseSIMDDirectAndMasks must emit native LLVM vector ops")
		simdSnap := buildFullIRSnapshot(simdMod, []string{
			"main.ShowcaseSIMDDirectAndMasks",
			"main.ShowcaseSIMD5FormsAndFMV",
		})
		assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "simd_showcase.ir.snap"), simdSnap)
	}

	enforceIRRatchet(t, "Language and IR Showcase", checks, irShowcaseGapManifest)
}
