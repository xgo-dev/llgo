package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/types"
)

const userReflectdataE2ESrc = `package userrtti

type Adder interface {
	Add(int64) int64
}

type Swapper interface {
	Swap(int64) (int64, int64)
}

type Tagger interface {
	Tag() int64
}

type Summer interface {
	Sum() int64
}

type Counter int64

func (c Counter) Add(n int64) int64 {
	return int64(c) + n
}

type Pair struct {
	A int64
	B int64
}

func (p Pair) Swap(d int64) (int64, int64) {
	return p.B + d, p.A - d
}

type Empty struct{}

func (e Empty) Tag() int64 {
	return 777
}

type BigBox struct {
	V [12]int64
}

func (b BigBox) Sum() int64 {
	var total int64
	for i := 0; i < 12; i++ {
		total += b.V[i]
	}
	// Mutating value copy must NOT mutate the boxed interface copy.
	b.V[0] = 999999
	return total
}

type Acc struct {
	Total int64
}

func (a *Acc) Add(n int64) int64 {
	a.Total += n
	return a.Total
}

type NamedStr struct {
	Tag int64
	S   string
}

var (
	KeepMapStr    map[string]int64
	KeepMapStruct map[NamedStr]int64
)

func MapStrAny() any    { return KeepMapStr }
func MapStructAny() any { return KeepMapStruct }

func makeBig(base int64) BigBox {
	var b BigBox
	for i := 0; i < 12; i++ {
		b.V[i] = base + int64(i)
	}
	return b
}

func makeStr(prefix, suffix string) string {
	return prefix + suffix
}

func TestStaticItabs() int64 {
	var a Adder = Counter(10)
	if a.Add(32) != 42 {
		return 101
	}

	var sw Swapper = Pair{A: 100, B: 200}
	x, y := sw.Swap(5)
	if x != 205 || y != 95 {
		return 102
	}

	var tg Tagger = Empty{}
	if tg.Tag() != 777 {
		return 103
	}

	// Large (>64B byval) value receiver boxed into interface; calling twice
	// proves the byval thunk copies without corrupting the boxed value.
	var su Summer = makeBig(1)
	if su.Sum() != 78 {
		return 104
	}
	if su.Sum() != 78 {
		return 105
	}

	// Promoted value-receiver method on *BigBox.
	bp := makeBig(2)
	var suPtr Summer = &bp
	if suPtr.Sum() != 90 {
		return 106
	}
	if bp.V[0] != 2 {
		return 107
	}

	// Pointer-receiver method mutating receiver state.
	acc := &Acc{Total: 7}
	var pa Adder = acc
	if pa.Add(5) != 12 {
		return 108
	}
	if pa.Add(5) != 17 {
		return 109
	}
	return 0
}

func TestDynamicAssertions() int64 {
	var e1 any = Counter(10)
	a1, ok1 := e1.(Adder)
	if !ok1 || a1.Add(32) != 42 {
		return 201
	}

	var e2 any = makeBig(1)
	s2, ok2 := e2.(Summer)
	if !ok2 || s2.Sum() != 78 {
		return 202
	}

	var e3 any = Empty{}
	if _, ok3 := e3.(Adder); ok3 {
		return 203
	}

	// Non-empty interface -> any -> non-empty interface.
	var sw Swapper = Pair{A: 10, B: 30}
	var e4 any = sw
	sw2, ok4 := e4.(Swapper)
	if !ok4 {
		return 204
	}
	x, y := sw2.Swap(2)
	if x != 32 || y != 8 {
		return 205
	}
	return 0
}

func TestFuncValEqual() int64 {
	// Exercise abi.Type.Equal *funcval calls through interface ==.
	var p1 any = Pair{A: 11, B: 22}
	var p2 any = Pair{A: 11, B: 22}
	var p3 any = Pair{A: 11, B: 23}
	if p1 != p2 || p1 == p3 {
		return 301
	}

	var b1 any = makeBig(1)
	var b2 any = makeBig(1)
	b3Val := makeBig(1)
	b3Val.V[11] = 999
	var b3 any = b3Val
	if b1 != b2 || b1 == b3 {
		return 302
	}

	// Non-regular struct containing string (exercises synthesized rtti.eq.* via *funcval).
	var ns1 any = NamedStr{Tag: 7, S: makeStr("ll", "go")}
	var ns2 any = NamedStr{Tag: 7, S: makeStr("l", "lgo")}
	var ns3 any = NamedStr{Tag: 7, S: "other"}
	if ns1 != ns2 || ns1 == ns3 {
		return 303
	}

	// Float64 NaN must not equal itself even via *funcval Equal.
	z := 0.0
	nan := z / z
	var n1 any = nan
	var n2 any = nan
	if n1 == n2 {
		return 304
	}
	return 0
}
`

// TestNativeEndToEndReflectdataABIMapsFuncValAndThunks compiles BOTH a real Go
// user package (with value/pointer receivers, >64B byval structs, multi-return
// interface methods, dynamic any->interface assertions, interface equality, and
// real abi.MapType globals) AND the pure-Go runtime overlay through all 7
// compiler stages to native machine code, links them via host clang, and runs
// the native binary to verify end-to-end RTTI ABI correctness.
func TestNativeEndToEndReflectdataABIMapsFuncValAndThunks(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native execution harness requires darwin or linux host")
	}
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		t.Skip("host clang not available")
	}

	spec := hostTarget()

	// 1. Compile pure-Go freestanding runtime overlay to native object.
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       spec,
		GoMinor:      27,
		Freestanding: true,
	})
	if err != nil {
		t.Fatalf("Resolve(runtime): %v", err)
	}
	rtFset := token.NewFileSet()
	rtASTs := make([]*ast.File, 0, len(ps.Sources))
	rtDirs := make([]*directive.FileDirectives, 0, len(ps.Sources))
	for _, sf := range ps.Sources {
		f, perr := parser.ParseFile(rtFset, sf.Name, sf.Src, parser.ParseComments)
		if perr != nil {
			t.Fatalf("parse runtime/%s: %v", sf.Name, perr)
		}
		rtASTs = append(rtASTs, f)
		rtDirs = append(rtDirs, directive.ParseFile(rtFset, f, spec.GOOS, spec.GOARCH, directive.ScopeRuntime))
	}
	rtInfo := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	rtTPkg, err := (&types.Config{Target: spec, Scope: directive.ScopeRuntime, GoVersion: "go1.27"}).Check(rtFset, "runtime", rtASTs, rtDirs, rtInfo)
	if err != nil {
		t.Fatalf("types.Check(runtime): %v", err)
	}
	rtGoPkg, err := goir.BuildPackage(goir.BuildConfig{Dirs: rtDirs, GOOS: spec.GOOS, GOARCH: spec.GOARCH, Scope: directive.ScopeRuntime}, rtTPkg, rtFset, rtASTs, rtInfo)
	if err != nil {
		t.Fatalf("goir.BuildPackage(runtime): %v", err)
	}

	// 2. Compile real Go user package through all 7 stages (including reflectdata.Lower!).
	uFset := token.NewFileSet()
	uFile, err := parser.ParseFile(uFset, "userrtti.go", userReflectdataE2ESrc, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse userrtti.go: %v", err)
	}
	uDirs := []*directive.FileDirectives{directive.ParseFile(uFset, uFile, spec.GOOS, spec.GOARCH, directive.ScopeUser)}
	uInfo := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	uTPkg, err := (&types.Config{Target: spec, Scope: directive.ScopeUser, GoVersion: "go1.27"}).Check(uFset, "example.com/userrtti", []*ast.File{uFile}, uDirs, uInfo)
	if err != nil {
		t.Fatalf("types.Check(userrtti): %v", err)
	}
	uGoPkg, err := goir.BuildPackage(goir.BuildConfig{Dirs: uDirs, GOOS: spec.GOOS, GOARCH: spec.GOARCH, Scope: directive.ScopeUser}, uTPkg, uFset, []*ast.File{uFile}, uInfo)
	if err != nil {
		t.Fatalf("goir.BuildPackage(userrtti): %v", err)
	}

	compilePkgObj := func(goPkg *goir.Package, entry string, useFacts bool, coroMode coro.Mode) []byte {
		var facts *ipa.ProgramFacts
		if useFacts {
			facts = ipa.Analyze([]*goir.RawSummary{goPkg.Summary()}, ipa.PlanOptions{EntryID: entry})
		}
		optPkg, oerr := opt.Run(goPkg, facts, opt.Options{Target: spec})
		if oerr != nil {
			t.Fatalf("opt.Run(%s): %v", entry, oerr)
		}
		coroPkg, cerr := coro.Lower(optPkg, facts, coro.Options{Mode: coroMode})
		if cerr != nil {
			t.Fatalf("coro.Lower(%s): %v", entry, cerr)
		}
		cgu, lerr := lower.Run(coroPkg, facts, lower.Options{
			Target:    spec,
			GoVersion: "go1.27",
			GCCaps:    gc.ProfilePrecise.Caps(),
		})
		if lerr != nil {
			t.Fatalf("lower.Run(%s): %v", entry, lerr)
		}
		out, berr := be.CompileCGU(cgu, backend.Options{
			Target:     spec,
			OptLevel:   backend.OptO2,
			EmitObject: true,
		})
		if berr != nil {
			t.Fatalf("CompileCGU(%s): %v", entry, berr)
		}
		return out.Object
	}

	rtObj := compilePkgObj(rtGoPkg, "runtime", true, coro.ModeStackless)
	// Compile userpkg without IPA devirtualization/pruning so every interface
	// call dispatches through emitted abi.ITab.Fun[0] -> rtti.thunk.* and full
	// abi.UncommonType tables are exercised by dynamic assertions.
	userObj := compilePkgObj(uGoPkg, "example.com/userrtti", false, coro.ModeStackful)

	tmp := t.TempDir()
	rtPath := filepath.Join(tmp, "runtime.o")
	userPath := filepath.Join(tmp, "userrtti.o")
	if err := os.WriteFile(rtPath, rtObj, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(userPath, userObj, 0o644); err != nil {
		t.Fatal(err)
	}

	symPrefix := ""
	if runtime.GOOS == "darwin" {
		symPrefix = "_"
	}
	driverC := strings.ReplaceAll(reflectdataE2EDriverC, "__SYM__", symPrefix)

	cPath := filepath.Join(tmp, "main.c")
	binPath := filepath.Join(tmp, "e2e_test")
	if err := os.WriteFile(cPath, []byte(driverC), 0o644); err != nil {
		t.Fatal(err)
	}
	if outBytes, err := exec.Command(be.ClangPath(), "-O2", cPath, userPath, rtPath, "-o", binPath).CombinedOutput(); err != nil {
		t.Fatalf("clang link E2E binary failed: %v\n%s", err, outBytes)
	}
	if outBytes, err := exec.Command(binPath).CombinedOutput(); err != nil {
		t.Fatalf("native E2E binary failed: %v\n%s", err, outBytes)
	}
}

const reflectdataE2EDriverC = `
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

typedef struct {
	uintptr_t size;
	uintptr_t ptrBytes;
	uint32_t  hash;
	uint8_t   tflag;
	uint8_t   align;
	uint8_t   fieldAlign;
	uint8_t   kind;
	void    **equal; // Go *funcval: equal[0] is code pointer
	void     *gcData;
	int32_t   str;
	int32_t   ptrToThis;
} abiType;

typedef struct {
	abiType   base;
	abiType  *key;
	abiType  *elem;
	abiType  *group;
	void    **hasher; // Go *funcval: hasher[0] is code pointer
	uintptr_t groupSize;
	uintptr_t keysOff;
	uintptr_t keyStride;
	uintptr_t elemsOff;
	uintptr_t elemStride;
	uintptr_t elemOff;
	uint32_t  flags;
} abiMapType127;

typedef struct {
	const char *ptr;
	intptr_t    len;
} goString;

typedef struct {
	int64_t  tag;
	goString s;
} namedStr;

typedef struct {
	void  *ptr;
	int8_t ok;
} ptrBool;

typedef struct {
	abiMapType127 *typ;
	void          *data;
} mapEface;

extern int64_t test_static_itabs(void) __asm__("__SYM__example.com/userrtti.TestStaticItabs");
extern int64_t test_dynamic_assertions(void) __asm__("__SYM__example.com/userrtti.TestDynamicAssertions");
extern int64_t test_funcval_equal(void) __asm__("__SYM__example.com/userrtti.TestFuncValEqual");
extern mapEface get_map_str_any(void) __asm__("__SYM__example.com/userrtti.MapStrAny");
extern mapEface get_map_struct_any(void) __asm__("__SYM__example.com/userrtti.MapStructAny");

extern void *rt_makemap(void *t, intptr_t hint, void *m) __asm__("__SYM__runtime.makemap");
extern void *rt_mapassign(void *t, void *m, void *key) __asm__("__SYM__runtime.mapassign");
extern ptrBool rt_mapaccess2(void *t, void *m, void *key) __asm__("__SYM__runtime.mapaccess2");
extern void rt_mapdelete(void *t, void *m, void *key) __asm__("__SYM__runtime.mapdelete");
extern intptr_t rt_maplen(void *m) __asm__("__SYM__runtime.maplen");

static void die(const char *msg) {
	fprintf(stderr, "FAIL: %s\n", msg);
	exit(1);
}

int main(void) {
	int64_t rc = test_static_itabs();
	if (rc != 0) {
		fprintf(stderr, "TestStaticItabs failed at check %lld\n", (long long)rc);
		return 1;
	}
	rc = test_dynamic_assertions();
	if (rc != 0) {
		fprintf(stderr, "TestDynamicAssertions failed at check %lld\n", (long long)rc);
		return 1;
	}
	rc = test_funcval_equal();
	if (rc != 0) {
		fprintf(stderr, "TestFuncValEqual failed at check %lld\n", (long long)rc);
		return 1;
	}

	// Verify emitted abi.MapType (map[NamedStr]int64) fields, *funcval Hasher,
	// *funcval Equal, and live map operations against compiler-emitted descriptors.
	abiMapType127 *mt = get_map_struct_any().typ;
	if (!mt || !mt->key || !mt->elem || !mt->group || !mt->hasher || !mt->key->equal) {
		die("emitted abi.MapType missing key/elem/group/hasher/key.equal");
	}
	if (mt->key->size != sizeof(namedStr) || mt->elem->size != sizeof(int64_t)) {
		die("emitted abi.MapType key/elem sizes mismatch");
	}
	if (mt->keysOff != 8 || mt->keyStride != 32 || mt->elemsOff != 32 || mt->elemStride != 32 || mt->elemOff != 24 || mt->groupSize != 8 + 8 * 32) {
		die("emitted Go 1.27 abi.MapType group/stride/offset fields mismatch");
	}
	if (mt->group->size != mt->groupSize) {
		die("emitted abi.MapType.Group.Size_ != GroupSize");
	}

	// Invoke emitted *funcval Hasher and *funcval Equal natively by dereferencing offset 0.
	typedef uintptr_t (*hashFn)(void *, uintptr_t);
	typedef uint8_t (*eqFn)(void *, void *);
	hashFn hfn = (hashFn)(mt->hasher[0]);
	eqFn efn = (eqFn)(mt->key->equal[0]);

	char b1[16], b2[16], b3[16];
	strcpy(b1, "key-one");
	strcpy(b2, "key-one");
	strcpy(b3, "key-two");
	namedStr k1 = {.tag = 7, .s = {b1, 7}};
	namedStr k2 = {.tag = 7, .s = {b2, 7}};
	namedStr k3 = {.tag = 7, .s = {b3, 7}};

	if (!efn(&k1, &k2)) die("emitted NamedStr Equal *funcval returned false for equal keys");
	if (efn(&k1, &k3)) die("emitted NamedStr Equal *funcval returned true for distinct keys");
	if (hfn(&k1, 12345) != hfn(&k2, 12345)) die("emitted NamedStr Hasher *funcval mismatch across distinct buffers");
	if (hfn(&k1, 12345) == hfn(&k3, 12345)) die("emitted NamedStr Hasher *funcval collided on distinct keys");

	// Drive live runtime map using the REAL compiler-emitted abi.MapType descriptor
	// (internally calling mt->key->equal via Go's *funcval closure convention!).
	void *m = rt_makemap(mt, 0, NULL);
	*(int64_t *)rt_mapassign(mt, m, &k1) = 4242;
	*(int64_t *)rt_mapassign(mt, m, &k3) = 9999;
	if (rt_maplen(m) != 2) die("live map len != 2");
	ptrBool r = rt_mapaccess2(mt, m, &k2);
	if (!r.ok || *(int64_t *)r.ptr != 4242) die("live map lookup via emitted NamedStr *funcval Equal failed");
	rt_mapdelete(mt, m, &k2);
	if (rt_maplen(m) != 1) die("live map delete failed");

	// Also verify emitted map[string]int64 hasher *funcval & Equal *funcval.
	abiMapType127 *ms = get_map_str_any().typ;
	if (!ms || !ms->key || !ms->elem || !ms->hasher || !ms->key->equal) {
		die("emitted map[string]int64 missing key/elem/hasher/equal");
	}
	hashFn shfn = (hashFn)(ms->hasher[0]);
	goString gs1 = {b1, 7}, gs2 = {b2, 7}, gs3 = {b3, 7};
	if (shfn(&gs1, 99) != shfn(&gs2, 99) || shfn(&gs1, 99) == shfn(&gs3, 99)) {
		die("emitted string Hasher *funcval failed");
	}
	return 0;
}
`
