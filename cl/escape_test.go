package cl

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/goescape"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/ssa/ssatest"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func TestEscapeResolvedInstructionContracts(t *testing.T) {
	const src = `package effects
import "unsafe"
var sink unsafe.Pointer
//go:linkname load llgo.atomicLoad
func load(p *unsafe.Pointer) unsafe.Pointer { panic("not the called body") }
//go:linkname store llgo.atomicStore
func store(p *unsafe.Pointer, v unsafe.Pointer) {}
//go:linkname unordered llgo.atomicStoreUnordered
func unordered(p *unsafe.Pointer, v unsafe.Pointer) {}
//go:linkname exchange llgo.atomicXchg
func exchange(p *unsafe.Pointer, v unsafe.Pointer) unsafe.Pointer { return nil }
//go:linkname compare llgo.atomicCmpXchg
func compare(p *unsafe.Pointer, old, new unsafe.Pointer) (unsafe.Pointer,bool) { return nil,false }
//go:linkname compareOK llgo.atomicCmpXchgOK
func compareOK(p *unsafe.Pointer, old, new unsafe.Pointer) bool {return false}
//go:linkname add llgo.atomicAddReturnNew
func add(p *int64, n int64) int64 {return 0}
//go:linkname ignore llgo.skip
func ignore(any) {panic("not the called body")}
//go:linkname hide llgo.noescape
func hide(p unsafe.Pointer) unsafe.Pointer {panic("not the called body")}
//go:noescape
func borrow(*int)
//go:noescape
func callback(func())
func reader(p unsafe.Pointer) unsafe.Pointer {return load(&p)}
func writer() {x:=1;store(&sink,unsafe.Pointer(&x))}
func unorderedWriter() {x:=1;unordered(&sink,unsafe.Pointer(&x))}
func exchangeWriter() {x:=1;exchange(&sink,unsafe.Pointer(&x))}
func compareWriter() {x:=1;compare(&sink,nil,unsafe.Pointer(&x))}
func compareOKWriter() {x:=1;compareOK(&sink,nil,unsafe.Pointer(&x))}
func adder(x int64)int64 {return add(&x,1)}
func discarded(x int) {ignore(&x)}
func hidden(x int) int {return *(*int)(hide(unsafe.Pointer(&x)))}
//go:linkname alive llgo.keepAlive
func alive(any) { panic("not the called body") }
func kept(x int) {alive(&x)}
func keptValue(x int) {alive(struct{ P *int; N int }{&x, 0})}
func keptCallback(x int) {alive(func(){sink=unsafe.Pointer(&x)})}
func hiddenMutation(s string) byte {b:=[]byte(s);q:=hide(unsafe.Pointer(&b[0]));*(*byte)(q)++;return b[0]}
func ordinaryPointerInteger(x int) uintptr {return uintptr(unsafe.Pointer(&x))}
func borrowed(x int) {borrow(&x)}
func called(x int) {callback(func(){sink=unsafe.Pointer(&x)})}
`
	ir := compileInterfaceBoxIR(t, src, ssa.InstantiateGenerics, nil, false)
	for _, name := range []string{"reader", "discarded", "borrowed", "adder", "hidden", "kept", "keptValue", "keptCallback"} {
		if body := llvmFunction(t, ir, "effects."+name); strings.Contains(body, "runtime.Alloc") {
			t.Errorf("%s retains borrowed storage:\n%s", name, body)
		}
	}
	for _, name := range []string{"writer", "unorderedWriter", "exchangeWriter", "compareWriter", "compareOKWriter", "called", "ordinaryPointerInteger"} {
		if body := llvmFunction(t, ir, "effects."+name); !strings.Contains(body, "runtime.Alloc") {
			t.Errorf("%s lost published pointer:\n%s", name, body)
		}
	}
	if body := llvmFunction(t, ir, "effects.hiddenMutation"); strings.Contains(body, "StringToBytesReadOnly") || !strings.Contains(body, "StringToBytesBuffer") {
		t.Fatalf("NoEscape hid mutation and borrowed immutable string storage:\n%s", body)
	}
}

func TestSIMDArrayEscape(t *testing.T) {
	_, bridge := buildCallerFrameSSAProgram(t, "simd/archsimd", `package archsimd
type v128 struct { _ [0]func() }
type Float32x4 struct { tag v128; vals [4]float32 }
//go:noescape
func LoadFloat32x4Array(s *[4]float32) Float32x4
//go:noescape
func (x Float32x4) StoreArray(s *[4]float32)
func (x Float32x4) Store(s []float32) { x.StoreArray((*[4]float32)(s)) }
type Int32x4 struct { tag v128; vals [4]int32 }
func (x Int32x4) StoreArray(s *[4]int32)
`, "simd/internal/bridge", `package bridge
import "simd/archsimd"
type Float32x4 archsimd.Float32x4
func (x Float32x4) Store(s []float32) { archsimd.Float32x4(x).Store(s) }
func Local(x Float32x4, n int) float32 {
	s := make([]float32, n)
	x.Store(s)
	return s[0]
}
func Load(n int) archsimd.Float32x4 {
	s := make([]float32, n)
	return archsimd.LoadFloat32x4Array((*[4]float32)(s))
}
func Returned(x Float32x4, n int) []float32 {
	s := make([]float32, n)
	x.Store(s)
	return s
}
func Unannotated(x archsimd.Int32x4, n int) {
	s := make([]int32, n)
	x.StoreArray((*[4]int32)(s))
}
`)
	store := bridge.Prog.LookupMethod(bridge.Type("Float32x4").Type(), bridge.Pkg, "Store")
	for _, target := range []llssa.Target{
		{GOOS: "linux", GOARCH: "amd64"},
		{GOOS: "darwin", GOARCH: "arm64"},
		{GOOS: "wasip1", GOARCH: "wasm"},
	} {
		t.Run(target.GOARCH, func(t *testing.T) {
			prog := newLLSSAProgForTarget(t, &target)
			defer prog.Dispose()
			facts := PrepareEscapeAnalysis(prog, bridge.Prog, nil)
			if summary, ok := facts.Summary(store); !ok || len(summary.Parameters) != 2 || summary.Parameters[1].Mutator != 1 {
				t.Errorf("Store lost its destination write: %+v", summary)
			}
			for name, heap := range map[string]bool{"Local": false, "Load": false, "Returned": true, "Unannotated": true} {
				site := findFirstInstr[*ssa.MakeSlice](t, bridge.Func(name))
				if d, ok := facts.LookupDecision(site); !ok || d.Heap != heap {
					t.Errorf("%s: got %+v, want heap=%v", name, d, heap)
				}
			}
		})
	}
}

func TestSIMDSliceStackCapacity(t *testing.T) {
	_, bridge := buildCallerFrameSSAProgram(t, "simd/archsimd", `package archsimd
type v512 struct { _ [0]func() }
type Float32x16 struct { tag v512; vals [16]float32 }
func (Float32x16) Len() int { return 16 }
//go:noescape
func (x Float32x16) StoreArray(s *[16]float32)
func (x Float32x16) Store(s []float32) { x.StoreArray((*[16]float32)(s)) }
`, "simd/internal/bridge", `package bridge
import "simd/archsimd"
type Float32x16 archsimd.Float32x16
func (x Float32x16) Len() int { return archsimd.Float32x16(x).Len() }
func Wide(x Float32x16) float32 {
	s := make([]float32, x.Len())
	archsimd.Float32x16(x).Store(s)
	return s[0]
}
func Direct(x archsimd.Float32x16, n int) int { return len(make([]float32, n, x.Len())) }
func Mismatch(x Float32x16) int { return len(make([]float64, x.Len())) }
func reserve(p *[65500]byte) byte { return p[0] }
func Budget(x Float32x16) int {
	a := new([65500]byte)
	n := reserve(a)
	return len(make([]float32, x.Len())) + int(n)
}
func Escape(x Float32x16) []float32 { return make([]float32, x.Len()) }
`)
	prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64"})
	defer prog.Dispose()
	opts := Options{EscapeAnalysis: PrepareEscapeAnalysis(prog, bridge.Prog, nil)}
	pkg, _, err := NewPackageExWithEmbedMetaOptions(prog, nil, nil, nil, bridge, nil, nil, false, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer pkg.Module().Dispose()
	for name, want := range map[string]string{
		"Wide": "alloca [16 x float]", "Direct": "alloca [16 x float]", "Mismatch": "alloca [4 x double]",
		"Budget": `runtime.MakeSlice"(`, "Escape": `runtime.MakeSlice"(`,
	} {
		body := mustNamedFunction(t, pkg.Module(), "simd/internal/bridge."+name).String()
		if !strings.Contains(body, want) {
			t.Errorf("%s missing %q:\n%s", name, want, body)
		}
	}
}

func TestMissingEscapeFactsAreConservative(t *testing.T) {
	var result *goescape.Result
	if decision := result.Decision(&ssa.Alloc{}); !decision.Heap || decision.Reason == "" {
		t.Fatalf("missing facts accepted: %+v", decision)
	}
	ctx := &context{}
	if !ctx.stackStorage(&ssa.Alloc{}) || ctx.stackStorage(&ssa.Alloc{Heap: true}) || ctx.stackStorage(&ssa.MakeClosure{}) {
		t.Fatal("missing analysis must preserve only existing SSA-local allocations")
	}
}

func TestEscapeTargetStorageConstraints(t *testing.T) {
	const src = `package placement
func use(p *[131072]byte) byte { return p[0] }
func large() byte { return use(new([131072]byte)) }
func local(p *int) *int { var values [2]*int; values[0] = p; return values[0] }
func borrow(p **int) *int { return *p }
func promoted(p *int) *int { return borrow(&p) }
`
	target := &llssa.Target{GOOS: "wasip1", GOARCH: "wasm"}
	ir := compileInterfaceBoxIR(t, src, ssa.InstantiateGenerics, target, true)
	for _, name := range []string{"large"} {
		if body := llvmFunction(t, ir, "placement."+name); !strings.Contains(body, "runtime.Alloc") {
			t.Errorf("%s must retain heap storage:\n%s", name, body)
		}
	}
	if body := llvmFunction(t, ir, "placement.promoted"); strings.Contains(body, "runtime.Alloc") || !ssatest.HasStackFieldRootMap(ir) {
		t.Errorf("promoted stack fields lost typed roots:\n%s", body)
	}
	if body := llvmFunction(t, ir, "placement.local"); strings.Contains(body, "runtime.Alloc") {
		t.Errorf("SSA-local pointer fields should retain their existing root plan:\n%s", body)
	}
}

func TestEscapeCABIExistingStackStorage(t *testing.T) {
	const src = `package C
var Sink int32
func Reset_Handler() { values := [3]int32{9,10,11}; Sink = values[1] }
`
	ir := compileInterfaceBoxIR(t, src, ssa.GlobalDebug, nil, false)
	if body := llvmFunction(t, ir, "Reset_Handler"); strings.Contains(body, "runtime.Alloc") {
		t.Fatalf("C-ABI locals introduced a Go runtime dependency:\n%s", body)
	}
}

func TestEscapeTransientStorageTargets(t *testing.T) {
	const src = `package transient
func bytesUse(b []byte)int{return int(b[0])+len(b)}
func stringUse(s string)int{return int(s[0])+len(s)}
func fixed(x byte)int{b:=make([]byte,16);b[0]=x;return bytesUse(b)}
func dynamic(n int)int{b:=make([]byte,n);return bytesUse(b)}
func wide(n int64)int{b:=make([]byte,n);return bytesUse(b)}
func returning(n int)[]byte{return make([]byte,n)}
func fromBytes(b []byte)int{return stringUse(string(b))}
func toBytes(s string)int{b:=[]byte(s);b[0]++;return bytesUse(b)}
func readOnly(s string)int{return bytesUse([]byte(s))}
func compare(b []byte,s string)bool{return string(b)==s}
func lookup(m map[string]int,b []byte)int{return m[string(b)]}
func fromRunes(r []rune)int{return stringUse(string(r))}
func toRunes(s string)int{return len([]rune(s))}
func concat(a,b string)int{return stringUse(a+b)}
func localMap(n int)int{m:=make(map[int]int);m[0]=n;return m[0]}
func returnedMap()map[int]int{return make(map[int]int)}
func pointers(n int)int{s:=make([]*int,n);return len(s)}
`
	for _, tc := range []struct {
		os, arch string
		roots    bool
	}{
		{"darwin", "arm64", false}, {"linux", "amd64", false}, {"windows", "386", false}, {"wasip1", "wasm", true},
	} {
		t.Run(tc.os+"/"+tc.arch, func(t *testing.T) {
			t.Setenv("GOOS", tc.os)
			t.Setenv("GOARCH", tc.arch)
			source := src
			// This harness's source runtime importer uses the host build
			// context. Wide helper declarations are checked by the target-aware
			// SSA make test and by actual Wasm execution instead.
			if tc.arch == "386" || tc.arch == "wasm" {
				source = strings.ReplaceAll(source, "func wide(n int64)int{b:=make([]byte,n);return bytesUse(b)}", "")
			}
			ir := compileInterfaceBoxIR(t, source, ssa.InstantiateGenerics, &llssa.Target{GOOS: tc.os, GOARCH: tc.arch}, tc.roots)
			for name, helper := range map[string]string{
				"dynamic": "MakeSliceBuffer", "fromBytes": "StringFromBytesReadOnly", "toBytes": "StringToBytesBuffer",
				"fromRunes": "StringFromRunesBuffer", "toRunes": "StringToRunesBuffer", "concat": "StringCatBuffer", "readOnly": "StringToBytesReadOnly", "compare": "StringFromBytesReadOnly", "lookup": "StringFromBytesReadOnly",
			} {
				if body := llvmFunction(t, ir, "transient."+name); !strings.Contains(body, "runtime."+helper) {
					t.Errorf("%s missing runtime.%s:\n%s", name, helper, body)
				}
			}
			if body := llvmFunction(t, ir, "transient.fixed"); strings.Contains(body, "runtime.Alloc") {
				t.Errorf("fixed make stayed on heap:\n%s", body)
			}
			if body := llvmFunction(t, ir, "transient.returning"); strings.Contains(body, "MakeSliceBuffer") {
				t.Errorf("returned slice uses local buffer:\n%s", body)
			}
			if body := llvmFunction(t, ir, "transient.returnedMap"); strings.Contains(body, "MakeMapBuffer") {
				t.Errorf("returned map uses local header:\n%s", body)
			}
			if body := llvmFunction(t, ir, "transient.localMap"); !strings.Contains(body, "MakeMapBuffer") {
				t.Errorf("wrong map storage with roots=%v:\n%s", tc.roots, body)
			}
			if body := llvmFunction(t, ir, "transient.pointers"); !strings.Contains(body, "MakeSliceBuffer") {
				t.Errorf("wrong pointer slice storage with roots=%v:\n%s", tc.roots, body)
			}
			if tc.arch != "386" && tc.arch != "wasm" {
				if body := llvmFunction(t, ir, "transient.wide"); !strings.Contains(body, "MakeSliceBuffer") {
					t.Errorf("wide make lost checked helper:\n%s", body)
				}
			}
		})
	}
}

func TestEscapeLayoutDoesNotPopulateBackendTypes(t *testing.T) {
	// Source patches may replace a named type with the same layout and fewer
	// methods. Caching the original type in the coordinator before lowering
	// caused shared/archive builds to emit nonexistent runtime methods.
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "layout.go", `package layout
type T struct { X int }
func (T) OriginalOnly() {}
func f() *T { return new(T) }
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg, _, err := ssautil.BuildPackage(&types.Config{}, fset, types.NewPackage("layout", "layout"), []*ast.File{file}, ssa.InstantiateGenerics)
	if err != nil {
		t.Fatal(err)
	}
	prog := newLLSSAProgForTarget(t, nil)
	defer prog.Dispose()
	PrepareEscapeAnalysis(prog, pkg.Prog, nil)
	original := pkg.Pkg.Scope().Lookup("T").Type().(*types.Named)
	replacement := types.NewNamed(types.NewTypeName(token.NoPos, pkg.Pkg, "T", nil), original.Underlying(), nil)
	if got := prog.Type(replacement, llssa.GoDecl).RawType().(*types.Named); got.NumMethods() != 0 {
		t.Fatal("layout queries cached the original type's methods in the backend")
	}
}

func TestEscapeFunctionStackBudget(t *testing.T) {
	const src = `package stackbudget
import _ "unsafe"
//go:linkname KeepAlive llgo.keepAlive
func KeepAlive(any)
func boxes(p [32768]byte) { KeepAlive(p); KeepAlive(p); KeepAlive(p) }
func keepWithHelpers(p [65520]byte, s string) byte { KeepAlive(p); b:=[]byte(s); b[0]++; return b[0] }
func use(p *[32768]byte) byte { return p[0] }
func objects(x byte)byte{a:=new([32768]byte);b:=new([32768]byte);c:=new([32768]byte);a[0]=x;b[0]=x;c[0]=x;return use(a)+use(b)+use(c)}
func reserve(p *[65500]byte) byte{return p[0]}
func runes(s string)rune{a:=new([65500]byte);x:=reserve(a);return []rune(s)[0]+rune(x)}
func bytes(s string)byte{a:=new([65500]byte);x:=reserve(a);b:=[]byte(s);b[0]++;return b[0]+x}
func maps(x int)int{a:=new([65500]byte);n:=reserve(a);m:=make(map[int]int);m[x]=x;return m[x]+int(n)}
type I interface{M()}
func full(p *[65536]byte)byte{return p[0]}
func receiver(v I)byte{a:=new([65536]byte);x:=full(a);v.M();return x}
`
	ir := compileInterfaceBoxIR(t, src, ssa.InstantiateGenerics, nil, false)
	if body := llvmFunction(t, ir, "stackbudget.boxes"); strings.Count(body, "alloca [32768 x i8]") != 2 || !strings.Contains(body, "runtime.AllocAtomicU") {
		t.Fatalf("KeepAlive boxes bypassed the shared 64 KiB budget:\n%s", body)
	}
	if body := llvmFunction(t, ir, "stackbudget.keepWithHelpers"); strings.Contains(body, "StringToBytesBuffer") {
		t.Fatalf("conversion buffer ignored the KeepAlive box reservation:\n%s", body)
	}
	if body := llvmFunction(t, ir, "stackbudget.objects"); strings.Count(body, "runtime.AllocAtomicU") != 1 {
		t.Fatalf("function budget did not retain one large object on heap:\n%s", body)
	}
	if body := llvmFunction(t, ir, "stackbudget.runes"); strings.Contains(body, "StringToRunesBuffer") || !strings.Contains(body, "StringToRunes") {
		t.Fatalf("rune buffer charged as bytes:\n%s", body)
	}
	if body := llvmFunction(t, ir, "stackbudget.bytes"); !strings.Contains(body, "StringToBytesBuffer") {
		t.Fatalf("small byte buffer lost remaining budget:\n%s", body)
	}
	if body := llvmFunction(t, ir, "stackbudget.maps"); strings.Contains(body, "MakeMapBuffer") {
		t.Fatalf("map header/bucket ignored the budget:\n%s", body)
	}
	if body := llvmFunction(t, ir, "stackbudget.receiver"); strings.Contains(body, "IfacePtrDataBuffer") || strings.Contains(body, "IfacePtrData") {
		t.Fatalf("receiver adapter unexpectedly retained legacy IfacePtrData helper:\n%s", body)
	}
}
