package cgo

import (
	"context"
	"go/ast"
	"go/importer"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"
	"os/exec"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestFuncPtrTypedefsAndStructFields(t *testing.T) {
	spec := &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}
	src := `package p

/*
typedef int (*callback_t)(int);
typedef int (**callback_pp_t)(int);
typedef int (*callback_arr_t[4])(int);
typedef int fn_type_t(int);
typedef int (*cb_a)(int), (*cb_b)(int, int);

struct Ops {
	int (*run)(int);
	callback_t next;
};

static int invoke_cb(callback_t cb, int v) { return cb(v); }
static int invoke_inline(int (*cb)(int), int v) { return cb(v); }
*/
import "C"

func use(cb C.callback_t, pp C.callback_pp_t, arr C.callback_arr_t, fn *C.fn_type_t, a C.cb_a, b C.cb_b, ops C.struct_Ops) int {
	_ = pp
	_ = arr
	_ = fn
	_ = a
	_ = b
	_ = ops
	return int(C.invoke_cb(cb, 1) + C.invoke_inline(cb, 2))
}
`
	fset, files, raw := parsePackageForTest(t, spec, map[string]string{"p.go": src})
	res, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/p",
		Target:  spec,
		Fset:    fset,
		Sources: raw,
	})
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	for _, d := range res.Diagnostics {
		if d.IsError() {
			t.Fatalf("unexpected error diagnostic: %s", d.Error())
		}
	}
	if res.GeneratedGoFile == nil {
		t.Fatal("expected GeneratedGoFile")
	}
	got := string(res.GeneratedGoFile.Content)
	for _, want := range []string{
		"type _Ctype_callback_t = *[0]byte",
		"type _Ctype_callback_pp_t = **[0]byte",
		"type _Ctype_callback_arr_t = [4]*[0]byte",
		"type _Ctype_fn_type_t = [0]byte",
		"type _Ctype_cb_a = *[0]byte",
		"type _Ctype_cb_b = *[0]byte",
		"run  *[0]byte",
		"next *[0]byte",
		"func _Cfunc_invoke_cb(cb *[0]byte, v int32) int32",
		"func _Cfunc_invoke_inline(cb *[0]byte, v int32) int32",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("generated gotypes missing %q:\n%s", want, got)
		}
	}
}

func TestCFuncValuePositionGeneratesFpVar(t *testing.T) {
	spec := &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}
	src := `package p

/*
typedef int (*callback_t)(int);
extern int GoCallback(int);
extern int c_callback(int);
static int local_cb(int x) { return x + 1; }
static int invoke(callback_t cb, int v) { return cb(v); }
*/
import "C"
import "unsafe"

//export GoCallback
func GoCallback(v C.int) C.int { return v + 2 }

func takeUnsafePtr(p unsafe.Pointer) C.callback_t { return (*[0]byte)(p) }

func run() C.int {
	var raw unsafe.Pointer = C.GoCallback
	_ = uintptr(C.c_callback)
	a := C.invoke((C.callback_t)(raw), 40)
	b := C.invoke((C.callback_t)(C.c_callback), 39)
	c := C.invoke(takeUnsafePtr(C.local_cb), 41)
	d := C.local_cb(10)
	return a + b + c + d
}
`
	fset, files, raw := parsePackageForTest(t, spec, map[string]string{"p.go": src})
	res, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/p",
		Target:  spec,
		Fset:    fset,
		Sources: raw,
	})
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	for _, d := range res.Diagnostics {
		if d.IsError() {
			t.Fatalf("unexpected error diagnostic: %s", d.Error())
		}
	}
	rw := string(res.RewrittenFiles[0].Content)
	for _, want := range []string{
		"var raw unsafe.Pointer = _Cfpvar_fp_GoCallback",
		"uintptr(_Cfpvar_fp_c_callback)",
		"_Cfunc_invoke((_Ctype_callback_t)(_Cfpvar_fp_c_callback), 39)",
		"_Cfunc_invoke(takeUnsafePtr(_Cfpvar_fp_local_cb), 41)",
		"_Cfunc_local_cb(10)",
	} {
		if !strings.Contains(rw, want) {
			t.Errorf("rewritten Go missing %q:\n%s", want, rw)
		}
	}
	gotypesSrc := string(res.GeneratedGoFile.Content)
	for _, want := range []string{
		"type _Cfp_t_GoCallback func(",
		"var _Cfpvar_fp_GoCallback = func() unsafe.Pointer",
		"type _Cfp_t_c_callback func(",
		"var _Cfpvar_fp_c_callback = func() unsafe.Pointer",
		"type _Cfp_t_local_cb func(",
		"var _Cfpvar_fp_local_cb = func() unsafe.Pointer",
		"func _Cfunc_local_cb(",
	} {
		if !strings.Contains(gotypesSrc, want) {
			t.Errorf("gotypes missing %q:\n%s", want, gotypesSrc)
		}
	}
	if res.CompanionCSource == nil {
		t.Fatal("expected CompanionCSource")
	}
	// Typecheck rewritten Go + generated gotypes together to verify C.func
	// value expressions match cmd/cgo's unsafe.Pointer typing across direct
	// assignment, uintptr conversion, unsafe.Pointer args, and *[0]byte casts.
	tcFset := token.NewFileSet()
	f1, err := goparser.ParseFile(tcFset, "p.go", res.RewrittenFiles[0].Content, 0)
	if err != nil {
		t.Fatalf("parse rewritten p.go: %v", err)
	}
	f2, err := goparser.ParseFile(tcFset, res.GeneratedGoFile.Filename, res.GeneratedGoFile.Content, 0)
	if err != nil {
		t.Fatalf("parse generated gotypes: %v", err)
	}
	conf := gotypes.Config{Importer: importer.Default()}
	if _, err := conf.Check("example.com/p", tcFset, []*ast.File{f1, f2}, nil); err != nil {
		t.Fatalf("typecheck rewritten+generated cgo package failed: %v\n--- p.go ---\n%s\n--- gotypes ---\n%s", err, rw, gotypesSrc)
	}
}

func TestNonConstObjectLikeMacros(t *testing.T) {
	spec := &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}
	src := `package p

/*
static int macro_object = 7;
#define TEST_OBJECT (&macro_object)
typedef struct { int value; } wrapped_object;
static wrapped_object g_wrapped = { 11 };
#define WRAPPED_OBJ (&g_wrapped)
static int read_object(const int *p) { return *p; }
static int read_wrapped(const wrapped_object *p) { return p->value; }
*/
import "C"

func check() C.int {
	return C.read_object(C.TEST_OBJECT) + C.read_wrapped(C.WRAPPED_OBJ)
}
`
	fset, files, raw := parsePackageForTest(t, spec, map[string]string{"p.go": src})
	res, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/p",
		Target:  spec,
		Fset:    fset,
		Sources: raw,
	})
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	for _, d := range res.Diagnostics {
		if d.IsError() {
			t.Fatalf("unexpected error diagnostic: %s", d.Error())
		}
	}
	rw := string(res.RewrittenFiles[0].Content)
	if !strings.Contains(rw, "_Cfunc_read_object(_Cmacro_TEST_OBJECT())") {
		t.Errorf("rewritten Go missing _Cmacro_TEST_OBJECT() call:\n%s", rw)
	}
	if !strings.Contains(rw, "_Cfunc_read_wrapped(_Cmacro_WRAPPED_OBJ())") {
		t.Errorf("rewritten Go missing _Cmacro_WRAPPED_OBJ() call:\n%s", rw)
	}
	gotypes := string(res.GeneratedGoFile.Content)
	for _, want := range []string{
		"//llgo:link _Cmacro_TEST_OBJECT C._llgo_cgo_macro_TEST_OBJECT",
		"func _Cmacro_TEST_OBJECT() *int32",
		"//llgo:link _Cmacro_WRAPPED_OBJ C._llgo_cgo_macro_WRAPPED_OBJ",
		"func _Cmacro_WRAPPED_OBJ() *_Ctype_struct_",
	} {
		if !strings.Contains(gotypes, want) {
			t.Errorf("gotypes missing %q:\n%s", want, gotypes)
		}
	}
	if res.CompanionCSource == nil {
		t.Fatal("expected CompanionCSource")
	}
	csrc := string(res.CompanionCSource.Content)
	for _, want := range []string{
		"_llgo_cgo_macro_TEST_OBJECT(void)",
		"return (TEST_OBJECT);",
		"_llgo_cgo_macro_WRAPPED_OBJ(void)",
		"return (WRAPPED_OBJ);",
	} {
		if !strings.Contains(csrc, want) {
			t.Errorf("companion C missing %q:\n%s", want, csrc)
		}
	}
}

func TestClangProbeMacroTypes(t *testing.T) {
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skip("clang not found in PATH")
	}
	probe := &ClangHeaderProbe{}
	preamble := `
static int macro_object = 7;
#define TEST_OBJECT (&macro_object)
typedef struct { int value; } wrapped_t;
static wrapped_t g_w = { 11 };
#define WRAPPED_PTR (&g_w)
typedef int (*cb_t)(int);
static int cb_fn(int x) { return x; }
#define CB_MACRO ((cb_t)cb_fn)
static int arr[4] = { 1, 2, 3, 4 };
#define ARR_MACRO arr
`
	got, err := probe.ProbeMacroTypes(context.Background(), HeaderProbeRequest{
		Preamble: preamble,
	}, []string{"TEST_OBJECT", "WRAPPED_PTR", "CB_MACRO", "ARR_MACRO"})
	if err != nil {
		t.Fatalf("ProbeMacroTypes: %v", err)
	}
	if ct := got["TEST_OBJECT"]; ct.Base != "int" || ct.Pointer != 1 {
		t.Errorf("TEST_OBJECT = %+v, want int *", ct)
	}
	if ct := got["WRAPPED_PTR"]; ct.Base != "wrapped_t" || ct.Pointer != 1 {
		t.Errorf("WRAPPED_PTR = %+v, want wrapped_t *", ct)
	}
	if ct := got["CB_MACRO"]; !ct.IsFuncPtr || ct.Pointer != 0 {
		t.Errorf("CB_MACRO = %+v, want func ptr", ct)
	}
	if ct := got["ARR_MACRO"]; ct.Base != "int" || ct.Pointer != 1 || len(ct.ArrayDims) != 0 {
		t.Errorf("ARR_MACRO = %+v, want decayed int *", ct)
	}
}
