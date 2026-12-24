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
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/reflectdata"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

// buildReflectdataMapTestObject compiles a real goir.Package containing map
// types through reflectdata.Lower and LLVM object codegen, exporting a root
// pointer table ("fsmaptest.mapDescs") so -O2 retains the LinkOnceODR map RTTI
// descriptors and synthesized Eq *funcval globals for external native linking.
func buildReflectdataMapTestObject(t *testing.T, be backend.Backend, spec *target.Spec) []byte {
	t.Helper()
	ws := spec.WordSize()
	as := spec.PtrSize()
	pkg := goir.NewPackage("example.com/fsmaptest", ws, as)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	strT := pkg.AddBasicType(goir.TypeString)
	k24 := pkg.AddArrayType(i64, 3)
	e32 := pkg.AddArrayType(i64, 4)
	e16 := pkg.AddArrayType(i64, 2)
	compKey := pkg.AddStructType("example.com/fsmaptest.CompKey", []goir.FieldDesc{
		{Name: "Label", TypeID: strT},
		{Name: "ID", TypeID: i64},
	})

	arrMap := pkg.AddMapType(k24, e32)
	strMap := pkg.AddMapType(strT, i64)
	compMap := pkg.AddMapType(compKey, e16)
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/fsmaptest", as)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{Target: spec, GoVersion: "go1.27"}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	ptrT := cgu.AddType(lir.PhysPtr, as, as)
	tblT := cgu.AddArrayType(ptrT, 3)
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:     "fsmaptest.mapDescs",
		TypeID:  tblT,
		Linkage: lir.LinkExternal,
		Const:   true,
		Align:   int32(as),
		Data:    make([]byte, 3*as),
		Relocs: []lir.Reloc{
			{Offset: 0, Sym: reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(arrMap)), Kind: lir.RelocAbsPtr},
			{Offset: as, Sym: reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(strMap)), Kind: lir.RelocAbsPtr},
			{Offset: 2 * as, Sym: reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(compMap)), Kind: lir.RelocAbsPtr},
		},
	})
	if err := cgu.Verify(); err != nil {
		t.Fatalf("rtti cgu.Verify: %v", err)
	}
	out, err := be.CompileCGU(cgu, backend.Options{
		Target:     spec,
		OptLevel:   backend.OptO2,
		EmitObject: true,
	})
	if err != nil {
		t.Fatalf("CompileCGU(rtti): %v", err)
	}
	return out.Object
}

// TestNativeHostExecutionOfRuntimeFixes compiles the actual LLGo runtime overlay
// AND real reflectdata-emitted abi.MapType RTTI descriptors to native machine
// code on the host (macOS/Linux with clang), links them against a C driver, and
// executes end-to-end tests verifying every runtime fix at machine-code level.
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

	rttiObjBytes := buildReflectdataMapTestObject(t, be, spec)

	tmp := t.TempDir()
	rtObj := filepath.Join(tmp, "runtime.o")
	rttiObj := filepath.Join(tmp, "rtti.o")
	if err := os.WriteFile(rtObj, out.Object, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rttiObj, rttiObjBytes, 0o644); err != nil {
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
	cmd := exec.Command(be.ClangPath(), "-O2", cPath, rtObj, rttiObj, "-o", binPath)
	if outBytes, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("clang link failed: %v\n%s", err, outBytes)
	}

	// Main behavioral suite (must exit 0).
	if outBytes, err := exec.Command(binPath, "main").CombinedOutput(); err != nil {
		t.Fatalf("native runtime harness (main) failed: %v\n%s", err, outBytes)
	}

	// Panic/trap subcases (must exit with non-zero status and expected message).
	for _, tc := range []struct {
		mode    string
		wantMsg string
	}{
		{"uncomparable_eq", "comparing uncomparable type"},
		{"makeslice_overflow", "makeslice cap out of range"},
		{"growslice_overflow", "growslice"},
		{"faststr_assign_nonstring", "mapassign_faststr on non-string map"},
		{"faststr_access_nonstring", "mapaccess2_faststr on non-string map"},
		{"faststr_delete_nonstring", "mapdelete_faststr on non-string map"},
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
#include <stddef.h>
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
	void     *gcData;
	int32_t   str;
	int32_t   ptrToThis;
} abiType;

typedef struct {
	int32_t name;
	int32_t typ;
} abiImethod;

typedef struct {
	abiType        base;
	const uint8_t *pkgPath;
	abiImethod    *methodsData;
	intptr_t       methodsLen;
	intptr_t       methodsCap;
} abiInterfaceType;

typedef struct {
	abiType        base;
	const uint8_t *pkgPath;
	void          *fieldsData;
	intptr_t       fieldsLen;
	intptr_t       fieldsCap;
} abiStructType;

typedef struct {
	int32_t  pkgPath;
	uint16_t mcount;
	uint16_t xcount;
	uint32_t moff;
	uint32_t unused;
} abiUncommonType;

typedef struct {
	int32_t name;
	int32_t mtyp;
	int32_t ifn;
	int32_t tfn;
} abiMethod;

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

typedef struct {
	goString label;
	int64_t  id;
} compKey;

extern void *fsmaptestDescs[3] __asm__("__SYM__fsmaptest.mapDescs");

extern void rt_memmove(void *to, void *from, uintptr_t n) __asm__("__SYM__runtime.memmove");
extern uint8_t rt_memequal(void *a, void *b, uintptr_t n) __asm__("__SYM__runtime.memequal");
extern void *rt_assertI2ITab(void *wantInter, uint8_t isEface, void *tab) __asm__("__SYM__runtime.assertI2ITab");
extern uintptr_t rt_itabCacheSlot(abiInterfaceType *inter, abiType *actual) __asm__("__SYM__runtime.itabCacheSlot");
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
extern uintptr_t rt_memhash(void *p, uintptr_t seed, uintptr_t sz) __asm__("__SYM__runtime.memhash");
extern uintptr_t rt_memhash32(void *p, uintptr_t seed) __asm__("__SYM__runtime.memhash32");
extern uintptr_t rt_memhash64(void *p, uintptr_t seed) __asm__("__SYM__runtime.memhash64");
extern uintptr_t rt_strhash(void *a, uintptr_t seed) __asm__("__SYM__runtime.strhash");
extern void *rt_makeslice(void *elemRTTI, intptr_t length, intptr_t cap) __asm__("__SYM__runtime.makeslice");
extern void *rt_growslice(void *oldPtr, intptr_t oldLen, intptr_t oldCap, intptr_t addLen, uintptr_t elemSize, intptr_t *outCap) __asm__("__SYM__runtime.growslice");
extern i32Pair rt_osFcntl(int32_t fd, int32_t cmd, int32_t arg) __asm__("__SYM__runtime.osFcntl");

static void dummy_fn(void) {}

static void die(const char *msg) {
	fprintf(stderr, "FAIL: %s\n", msg);
	exit(1);
}

static void encode_abi_name(uint8_t *dst, const char *s, uint8_t exported) {
	size_t n = strlen(s);
	dst[0] = exported ? 1 : 0;
	dst[1] = (uint8_t)n;
	memcpy(dst + 2, s, n);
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
			if (!rt_memequal(buf, ref, 160) || memcmp(buf, ref, 160) != 0) die("backward memmove mismatch");
			rt_memmove(buf, buf + d, n);
			memmove(ref, ref + d, n);
			if (!rt_memequal(buf, ref, 160) || memcmp(buf, ref, 160) != 0) die("forward memmove mismatch");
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
	if (r2.err != 0 || (r2.r & FD_CLOEXEC) == 0) die("osFcntl F_GETFD missed FD_CLOEXEC");
	i32Pair r3 = rt_osFcntl(fds[0], F_SETFD, 0);
	if (r3.err != 0) die("osFcntl F_SETFD 0 failed");
	i32Pair r4 = rt_osFcntl(fds[0], F_GETFD, 0);
	if (r4.err != 0 || (r4.r & FD_CLOEXEC) != 0) die("osFcntl F_GETFD still had FD_CLOEXEC");
	close(fds[0]);
	close(fds[1]);
}

static void test_iface_itab_and_eq(void) {
	typedef struct { abiType base; uint8_t strBuf[64]; } namedType;
	namedType sigWant = {{.hash = 101, .kind = 19}};
	encode_abi_name(sigWant.strBuf, "func(int)->(string)", 0);
	sigWant.base.str = (int32_t)offsetof(namedType, strBuf);

	namedType sigRecvOk = {{.hash = 202, .kind = 19}};
	encode_abi_name(sigRecvOk.strBuf, "func(N(\"pkg.T\"),int)->(string)", 0);
	sigRecvOk.base.str = (int32_t)offsetof(namedType, strBuf);

	namedType sigWrong = {{.hash = 303, .kind = 19}};
	encode_abi_name(sigWrong.strBuf, "func(N(\"pkg.T\"),int)->(int)", 0);
	sigWrong.base.str = (int32_t)offsetof(namedType, strBuf);

	typedef struct {
		abiInterfaceType inter;
		abiImethod       im[1];
		void            *sigSlot;
		uint8_t          mName[16];
	} interDesc;
	interDesc inter = {0};
	inter.inter.base.kind = 20;
	inter.inter.methodsData = inter.im;
	inter.inter.methodsLen = 1;
	inter.inter.methodsCap = 1;
	inter.sigSlot = &sigWant.base;
	encode_abi_name(inter.mName, "Foo", 1);
	inter.im[0].name = (int32_t)offsetof(interDesc, mName);
	inter.im[0].typ  = (1 << 29) | (int32_t)offsetof(interDesc, sigSlot);

	interDesc interNilSig = inter;
	interNilSig.inter.methodsData = interNilSig.im;
	interNilSig.sigSlot = NULL;

	typedef struct {
		abiStructType   st;
		abiUncommonType ut;
		abiMethod       methods[1];
		void           *sigSlot;
		void           *fnSlot;
		uint8_t         mName[16];
	} concDesc;

	concDesc concreteOk = {0};
	concreteOk.st.base.hash = 777;
	concreteOk.st.base.tflag = (1 << 0); // TFlagUncommon
	concreteOk.st.base.kind = 25;
	concreteOk.ut.mcount = 1;
	concreteOk.ut.xcount = 1;
	concreteOk.ut.moff = (uint32_t)(offsetof(concDesc, methods) - offsetof(concDesc, ut));
	concreteOk.sigSlot = &sigRecvOk.base;
	concreteOk.fnSlot = (void *)&dummy_fn;
	encode_abi_name(concreteOk.mName, "Foo", 1);
	concreteOk.methods[0].name = (int32_t)offsetof(concDesc, mName);
	concreteOk.methods[0].mtyp = (1 << 29) | (int32_t)offsetof(concDesc, sigSlot);
	concreteOk.methods[0].ifn  = (1 << 29) | (int32_t)offsetof(concDesc, fnSlot);
	concreteOk.methods[0].tfn  = (1 << 29) | (int32_t)offsetof(concDesc, fnSlot);

	concDesc concreteSame = concreteOk;
	concreteSame.st.base.hash = 778;
	concreteSame.sigSlot = &sigWant.base;

	concDesc concreteBad = concreteOk;
	concreteBad.st.base.hash = 888;
	concreteBad.sigSlot = &sigWrong.base;

	// Nil signature fail-closed checks: (non-nil, nil), (nil, non-nil), (nil, nil).
	concDesc concreteNilSig = concreteOk;
	concreteNilSig.st.base.hash = 889;
	concreteNilSig.sigSlot = NULL;

	void *tab1 = rt_assertI2ITab(&inter.inter.base, 1, &concreteOk.st.base);
	if (!tab1) die("assertI2ITab failed on matching receiver-prefixed sig");
	if (rt_assertI2ITab(&inter.inter.base, 1, &concreteOk.st.base) != tab1) die("assertI2ITab did not cache itab");
	if (!rt_assertI2ITab(&inter.inter.base, 1, &concreteSame.st.base)) die("assertI2ITab failed on identical sig ptr");
	if (rt_assertI2ITab(&inter.inter.base, 1, &concreteBad.st.base) != NULL) die("assertI2ITab matched mismatched signature");
	if (rt_assertI2ITab(&inter.inter.base, 1, &concreteNilSig.st.base) != NULL) die("methodSigMatches failed open for nil cmSig");
	if (rt_assertI2ITab(&interNilSig.inter.base, 1, &concreteOk.st.base) != NULL) die("methodSigMatches failed open for nil imSig");
	if (rt_assertI2ITab(&interNilSig.inter.base, 1, &concreteNilSig.st.base) != NULL) die("methodSigMatches failed open for both nil sigs");

	// itabCacheSlot distribution across aligned abiInterfaceType / abiType pointers.
	abiInterfaceType inters[16] = {0};
	abiType types[16] = {0};
	uint8_t seenBucket[256] = {0};
	uint8_t seenMod8[8] = {0};
	int nonMult8 = 0;
	for (int i = 0; i < 16; i++) {
		for (int j = 0; j < 16; j++) {
			uintptr_t slot = rt_itabCacheSlot(&inters[i], &types[j]);
			if (slot >= 256) die("itabCacheSlot out of range");
			seenBucket[slot] = 1;
			seenMod8[slot & 7] = 1;
			if ((slot & 7) != 0) nonMult8++;
		}
	}
	int distinctBuckets = 0;
	for (int i = 0; i < 256; i++) distinctBuckets += seenBucket[i];
	int distinctMod8 = 0;
	for (int i = 0; i < 8; i++) distinctMod8 += seenMod8[i];
	if (distinctMod8 != 8 || nonMult8 == 0) die("itabCacheSlot low 3 bits lack entropy");
	if (distinctBuckets < 128) die("itabCacheSlot poor bucket distribution");

	abiType intType = {.size = 8, .tflag = (1 << 3), .kind = 6};
	int64_t x = 42, y = 42, z = 99;
	if (!rt_nilinterequalVal(&intType, &x, &intType, &y)) die("ifaceEq regular memory equal failed");
	if (rt_nilinterequalVal(&intType, &x, &intType, &z)) die("ifaceEq regular memory unequal failed");

	abiType f64Type = {.size = 8, .tflag = 0, .kind = 14};
	double nanVal = NAN;
	if (rt_nilinterequalVal(&f64Type, &nanVal, &f64Type, &nanVal)) die("ifaceEq NaN==NaN must be false");
}

static void test_freestanding_maps_real_reflectdata(void) {
	void *rttiArrMap = fsmaptestDescs[0];
	void *rttiStrMap = fsmaptestDescs[1];
	void *rttiCompMap = fsmaptestDescs[2];

	// 1. Real reflectdata-emitted map[[3]int64][4]int64 (24B array key, 32B array elem).
	void *m = rt_makemap(rttiArrMap, 2, NULL);
	for (int i = 0; i < 20; i++) {
		int64_t k[3] = {i + 1, i * 7 + 3, i ^ 0xA5};
		int64_t v[4] = {i + 100, i * 2, i * 3, i * 5};
		void *slot = rt_mapassign(rttiArrMap, m, k);
		memcpy(slot, v, sizeof(v));
	}
	if (rt_maplen(m) != 20) die("real reflectdata arr maplen != 20");
	for (int i = 0; i < 20; i++) {
		int64_t k[3] = {i + 1, i * 7 + 3, i ^ 0xA5};
		int64_t want[4] = {i + 100, i * 2, i * 3, i * 5};
		ptrBool res = rt_mapaccess2(rttiArrMap, m, k);
		if (!res.ok || memcmp(res.ptr, want, sizeof(want)) != 0) die("real reflectdata 24B/32B lookup mismatch");
	}
	int iterCount = 0;
	fsMapIter it;
	rt_mapiterinit(rttiArrMap, m, &it);
	while (it.key != NULL) {
		if (it.elem == NULL) die("mapiter elem nil");
		iterCount++;
		rt_mapiternext(&it);
	}
	if (iterCount != 20) die("mapiter count != 20");

	// 2. Real reflectdata-emitted map[struct{Label string; ID int64}][2]int64
	// exercises synthesized rtti.eqval.* calling runtime.strequal.
	void *cm = rt_makemap(rttiCompMap, 0, NULL);
	char cbuf1[16], cbuf2[16];
	strcpy(cbuf1, "composite");
	strcpy(cbuf2, "composite");
	compKey ck1 = {{cbuf1, 9}, 77};
	compKey ck2 = {{cbuf2, 9}, 77};
	int64_t cv[2] = {1001, 2002};
	memcpy(rt_mapassign(rttiCompMap, cm, &ck1), cv, sizeof(cv));
	ptrBool cr = rt_mapaccess2(rttiCompMap, cm, &ck2);
	if (!cr.ok || memcmp(cr.ptr, cv, sizeof(cv)) != 0) die("real reflectdata composite struct key lookup failed");

	// 3. Real reflectdata-emitted map[string]int64 used interchangeably with
	// generic mapassign/mapaccess2 AND faststr entrypoints.
	void *sm = rt_makemap(rttiStrMap, 0, NULL);
	char buf1[16], buf2[16];
	strcpy(buf1, "hello-llgo");
	strcpy(buf2, "hello-llgo");
	goString s1 = {buf1, 10};
	goString s2 = {buf2, 10};
	*(int64_t*)rt_mapassign(rttiStrMap, sm, &s1) = 12345;
	ptrBool sr = rt_mapaccess2_faststr(rttiStrMap, sm, s2);
	if (!sr.ok || *(int64_t*)sr.ptr != 12345) die("real reflectdata str map faststr lookup failed");
	*(int64_t*)rt_mapassign_faststr(rttiStrMap, sm, s2) = 67890;
	ptrBool sr2 = rt_mapaccess2(rttiStrMap, sm, &s1);
	if (!sr2.ok || *(int64_t*)sr2.ptr != 67890) die("real reflectdata str map generic lookup after faststr failed");
	rt_mapdelete_faststr(rttiStrMap, sm, s2);
	if (rt_maplen(sm) != 0) die("faststr delete failed");

	// 4. Nil-descriptor empty map: faststr access/delete are safe no-ops and
	// first faststr assign normalizes stride cleanly while count == 0.
	void *nm = rt_makemap(NULL, 0, NULL);
	ptrBool nr0 = rt_mapaccess2_faststr(NULL, nm, s1);
	if (nr0.ok) die("empty nil-desc map faststr access returned ok");
	rt_mapdelete_faststr(NULL, nm, s1);
	*(int64_t*)rt_mapassign_faststr(NULL, nm, s1) = 54321;
	ptrBool nr1 = rt_mapaccess2_faststr(NULL, nm, s2);
	if (!nr1.ok || *(int64_t*)nr1.ptr != 54321) die("normalized nil-desc faststr lookup failed");
}

static void test_wyhash_lengths(void) {
	uint8_t buf[140], copyBuf[140], zeros[140];
	memset(zeros, 0, sizeof(zeros));
	for (int i = 0; i < 140; i++) {
		buf[i] = (uint8_t)(i * 73 + 19);
		copyBuf[i] = buf[i];
	}
	uintptr_t zeroHashes[129];
	for (uintptr_t n = 0; n <= 128; n++) {
		uintptr_t h1 = rt_memhash(buf, 11, n);
		uintptr_t h2 = rt_memhash(copyBuf, 11, n);
		if (h1 != h2) die("memhash not deterministic across identical buffers");
		memmove(copyBuf + 3, buf, n);
		if (rt_memhash(copyBuf + 3, 11, n) != h1) die("memhash not deterministic at unaligned offset");
		memcpy(copyBuf, buf, 140);

		uintptr_t hs1 = rt_memhash(buf, 1001, n);
		uintptr_t hs2 = rt_memhash(buf, 2002, n);
		if (h1 == hs1 && h1 == hs2) die("memhash not seed sensitive");

		zeroHashes[n] = rt_memhash(zeros, 7, n);
		if (n > 0 && zeroHashes[n] == zeroHashes[n - 1]) die("memhash failed length sensitivity");

		for (uintptr_t pos = 0; pos < n; pos++) {
			buf[pos] ^= 0x80;
			uintptr_t hf = rt_memhash(buf, 11, n);
			buf[pos] ^= 0x80;
			if (hf == h1) die("memhash missed single-byte flip");
		}
	}
	if (rt_memhash32(buf, 17) != rt_memhash(buf, 17, 4)) die("memhash32 != memhash(4)");
	if (rt_memhash64(buf, 17) != rt_memhash(buf, 17, 8)) die("memhash64 != memhash(8)");

	goString gs1 = {(const char*)buf, 65};
	goString gs2 = {(const char*)copyBuf, 65};
	goString gsEmpty = {NULL, 0};
	if (rt_strhash(&gs1, 31) != rt_strhash(&gs2, 31)) die("strhash differed on identical strings");
	if (rt_strhash(&gs1, 31) == rt_strhash(&gs1, 32)) die("strhash not seed sensitive");
	if (rt_strhash(&gsEmpty, 31) != rt_strhash(NULL, 31)) die("strhash empty != nil");
}

static void test_slice_growth(void) {
	abiType elemT = {.size = 8};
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
		test_freestanding_maps_real_reflectdata();
		test_wyhash_lengths();
		test_slice_growth();
		return 0;
	}
	if (strcmp(mode, "uncomparable_eq") == 0) {
		struct { abiType base; uint8_t strBuf[16]; } sliceType = {{.size = 24, .kind = 23}};
		encode_abi_name(sliceType.strBuf, "[]int", 0);
		sliceType.base.str = (int32_t)offsetof(typeof(sliceType), strBuf);
		uint8_t dummy[24] = {0};
		(void)rt_nilinterequalVal(&sliceType.base, dummy, &sliceType.base, dummy);
		return 0;
	}
	if (strcmp(mode, "makeslice_overflow") == 0) {
		abiType elemT = {.size = 8};
		(void)rt_makeslice(&elemT, 0, INTPTR_MAX);
		return 0;
	}
	if (strcmp(mode, "growslice_overflow") == 0) {
		intptr_t outCap = 0;
		(void)rt_growslice(NULL, INTPTR_MAX - 1, 4, 10, 8, &outCap);
		return 0;
	}
	if (strcmp(mode, "faststr_assign_nonstring") == 0 ||
		strcmp(mode, "faststr_access_nonstring") == 0 ||
		strcmp(mode, "faststr_delete_nonstring") == 0) {
		void *m = rt_makemap(NULL, 0, NULL);
		int64_t k = 42;
		*(int64_t*)rt_mapassign(NULL, m, &k) = 99;
		goString s = {"abc", 3};
		if (strcmp(mode, "faststr_assign_nonstring") == 0) {
			(void)rt_mapassign_faststr(NULL, m, s);
		} else if (strcmp(mode, "faststr_access_nonstring") == 0) {
			(void)rt_mapaccess2_faststr(NULL, m, s);
		} else {
			rt_mapdelete_faststr(NULL, m, s);
		}
		return 0;
	}
	return 1;
}
`
