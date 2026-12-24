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

func verifyNonFreestandingReflectHooksNative(t *testing.T, clangPath string, objBytes []byte) {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return
	}
	tmp := t.TempDir()
	objPath := filepath.Join(tmp, "runtime_nonfs.o")
	if err := os.WriteFile(objPath, objBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	symPrefix := ""
	linkFlags := []string{"-Wl,--unresolved-symbols=ignore-all"}
	if runtime.GOOS == "darwin" {
		symPrefix = "_"
		linkFlags = []string{"-Wl,-undefined,dynamic_lookup"}
	}
	cSrc := strings.ReplaceAll(nonFreestandingReflectHarnessC, "__SYM__", symPrefix)
	cPath := filepath.Join(tmp, "reflect_harness.c")
	binPath := filepath.Join(tmp, "reflect_harness")
	if err := os.WriteFile(cPath, []byte(cSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"-O2", cPath, objPath, "-o", binPath}, linkFlags...)
	if out, err := exec.Command(clangPath, args...).CombinedOutput(); err != nil {
		t.Fatalf("clang link non-freestanding reflect harness failed: %v\n%s", err, out)
	}
	if out, err := exec.Command(binPath).CombinedOutput(); err != nil {
		t.Fatalf("non-freestanding reflect harness failed: %v\n%s", err, out)
	}
}

const nonFreestandingReflectHarnessC = `
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>

typedef struct {
	uintptr_t size;
	uintptr_t ptrBytes;
	uint32_t  hash;
	uint8_t   tflag;
	uint8_t   align;
	uint8_t   fieldAlign;
	uint8_t   kind;
	void     *equal;
	void     *gcData;
	int32_t   str;
	int32_t   ptrToThis;
} abiType;

extern int32_t rt_addReflectOff(void *ptr) __asm__("__SYM__runtime.rtReflectAddOff");
extern void *rt_resolveReflectOff(void *base, int32_t off) __asm__("__SYM__runtime.rtReflectResolveOff");
extern uintptr_t rt_reflectTypehash(abiType *t, void *p, uintptr_t h) __asm__("__SYM__reflect.typehash");

// Provide minimal stub for GOROOT internal/runtime/maps.AlgInit invoked by
// runtime.init when linking runtime.o standalone without maps.o.
void stub_maps_AlgInit(void) __asm__("__SYM__internal/runtime/maps.AlgInit");
void stub_maps_AlgInit(void) {}

static void die(const char *msg) {
	fprintf(stderr, "FAIL: %s\n", msg);
	exit(1);
}

int main(void) {
	uint8_t baseBuf[128] = {0};
	int dummyTarget = 777;

	// Dynamic offset must carry the 1<<30 high-bit tag and round-trip cleanly.
	int32_t dynOff = rt_addReflectOff(&dummyTarget);
	if ((dynOff & (1 << 30)) == 0) die("rtReflectAddOff missing 1<<30 dynamic tag");
	if (rt_resolveReflectOff(baseBuf, dynOff) != &dummyTarget) die("rtReflectResolveOff dynamic lookup mismatch");

	// Small positive static offsets (< 4096) and negative offsets must NOT collide
	// with registered dynamic IDs (such as ID #1).
	if (rt_resolveReflectOff(baseBuf, 1) != baseBuf + 1) die("small positive static offset 1 collided with dynamic ID");
	if (rt_resolveReflectOff(baseBuf, 16) != baseBuf + 16) die("small positive static offset 16 mismatch");
	if (rt_resolveReflectOff(baseBuf + 32, -16) != baseBuf + 16) die("negative static offset -16 mismatch");
	if (rt_resolveReflectOff(baseBuf, 0) != NULL) die("zero offset must resolve to NULL");

	// reflect.typehash: nil type returns seed; float64 +0/-0 hash identically;
	// non-regular-memory fallback hashes t.Size_ bytes deterministically.
	if (rt_reflectTypehash(NULL, NULL, 99) != 99) die("reflect.typehash(nil) != seed");
	abiType f64T = {.size = 8, .hash = 0x1234, .tflag = 0, .kind = 14};
	double pz = +0.0, nz = -0.0;
	if (rt_reflectTypehash(&f64T, &pz, 7) != rt_reflectTypehash(&f64T, &nz, 7)) {
		die("reflect.typehash float64 +0/-0 mismatch");
	}
	abiType structT = {.size = 16, .hash = 0x55aa, .tflag = 0, .kind = 25};
	uint8_t s1[16] = {1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16};
	uint8_t s2[16] = {1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,17};
	if (rt_reflectTypehash(&structT, s1, 42) == rt_reflectTypehash(&structT, s2, 42)) {
		die("reflect.typehash fallback failed to distinguish bytes");
	}
	return 0;
}
`

// TestNativeHostExecutionOfRuntimeFixes compiles the actual LLGo runtime overlay
// to native machine code on the host (macOS/Linux with clang), links it against
// a C driver, and executes end-to-end tests verifying every runtime fix at
// machine-code level:
//   - word-at-a-time backward memmove & memequal
//   - Darwin/arm64 variadic fcntl(fd, cmd, arg)
//   - assertI2ITab signature matching + receiver-prefixed sig matching + itab caching
//   - ifaceEq comparable/NaN/uncomparable panic semantics
//   - freestanding maps with non-8-byte keys/elems, faststr content equality, and iteration
//   - makeslice/growslice overflow traps
func TestNativeHostExecutionOfRuntimeFixes(t *testing.T) {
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
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       spec,
		GoMinor:      27,
		Freestanding: true,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(ps.Sources))
	fileDirs := make([]*directive.FileDirectives, 0, len(ps.Sources))
	for _, sf := range ps.Sources {
		f, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
		if perr != nil {
			t.Fatalf("parse %s: %v", sf.Name, perr)
		}
		fd := directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, directive.ScopeRuntime)
		astFiles = append(astFiles, f)
		fileDirs = append(fileDirs, fd)
	}
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeRuntime,
		GoVersion: "go1.27",
	}).Check(fset, "runtime", astFiles, fileDirs, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:   fileDirs,
		GOOS:   spec.GOOS,
		GOARCH: spec.GOARCH,
		Scope:  directive.ScopeRuntime,
	}, tpkg, fset, astFiles, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	facts := ipa.Analyze([]*goir.RawSummary{goPkg.Summary()}, ipa.PlanOptions{EntryID: "runtime"})
	optPkg, err := opt.Run(goPkg, facts, opt.Options{Target: spec})
	if err != nil {
		t.Fatalf("opt.Run: %v", err)
	}
	coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	cgu, err := lower.Run(coroPkg, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	out, err := be.CompileCGU(cgu, backend.Options{
		Target:     spec,
		OptLevel:   backend.OptO2,
		EmitObject: true,
	})
	if err != nil {
		t.Fatalf("CompileCGU: %v", err)
	}

	tmp := t.TempDir()
	rtObj := filepath.Join(tmp, "runtime.o")
	if err := os.WriteFile(rtObj, out.Object, 0o644); err != nil {
		t.Fatal(err)
	}

	symPrefix := ""
	if runtime.GOOS == "darwin" {
		symPrefix = "_"
	}
	harnessC := strings.ReplaceAll(nativeRuntimeHarnessC, "__SYM__", symPrefix)
	cPath := filepath.Join(tmp, "harness.c")
	binPath := filepath.Join(tmp, "harness")
	if err := os.WriteFile(cPath, []byte(harnessC), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(be.ClangPath(), "-O2", cPath, rtObj, "-o", binPath)
	if outBytes, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("clang link failed: %v\n%s", err, outBytes)
	}

	// Main behavioral suite (must exit 0).
	if outBytes, err := exec.Command(binPath, "main").CombinedOutput(); err != nil {
		t.Fatalf("native runtime harness (main) failed: %v\n%s", err, outBytes)
	}

	// Panic/trap subcases (must exit with non-zero status 2 and expected message).
	for _, tc := range []struct {
		mode    string
		wantMsg string
	}{
		{"uncomparable_eq", "comparing uncomparable type"},
		{"makeslice_overflow", "makeslice cap out of range"},
		{"growslice_overflow", "growslice"},
	} {
		outBytes, err := exec.Command(binPath, tc.mode).CombinedOutput()
		if err == nil {
			t.Fatalf("mode %s unexpectedly exited 0; output: %s", tc.mode, outBytes)
		}
		if !strings.Contains(string(outBytes), tc.wantMsg) {
			t.Fatalf("mode %s stderr = %q, want substring %q", tc.mode, string(outBytes), tc.wantMsg)
		}
	}
}

const nativeRuntimeHarnessC = `
#include <fcntl.h>
#include <math.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

typedef struct {
	uintptr_t size;
	uintptr_t ptrBytes;
	uint32_t  hash;
	uint8_t   tflag;
	uint8_t   align;
	uint8_t   fieldAlign;
	uint8_t   kind;
	void     *equal;
	void     *hashFn;
	void     *gcData;
	const char *name;
	void     *fields;
	void     *methods;
	int32_t   methodCount;
	int32_t   fieldCount;
} llgoRType;

typedef struct {
	const char *name;
	llgoRType  *sig;
	void       *fn;
} llgoMethod;

typedef struct {
	const char *name;
	llgoRType  *sig;
} llgoIMethod;

typedef struct {
	uintptr_t size;
	uintptr_t ptrBytes;
	uint32_t  hash;
	uint8_t   tflag;
	uint8_t   align;
	uint8_t   fieldAlign;
	uint8_t   kind;
	void     *equal;
	void     *gcData;
	int32_t   str;
	int32_t   ptrToThis;
} fsABIType;

typedef struct {
	fsABIType  base;
	fsABIType *key;
	fsABIType *elem;
} fsMapType;

typedef struct {
	void *key;
	void *elem;
	void *m;
	intptr_t idx;
} fsMapIter;

typedef struct {
	void *ptr;
	int8_t ok;
} ptrBool;

typedef struct {
	int32_t r;
	int32_t err;
} i32Pair;

typedef struct {
	const char *ptr;
	intptr_t len;
} goString;

extern void rt_memmove(void *to, void *from, uintptr_t n) __asm__("__SYM__runtime.memmove");
extern uint8_t rt_memequal(void *a, void *b, uintptr_t n) __asm__("__SYM__runtime.memequal");
extern void *rt_assertI2ITab(void *wantInter, uint8_t isEface, void *tab) __asm__("__SYM__runtime.assertI2ITab");
extern uint8_t rt_nilinterequalVal(void *xTyp, void *xData, void *yTyp, void *yData) __asm__("__SYM__runtime.nilinterequalVal");
extern void *rt_makemap(void *t, intptr_t hint, void *m) __asm__("__SYM__runtime.makemap");
extern void *rt_mapassign(void *t, void *m, void *key) __asm__("__SYM__runtime.mapassign");
extern ptrBool rt_mapaccess2(void *t, void *m, void *key) __asm__("__SYM__runtime.mapaccess2");
extern void rt_mapdelete(void *t, void *m, void *key) __asm__("__SYM__runtime.mapdelete");
extern intptr_t rt_maplen(void *m) __asm__("__SYM__runtime.maplen");
extern void *rt_mapassign_faststr(void *t, void *m, goString k) __asm__("__SYM__runtime.mapassign_faststr");
extern ptrBool rt_mapaccess2_faststr(void *t, void *m, goString k) __asm__("__SYM__runtime.mapaccess2_faststr");
extern void rt_mapdelete_faststr(void *t, void *m, goString k) __asm__("__SYM__runtime.mapdelete_faststr");
extern void rt_mapiterinit(void *t, void *m, void *it) __asm__("__SYM__runtime.mapiterinit");
extern void rt_mapiternext(void *it) __asm__("__SYM__runtime.mapiternext");
extern void *rt_makeslice(void *elemRTTI, intptr_t length, intptr_t cap) __asm__("__SYM__runtime.makeslice");
extern void *rt_growslice(void *oldPtr, intptr_t oldLen, intptr_t oldCap, intptr_t addLen, uintptr_t elemSize, intptr_t *outCap) __asm__("__SYM__runtime.growslice");
extern i32Pair rt_osFcntl(int32_t fd, int32_t cmd, int32_t arg) __asm__("__SYM__runtime.osFcntl");

static void dummy_fn(void) {}

static void die(const char *msg) {
	fprintf(stderr, "FAIL: %s\n", msg);
	exit(1);
}

static void test_memmove_memequal(void) {
	uint8_t buf[160], ref[160];
	int shifts[] = {1, 3, 7, 8, 15};
	for (int s = 0; s < 5; s++) {
		int d = shifts[s];
		for (uintptr_t n = 0; n <= 97; n++) {
			for (int i = 0; i < 160; i++) {
				buf[i] = (uint8_t)(i * 37 + 13);
				ref[i] = buf[i];
			}
			rt_memmove(buf + d, buf, n);
			memmove(ref + d, ref, n);
			if (!rt_memequal(buf, ref, 160) || memcmp(buf, ref, 160) != 0) {
				die("backward overlapping memmove mismatch");
			}
			rt_memmove(buf, buf + d, n);
			memmove(ref, ref + d, n);
			if (!rt_memequal(buf, ref, 160) || memcmp(buf, ref, 160) != 0) {
				die("forward overlapping memmove mismatch");
			}
		}
	}
	uint8_t a[65], b[65];
	memset(a, 0x5A, sizeof(a));
	memset(b, 0x5A, sizeof(b));
	if (!rt_memequal(a, b, 65)) die("memequal identical failed");
	for (int pos = 0; pos < 65; pos++) {
		b[pos] ^= 1;
		if (rt_memequal(a, b, 65)) die("memequal missed differing byte");
		b[pos] ^= 1;
	}
}

static void test_fcntl_variadic(void) {
	int fds[2];
	if (pipe(fds) != 0) die("pipe failed");
	i32Pair r1 = rt_osFcntl(fds[0], F_SETFD, FD_CLOEXEC);
	if (r1.err != 0 || r1.r < 0) die("osFcntl F_SETFD FD_CLOEXEC failed");
	i32Pair r2 = rt_osFcntl(fds[0], F_GETFD, 0);
	if (r2.err != 0 || (r2.r & FD_CLOEXEC) == 0) die("osFcntl F_GETFD did not observe FD_CLOEXEC");
	i32Pair r3 = rt_osFcntl(fds[0], F_SETFD, 0);
	if (r3.err != 0) die("osFcntl F_SETFD 0 failed");
	i32Pair r4 = rt_osFcntl(fds[0], F_GETFD, 0);
	if (r4.err != 0 || (r4.r & FD_CLOEXEC) != 0) die("osFcntl F_GETFD still had FD_CLOEXEC");
	close(fds[0]);
	close(fds[1]);
}

static void test_iface_itab_and_eq(void) {
	llgoRType sigWant   = {.hash = 101, .kind = 19, .name = "func(int)->(string)"};
	llgoRType sigRecvOk = {.hash = 202, .kind = 19, .name = "func(N(\"pkg.T\"),int)->(string)"};
	llgoRType sigWrong  = {.hash = 303, .kind = 19, .name = "func(N(\"pkg.T\"),int)->(int)"};

	llgoIMethod im = {.name = "Foo", .sig = &sigWant};
	llgoRType inter = {.kind = 20, .name = "pkg.I", .methods = &im, .methodCount = 1};

	llgoMethod cmOk = {.name = "Foo", .sig = &sigRecvOk, .fn = (void*)&dummy_fn};
	llgoRType concreteOk = {.hash = 777, .kind = 25, .name = "pkg.T", .methods = &cmOk, .methodCount = 1};

	llgoMethod cmBad = {.name = "Foo", .sig = &sigWrong, .fn = (void*)&dummy_fn};
	llgoRType concreteBad = {.hash = 888, .kind = 25, .name = "pkg.Bad", .methods = &cmBad, .methodCount = 1};

	void *tab1 = rt_assertI2ITab(&inter, 1, &concreteOk);
	if (!tab1) die("assertI2ITab failed on matching receiver-prefixed sig");
	void *tab2 = rt_assertI2ITab(&inter, 1, &concreteOk);
	if (tab1 != tab2) die("assertI2ITab did not cache itab");
	void *tabBad = rt_assertI2ITab(&inter, 1, &concreteBad);
	if (tabBad != NULL) die("assertI2ITab matched mismatched signature");

	llgoRType intType = {.size = 8, .tflag = (1 << 3), .kind = 6, .name = "int64"};
	int64_t x = 42, y = 42, z = 99;
	if (!rt_nilinterequalVal(&intType, &x, &intType, &y)) die("ifaceEq regular memory equal failed");
	if (rt_nilinterequalVal(&intType, &x, &intType, &z)) die("ifaceEq regular memory unequal failed");

	llgoRType f64Type = {.size = 8, .tflag = 0, .kind = 14, .name = "float64"};
	double nanVal = NAN;
	if (rt_nilinterequalVal(&f64Type, &nanVal, &f64Type, &nanVal)) die("ifaceEq NaN==NaN must be false even for same ptr");
}

static void test_freestanding_maps(void) {
	// 24-byte key, 32-byte elem (non-8-byte!).
	fsABIType k24 = {.size = 24, .kind = 17};
	fsABIType e32 = {.size = 32, .kind = 17};
	fsMapType mt24 = {.base = {.size = sizeof(void*), .kind = 21}, .key = &k24, .elem = &e32};

	void *m = rt_makemap(&mt24, 2, NULL);
	for (int i = 0; i < 20; i++) {
		uint8_t k[24], v[32];
		memset(k, (uint8_t)(i + 1), 24);
		k[23] = (uint8_t)(i ^ 0xA5);
		memset(v, (uint8_t)(i + 100), 32);
		v[31] = (uint8_t)(i * 3);
		void *slot = rt_mapassign(&mt24, m, k);
		memcpy(slot, v, 32);
	}
	if (rt_maplen(m) != 20) die("freestanding maplen != 20");
	for (int i = 0; i < 20; i++) {
		uint8_t k[24], want[32];
		memset(k, (uint8_t)(i + 1), 24);
		k[23] = (uint8_t)(i ^ 0xA5);
		memset(want, (uint8_t)(i + 100), 32);
		want[31] = (uint8_t)(i * 3);
		ptrBool res = rt_mapaccess2(&mt24, m, k);
		if (!res.ok || memcmp(res.ptr, want, 32) != 0) die("freestanding 24B/32B map lookup mismatch");
	}
	int iterCount = 0;
	fsMapIter it;
	rt_mapiterinit(&mt24, m, &it);
	while (it.key != NULL) {
		if (it.elem == NULL) die("mapiter elem nil");
		iterCount++;
		rt_mapiternext(&it);
	}
	if (iterCount != 20) die("mapiter count != 20");

	// Faststr with distinct backing buffers for identical string contents.
	fsABIType kStr = {.size = sizeof(goString), .kind = 24};
	fsABIType eInt = {.size = 8, .kind = 6};
	fsMapType mtStr = {.base = {.size = sizeof(void*), .kind = 21}, .key = &kStr, .elem = &eInt};
	void *sm = rt_makemap(&mtStr, 0, NULL);
	char buf1[16], buf2[16];
	strcpy(buf1, "hello-llgo");
	strcpy(buf2, "hello-llgo");
	goString s1 = {buf1, 10};
	goString s2 = {buf2, 10};
	*(int64_t*)rt_mapassign_faststr(&mtStr, sm, s1) = 12345;
	ptrBool sr = rt_mapaccess2_faststr(&mtStr, sm, s2);
	if (!sr.ok || *(int64_t*)sr.ptr != 12345) die("faststr lookup across distinct backing buffers failed");
	rt_mapdelete_faststr(&mtStr, sm, s2);
	if (rt_maplen(sm) != 0) die("faststr delete failed");
}

static void test_slice_growth(void) {
	llgoRType elemT = {.size = 8};
	int64_t *p = (int64_t*)rt_makeslice(&elemT, 2, 2);
	p[0] = 11;
	p[1] = 22;
	intptr_t outCap = 0;
	int64_t *q = (int64_t*)rt_growslice(p, 2, 2, 10, 8, &outCap);
	if (outCap < 12 || q[0] != 11 || q[1] != 22) die("growslice failed");
}

int main(int argc, char **argv) {
	const char *mode = argc > 1 ? argv[1] : "main";
	if (strcmp(mode, "main") == 0) {
		test_memmove_memequal();
		test_fcntl_variadic();
		test_iface_itab_and_eq();
		test_freestanding_maps();
		test_slice_growth();
		return 0;
	}
	if (strcmp(mode, "uncomparable_eq") == 0) {
		llgoRType sliceType = {.size = 24, .kind = 23, .name = "[]int"};
		uint8_t dummy[24] = {0};
		(void)rt_nilinterequalVal(&sliceType, dummy, &sliceType, dummy);
		return 0;
	}
	if (strcmp(mode, "makeslice_overflow") == 0) {
		llgoRType elemT = {.size = 8};
		(void)rt_makeslice(&elemT, 0, INTPTR_MAX);
		return 0;
	}
	if (strcmp(mode, "growslice_overflow") == 0) {
		intptr_t outCap = 0;
		(void)rt_growslice(NULL, INTPTR_MAX - 1, 4, 10, 8, &outCap);
		return 0;
	}
	return 1;
}
`
