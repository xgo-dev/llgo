package cgo

import (
	"context"
	"go/ast"
	"go/importer"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func processCgoSnippet(t *testing.T, spec *target.Spec, src string, probe HeaderProbe) *Result {
	t.Helper()
	fset, files, sources := parsePackageForTest(t, spec, map[string]string{"snippet.go": src})
	res, err := Process(context.Background(), files, Options{
		PkgPath:     "example.com/inftest",
		Target:      spec,
		Fset:        fset,
		Sources:     sources,
		HeaderProbe: probe,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	assertNoErrors(t, res.Diagnostics)
	if res.GeneratedGoFile == nil {
		t.Fatal("expected GeneratedGoFile")
	}
	assertValidGoAndDirectives(t, spec, res.RewrittenFiles[0])
	assertValidGoAndDirectives(t, spec, *res.GeneratedGoFile)
	return res
}

func assertNonBlockingState(t *testing.T, res *Result, cName string, wantNB bool, wantInferred bool) {
	t.Helper()
	localSym := "_Cfunc_" + cName
	var found *LinkBinding
	for i := range res.Bindings {
		if res.Bindings[i].LocalSym == localSym {
			found = &res.Bindings[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("missing LinkBinding for %s in %+v", localSym, res.Bindings)
	}
	if found.InferredNonBlocking != wantInferred {
		t.Errorf("%s: InferredNonBlocking = %v, want %v (binding=%+v)", cName, found.InferredNonBlocking, wantInferred, *found)
	}
	gt := string(res.GeneratedGoFile.Content)
	linkLine := "//llgo:link " + localSym + " C." + found.CSym + "\n"
	nbPrefix := linkLine + "//llgo:nonblocking\n"
	hasNB := strings.Contains(gt, nbPrefix)
	if hasNB != wantNB {
		t.Errorf("%s: emitted //llgo:nonblocking = %v, want %v\n--- GOTYPES ---\n%s", cName, hasNB, wantNB, gt)
	}
}

func TestInferInlineNonBlockingPositive(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	src := `package posinfer

/*
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <math.h>
#include <errno.h>

#define SCALE_FACTOR 4

struct Vec2 {
	int x;
	int y;
	int abs;
};

static inline int c_add(int a, int b) {
	return a + b;
}

static int c_bitpack(uint16_t hi, uint16_t lo) {
	return (int)(((uint32_t)hi << 16) | (uint32_t)lo);
}

static inline int c_get_x(const struct Vec2 *v) {
	return v->x * SCALE_FACTOR;
}

static inline void c_set_y(struct Vec2 *v, int y) {
	v->y = y;
}

static struct Vec2 c_make_vec(int x, int y) {
	return (struct Vec2){ x, y, 0 };
}

static inline int c_cast_expr(int a, int b) {
	return (int)(a + b);
}

static inline int c_field_named_abs(struct Vec2 *v, int x) {
	v->abs = abs(x);
	return v->abs;
}

static inline int c_forward_goto(int x) {
	if (x < 0)
		goto err;
	switch (x) {
	case 0:
		return 1;
	default:
		return x > 10 ? 10 : x;
	}
err:
	return -1;
}

static inline int c_leaf(int x) { return x + 1; }
static inline int c_mid_a(int x) { return c_leaf(x) * 2; }
static inline int c_mid_b(int x) { return c_leaf(x) + 3; }
static inline int c_diamond(int x) { return c_mid_a(x) + c_mid_b(x); }

static inline size_t c_use_strlen(const char *s) { return strlen(s); }
static inline void *c_use_memcpy(void *dst, const void *src, size_t n) { return memcpy(dst, src, n); }
static inline double c_use_sin(double x) { return sin(x) + fabs(x); }

int c_strong_global(int a, int b) { return a - b; }
static __attribute__((noinline)) int c_attr_before(int x) { return x + 2; }
static inline int c_attr_after(int x) __attribute__((always_inline)) { return x + 3; }

static int c_proto_first(int x);
static int c_proto_first(int x) { return x + 5; }

static int c_proto_after(int x) { return x + 6; }
static int c_proto_after(int x);

static inline int c_errno_leaf(int x) {
	if (x < 0) {
		errno = ERANGE;
		return -1;
	}
	return x + 1;
}
*/
import "C"
import "unsafe"

func Exercise(v *C.struct_Vec2, s *C.char, dst, src unsafe.Pointer, x C.int) (C.int, error) {
	_ = C.c_add(x, 1)
	_ = C.c_bitpack(1, 2)
	_ = C.c_get_x(v)
	C.c_set_y(v, x)
	_ = C.c_make_vec(1, 2)
	_ = C.c_cast_expr(1, 2)
	_ = C.c_field_named_abs(v, x)
	_ = C.c_forward_goto(x)
	_ = C.c_diamond(x)
	_ = C.c_use_strlen(s)
	_ = C.c_use_memcpy(dst, src, 4)
	_ = C.c_use_sin(1.0)
	_ = C.c_strong_global(3, 1)
	_ = C.c_attr_before(x)
	_ = C.c_attr_after(x)
	_ = C.c_proto_first(x)
	_ = C.c_proto_after(x)
	return C.c_errno_leaf(x)
}
`
	res := processCgoSnippet(t, spec, src, nil)

	wantInferred := []string{
		"c_add", "c_bitpack", "c_get_x", "c_set_y", "c_make_vec",
		"c_cast_expr", "c_field_named_abs", "c_forward_goto",
		"c_diamond", "c_use_strlen", "c_use_memcpy", "c_use_sin",
		"c_strong_global", "c_attr_before", "c_attr_after",
		"c_proto_first", "c_proto_after", "c_errno_leaf",
	}
	for _, fn := range wantInferred {
		assertNonBlockingState(t, res, fn, true, true)
	}

	// Verify two-return errno wrapper still emits cleanly and typechecks.
	gt := string(res.GeneratedGoFile.Content)
	if !strings.Contains(gt, "func _Cfunc_c_errno_leaf_errno(x int32) (int32, error)") {
		t.Fatalf("missing errno wrapper for c_errno_leaf:\n%s", gt)
	}
	checkFset := token.NewFileSet()
	f1, err := goparser.ParseFile(checkFset, res.RewrittenFiles[0].Filename, res.RewrittenFiles[0].Content, goparser.ParseComments)
	if err != nil {
		t.Fatalf("reparse user file: %v", err)
	}
	f2, err := goparser.ParseFile(checkFset, res.GeneratedGoFile.Filename, res.GeneratedGoFile.Content, goparser.ParseComments)
	if err != nil {
		t.Fatalf("reparse gotypes: %v", err)
	}
	conf := gotypes.Config{Importer: importer.Default()}
	if _, err := conf.Check("example.com/posinfer", checkFset, []*ast.File{f1, f2}, nil); err != nil {
		t.Fatalf("go/types.Check failed: %v", err)
	}
}

func TestInferInlineNonBlockingNegative(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	src := `package neginfer

/*
#include <stdint.h>
#include <stdlib.h>
#include <unistd.h>
#include <pthread.h>
#include <setjmp.h>

typedef int (*cb_t)(int);
typedef cb_t cb_alias_t;
typedef int fn_type_t(int);

struct Ops {
	int (*run)(int);
};

static int (*g_cb)(int);
static int (*abs_global)(int);

extern int ext_decl(int x);
int proto_only(int x);
extern int GoExported(int x);

__attribute__((weak)) int weak_fn(int x) { return x + 1; }
static __attribute__((__weak__)) int weak_static(int x) { return x + 1; }
__attribute__((weak)) int weak_proto_then_body(int x);
int weak_proto_then_body(int x) { return x + 1; }
#pragma weak pragma_weak_fn
int pragma_weak_fn(int x) { return x + 1; }
static __attribute__((returns_twice)) int rt_attr(int x) { return x; }
static __attribute__((naked)) int naked_attr(int x) { return x; }
extern inline int ext_inline_fn(int x) { return x + 1; }
inline int bare_inline_fn(int x) { return x + 1; }

static int call_sleep(int x) { sleep(1); return x; }
static int call_usleep(int x) { usleep(10); return x; }
static int call_read(int fd, void *buf, size_t n) { return (int)read(fd, buf, n); }
static int call_write(int fd, const void *buf, size_t n) { return (int)write(fd, buf, n); }
static int call_mutex(void *m) { return pthread_mutex_lock(m); }
static int call_qsort(void *b, size_t n, size_t s, void *cmp) { qsort(b, n, s, cmp); return 0; }
static int call_unknown(int x) { return ext_decl(x); }
static int call_transitive_block(int x) { return call_sleep(x) + 1; }
static int call_go_export(int x) { return GoExported(x); }

static int param_fp_direct(int (*cb)(int), int x) { return x + 1; }
static int param_fp_unnamed(int (*)(int), int x) { return x + 1; }
static int param_fp_decayed(int cb(int), int x) { return x + 1; }
static int param_fp_typedef(cb_t cb, int x) { return x + 1; }
static int param_fp_alias(cb_alias_t cb, int x) { return x + 1; }
static int param_fp_fntype(fn_type_t *cb, int x) { return x + 1; }

static int indirect_call_star(void *p, int x) { return ((int (*)(int))p)(x); }
static int indirect_call_member(struct Ops *o, int x) { return o->run(x); }
static int indirect_call_dot(struct Ops o, int x) { return o.run(x); }
static int indirect_call_global(int x) { return g_cb(x); }
static int indirect_call_index(void *arr, int i) { return ((int (**)(int))arr)[i](1); }
static int indirect_call_ternary(int c, void *a, void *b) { return (c ? a : b)(1); }
static int indirect_call_ret(int x) { return ext_decl(x)(1); }

static int shadow_abs_param(int (*abs)(int), int x) { return abs(x); }
static int shadow_abs_local(int x) {
	void *abs = (void *)0;
	return abs(x);
}
static int call_abs_global(int x) { return abs_global(x); }

static int loop_while(int n) {
	int s = 0;
	while (n > 0) { s += n; n--; }
	return s;
}
static int loop_for(int n) {
	int s = 0;
	for (int i = 0; i < n; i++) { s += i; }
	return s;
}
static int loop_do(int n) {
	do { n--; } while (n > 0);
	return n;
}
static int loop_goto_back(int n) {
again:
	if (n > 0) { n--; goto again; }
	return n;
}
static int loop_goto_mutual(int n) {
	goto lb;
la:
	if (n <= 0) return 0;
	n--;
lb:
	goto la;
}
static int computed_goto(void *p) {
	goto *p;
	return 0;
}

static int rec_self(int n) {
	if (n <= 1) return 1;
	return n * rec_self(n - 1);
}
static int rec_even(int n);
static int rec_odd(int n) { return n == 0 ? 0 : rec_even(n - 1); }
static int rec_even(int n) { return n == 0 ? 1 : rec_odd(n - 1); }
static int call_rec(int n) { return rec_self(n) + 1; }

static int has_asm(int x) { __asm__ volatile("" ::: "memory"); return x; }
static int has_asm_kw(int x) { asm("nop"); return x; }
static int has_setjmp(void *env) { return setjmp(env); }
static int has_longjmp(void *env) { longjmp(env, 1); return 0; }
static int has_builtin_setjmp(void *env) { return __builtin_setjmp(env); }
static int has_atomic_call(int *p) { return __atomic_load_n(p, 0); }
static int has_atomic_type(_Atomic int *p) { return *p; }
static int has_cleanup_attr(int x) {
	int __attribute__((cleanup(call_sleep))) guard = x;
	return guard;
}
static int has_variadic(int n, ...) { return n; }
static int has_nested_fn(int x) {
	int inner(void) { return x; }
	return inner();
}
static int has_cpp_throw(int x) { throw x; }
static int has_cpp_try(int x) { try { return x; } catch (...) { return 0; } }

// Redefining an allowlisted name in the preamble must NOT let callers trust it.
static int abs(int x) { sleep(1); return x < 0 ? -x : x; }
static int call_redef_abs(int x) { return abs(x); }
*/
import "C"
import "unsafe"

//export GoExported
func GoExported(x C.int) C.int { return x + 1 }

func CallAll(p unsafe.Pointer, o *C.struct_Ops, x C.int) {
	_ = C.ext_decl(x)
	_ = C.proto_only(x)
	_ = C.weak_fn(x)
	_ = C.weak_static(x)
	_ = C.weak_proto_then_body(x)
	_ = C.pragma_weak_fn(x)
	_ = C.rt_attr(x)
	_ = C.naked_attr(x)
	_ = C.ext_inline_fn(x)
	_ = C.bare_inline_fn(x)
	_ = C.call_sleep(x)
	_ = C.call_usleep(x)
	_ = C.call_read(0, p, 4)
	_ = C.call_write(1, p, 4)
	_ = C.call_mutex(p)
	_ = C.call_qsort(p, 1, 4, p)
	_ = C.call_unknown(x)
	_ = C.call_transitive_block(x)
	_ = C.call_go_export(x)
	_ = C.param_fp_direct(p, x)
	_ = C.param_fp_unnamed(p, x)
	_ = C.param_fp_decayed(p, x)
	_ = C.param_fp_typedef(p, x)
	_ = C.param_fp_alias(p, x)
	_ = C.param_fp_fntype(p, x)
	_ = C.indirect_call_star(p, x)
	_ = C.indirect_call_member(o, x)
	_ = C.indirect_call_dot(*o, x)
	_ = C.indirect_call_global(x)
	_ = C.indirect_call_index(p, x)
	_ = C.indirect_call_ternary(x, p, p)
	_ = C.indirect_call_ret(x)
	_ = C.shadow_abs_param(p, x)
	_ = C.shadow_abs_local(x)
	_ = C.call_abs_global(x)
	_ = C.loop_while(x)
	_ = C.loop_for(x)
	_ = C.loop_do(x)
	_ = C.loop_goto_back(x)
	_ = C.loop_goto_mutual(x)
	_ = C.computed_goto(p)
	_ = C.rec_self(x)
	_ = C.rec_odd(x)
	_ = C.rec_even(x)
	_ = C.call_rec(x)
	_ = C.has_asm(x)
	_ = C.has_asm_kw(x)
	_ = C.has_setjmp(p)
	_ = C.has_longjmp(p)
	_ = C.has_builtin_setjmp(p)
	_ = C.has_atomic_call((*C.int)(p))
	_ = C.has_atomic_type((*C.int)(p))
	_ = C.has_cleanup_attr(x)
	_ = C.has_variadic(x)
	_ = C.has_nested_fn(x)
	_ = C.has_cpp_throw(x)
	_ = C.has_cpp_try(x)
	_ = C.call_redef_abs(x)
}
`
	res := processCgoSnippet(t, spec, src, nil)

	mustNotInfer := []string{
		"ext_decl", "proto_only",
		"weak_fn", "weak_static", "weak_proto_then_body", "pragma_weak_fn",
		"rt_attr", "naked_attr", "ext_inline_fn", "bare_inline_fn",
		"call_sleep", "call_usleep", "call_read", "call_write", "call_mutex",
		"call_qsort", "call_unknown", "call_transitive_block", "call_go_export",
		"param_fp_direct", "param_fp_unnamed", "param_fp_decayed",
		"param_fp_typedef", "param_fp_alias", "param_fp_fntype",
		"indirect_call_star", "indirect_call_member", "indirect_call_dot",
		"indirect_call_global", "indirect_call_index", "indirect_call_ternary", "indirect_call_ret",
		"shadow_abs_param", "shadow_abs_local", "call_abs_global",
		"loop_while", "loop_for", "loop_do", "loop_goto_back", "loop_goto_mutual", "computed_goto",
		"rec_self", "rec_odd", "rec_even", "call_rec",
		"has_asm", "has_asm_kw", "has_setjmp", "has_longjmp", "has_builtin_setjmp",
		"has_atomic_call", "has_atomic_type", "has_cleanup_attr", "has_variadic",
		"has_nested_fn", "has_cpp_throw", "has_cpp_try", "call_redef_abs",
	}
	for _, fn := range mustNotInfer {
		assertNonBlockingState(t, res, fn, false, false)
	}
}

func TestInferInlineNonBlockingFailClosedOnCxxAndUnpreprocessed(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	cases := []struct {
		name string
		src  string
	}{
		{
			name: "cxx_flag_std",
			src: `package f
/*
#cgo CFLAGS: -std=c++17
static int add(int a, int b) { return a + b; }
*/
import "C"
func F(a, b C.int) C.int { return C.add(a, b) }
`,
		},
		{
			name: "cxx_flag_x",
			src: `package f
/*
#cgo CFLAGS: -x c++
static int add(int a, int b) { return a + b; }
*/
import "C"
func F(a, b C.int) C.int { return C.add(a, b) }
`,
		},
		{
			name: "unpreprocessed_ifdef",
			src: `package f
/*
#ifdef FOO
static int add(int a, int b) { while (1) {} return a + b; }
#else
static int add(int a, int b) { return a + b; }
#endif
*/
import "C"
func F(a, b C.int) C.int { return C.add(a, b) }
`,
		},
		{
			name: "unpreprocessed_nonconst_macro",
			src: `package f
/*
#define DO_SPIN while (1) {}
static int add(int a, int b) { DO_SPIN; return a + b; }
*/
import "C"
func F(a, b C.int) C.int { return C.add(a, b) }
`,
		},
		{
			name: "unpreprocessed_local_include",
			src: `package f
/*
#include "unknown_local.h"
static int add(int a, int b) { return a + b; }
*/
import "C"
func F(a, b C.int) C.int { return C.add(a, b) }
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := processCgoSnippet(t, spec, tc.src, nil)
			assertNonBlockingState(t, res, "add", false, false)
		})
	}
}

func TestInferInlineNonBlockingWithClangProbe(t *testing.T) {
	clangPath, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not found in PATH")
	}
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	dir := t.TempDir()
	localHeader := `
#ifndef LOCAL_TEST_H
#define LOCAL_TEST_H
typedef int (*local_cb_t)(int);
#define LOCAL_ADD(a, b) ((a) + (b))
#define LOCAL_SPIN while (1) {}
#endif
`
	if err := os.WriteFile(filepath.Join(dir, "local_test.h"), []byte(localHeader), 0o644); err != nil {
		t.Fatal(err)
	}

	src := `package probeinfer

/*
#cgo CPPFLAGS: -I` + filepath.ToSlash(dir) + `
#include <string.h>
#include <math.h>
#include <errno.h>
#include <stdlib.h>
#include "local_test.h"

extern int c_blocking_ext(int x);

#define PRE_ADD(a, b) ((a) + (b))
#define PRE_BLOCK(n) c_blocking_ext(n)

static inline size_t p_strlen(const char *s) { return strlen(s); }
static inline void *p_memcpy(void *d, const void *s, size_t n) { return memcpy(d, s, n); }
static inline double p_sin(double x) { return sin(x); }
static inline int p_errno(int x) {
	if (x < 0) { errno = ERANGE; return -1; }
	return x + 1;
}
static inline int p_macro_add(int a, int b) { return PRE_ADD(a, b); }
static inline int p_local_add(int a, int b) { return LOCAL_ADD(a, b); }

static inline int p_macro_block(int x) { return PRE_BLOCK(x); }
static inline int p_local_spin(int x) { LOCAL_SPIN; return x; }
static inline int p_local_cb_param(local_cb_t cb, int x) { (void)cb; return x + 1; }
*/
import "C"
import "unsafe"

func Use(s *C.char, dst, src unsafe.Pointer, x C.int) {
	_ = C.p_strlen(s)
	_ = C.p_memcpy(dst, src, 4)
	_ = C.p_sin(1.0)
	_, _ = C.p_errno(x)
	_ = C.p_macro_add(x, 1)
	_ = C.p_local_add(x, 1)
	_ = C.p_macro_block(x)
	_ = C.p_local_spin(x)
	_ = C.p_local_cb_param(dst, x)
}
`
	probe := &ClangHeaderProbe{Dir: dir}
	_ = clangPath
	res := processCgoSnippet(t, spec, src, probe)

	for _, fn := range []string{"p_strlen", "p_memcpy", "p_sin", "p_errno", "p_macro_add", "p_local_add"} {
		assertNonBlockingState(t, res, fn, true, true)
	}
	for _, fn := range []string{"p_macro_block", "p_local_spin", "p_local_cb_param"} {
		assertNonBlockingState(t, res, fn, false, false)
	}
}

func TestScanMSVCFuncPtrTypedefs(t *testing.T) {
	hdr := `
typedef int (__cdecl *win_cb_t)(int);
typedef void (__stdcall *win_proc_t)(void *);
typedef win_cb_t win_cb_alias_t;
`
	got := make(map[string]bool)
	scanFuncPtrTypedefsFromHeader(hdr, got)
	for _, want := range []string{"win_cb_t", "win_proc_t", "win_cb_alias_t"} {
		if !got[want] {
			t.Errorf("expected %q in funcPtrTypedefs, got %v", want, got)
		}
	}
	if got["__cdecl"] || got["__stdcall"] {
		t.Errorf("calling convention leaked as typedef name: %v", got)
	}
}
