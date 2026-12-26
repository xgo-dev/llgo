package overlay_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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
	// Pass --gc-sections on Linux so GNU ld discards unreachable runtime sections
	// before emitting PLT entries (avoiding zeroed R_*_NONE PLT reloc type 0x00).
	linkFlags := []string{"-Wl,--gc-sections", "-Wl,--unresolved-symbols=ignore-all"}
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
	if out, err := exec.Command(binPath, "main").CombinedOutput(); err != nil {
		t.Fatalf("non-freestanding reflect harness (main) failed: %v\n%s", err, out)
	}
	for _, tc := range []struct {
		mode    string
		wantMsg string
	}{
		{"panic_slice", "hash of unhashable type slice"},
		{"panic_map", "hash of unhashable type map"},
		{"panic_func", "hash of unhashable type func"},
		{"panic_struct_slice", "hash of unhashable type slice"},
	} {
		out, err := exec.Command(binPath, tc.mode).CombinedOutput()
		if err == nil {
			t.Fatalf("reflect harness mode %s unexpectedly exited 0; output: %s", tc.mode, out)
		}
		if !strings.Contains(string(out), tc.wantMsg) {
			t.Fatalf("reflect harness mode %s stderr = %q, want substring %q", tc.mode, string(out), tc.wantMsg)
		}
	}
}

const nonFreestandingReflectHarnessC = `
#include <stddef.h>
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
	void     *equal;
	void     *gcData;
	int32_t   str;
	int32_t   ptrToThis;
} abiType;

typedef struct {
	abiType   base;
	abiType  *elem;
	abiType  *slice;
	uintptr_t len;
} abiArrayType;

typedef struct {
	const uint8_t *bytes;
} abiName;

typedef struct {
	abiName   name;
	abiType  *typ;
	uintptr_t offset;
} abiStructField;

typedef struct {
	abiType         base;
	abiName         pkgPath;
	abiStructField *fieldsPtr;
	intptr_t        fieldsLen;
	intptr_t        fieldsCap;
} abiStructType;

typedef struct {
	int32_t name;
	int32_t typ;
} abiImethod;

typedef struct {
	abiType     base;
	abiName     pkgPath;
	abiImethod *methodsPtr;
	intptr_t    methodsLen;
	intptr_t    methodsCap;
} abiInterfaceType;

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
	abiInterfaceType *inter;
	abiType          *typ;
	uint32_t          hash;
	void             *fun[1];
} abiITab;

typedef struct {
	const char *ptr;
	intptr_t len;
} goString;

typedef struct {
	void *tab;
	void *data;
} goIface;

extern int32_t rt_addReflectOff(void *ptr) __asm__("__SYM__runtime.rtReflectAddOff");
extern void *rt_resolveReflectOff(void *base, int32_t off) __asm__("__SYM__runtime.rtReflectResolveOff");
extern uintptr_t rt_reflectTypehash(abiType *t, void *p, uintptr_t h) __asm__("__SYM__reflect.typehash");
extern void rt_reflectIfaceE2I(abiType *t, goIface src, goIface *dst) __asm__("__SYM__reflect.ifaceE2I");
extern void rt_reflectliteIfaceE2I(abiType *t, goIface src, goIface *dst) __asm__("__SYM__internal/reflectlite.ifaceE2I");
extern uintptr_t rt_wyHash(void *p, uintptr_t n, uintptr_t seed) __asm__("__SYM__runtime.wyHash");
extern uintptr_t rt_wyHash32(void *p, uintptr_t seed) __asm__("__SYM__runtime.wyHash32");
extern uintptr_t rt_wyHash64(void *p, uintptr_t seed) __asm__("__SYM__runtime.wyHash64");

// Minimal bridges for GOROOT internal/runtime/maps symbols referenced by
// compat_map_go127.go when linking runtime_nonfs.o standalone without maps.o.
void stub_maps_AlgInit(void) __asm__("__SYM__internal/runtime/maps.AlgInit");
void stub_maps_AlgInit(void) {}
uintptr_t stub_maps_MemHash(void *p, uintptr_t h, uintptr_t s) __asm__("__SYM__internal/runtime/maps.MemHash");
uintptr_t stub_maps_MemHash(void *p, uintptr_t h, uintptr_t s) { return rt_wyHash(p, s, h); }
uintptr_t stub_maps_MemHash32(uint32_t k, uintptr_t h) __asm__("__SYM__internal/runtime/maps.MemHash32");
uintptr_t stub_maps_MemHash32(uint32_t k, uintptr_t h) { return rt_wyHash32(&k, h); }
uintptr_t stub_maps_MemHash64(uint64_t k, uintptr_t h) __asm__("__SYM__internal/runtime/maps.MemHash64");
uintptr_t stub_maps_MemHash64(uint64_t k, uintptr_t h) { return rt_wyHash64(&k, h); }
uintptr_t stub_maps_StrHash(goString s, uintptr_t h) __asm__("__SYM__internal/runtime/maps.StrHash");
uintptr_t stub_maps_StrHash(goString s, uintptr_t h) { return rt_wyHash((void*)s.ptr, (uintptr_t)s.len, h); }

static void dummy_impl_fn(void) {}

static void die(const char *msg) {
	fprintf(stderr, "FAIL: %s\n", msg);
	exit(1);
}

static void run_main_checks(void) {
	uint8_t baseBuf[128] = {0};
	int dummyTarget = 777;

	int32_t dynOff = rt_addReflectOff(&dummyTarget);
	if ((dynOff & (1 << 30)) == 0) die("rtReflectAddOff missing 1<<30 dynamic tag");
	if (rt_resolveReflectOff(baseBuf, dynOff) != &dummyTarget) die("rtReflectResolveOff dynamic lookup mismatch");
	*(void **)(baseBuf + 64) = &dummyTarget;
	if (rt_resolveReflectOff(baseBuf, (1 << 29) | 64) != &dummyTarget) die("rtReflectResolveOff indirect slot mismatch");
	if (rt_resolveReflectOff(baseBuf, 1) != baseBuf + 1) die("small positive static offset 1 collided with dynamic ID");
	if (rt_resolveReflectOff(baseBuf, 16) != baseBuf + 16) die("small positive static offset 16 mismatch");
	if (rt_resolveReflectOff(baseBuf + 32, -16) != baseBuf + 16) die("negative static offset -16 mismatch");
	if (rt_resolveReflectOff(baseBuf, 0) != NULL) die("zero offset must resolve to NULL");

	if (rt_reflectTypehash(NULL, NULL, 99) != 99) die("reflect.typehash(nil) != seed");

	abiType f64T = {.size = 8, .hash = 0x1234, .tflag = 0, .kind = 14};
	double pz = +0.0, nz = -0.0;
	if (rt_reflectTypehash(&f64T, &pz, 7) != rt_reflectTypehash(&f64T, &nz, 7)) {
		die("reflect.typehash float64 +0/-0 mismatch");
	}

	// Regular-memory scalar type.
	abiType i64T = {.size = 8, .hash = 0x2222, .tflag = (1 << 3), .kind = 6};
	int64_t n1 = 100, n2 = 100, n3 = 101;
	if (rt_reflectTypehash(&i64T, &n1, 13) != rt_reflectTypehash(&i64T, &n2, 13)) {
		die("reflect.typehash int64 equal values mismatch");
	}
	if (rt_reflectTypehash(&i64T, &n1, 13) == rt_reflectTypehash(&i64T, &n3, 13)) {
		die("reflect.typehash int64 distinct values collided");
	}

	// Non-regular struct { S string; _ int64; N int64 }: equal structs with distinct
	// string backing pointers and distinct blank field contents MUST hash identically.
	abiType strT = {.size = sizeof(goString), .hash = 0x3333, .tflag = 0, .kind = 24};
	const uint8_t nameS[3] = {1, 1, 'S'};
	const uint8_t nameBlank[3] = {0, 1, '_'};
	const uint8_t nameN[3] = {1, 1, 'N'};
	typedef struct { goString s; int64_t blank; int64_t n; } testStruct;
	abiStructField fields[3] = {
		{{nameS}, &strT, 0},
		{{nameBlank}, &i64T, sizeof(goString)},
		{{nameN}, &i64T, sizeof(goString) + 8},
	};
	abiStructType structT = {
		.base = {.size = sizeof(testStruct), .hash = 0x55aa, .tflag = 0, .kind = 25},
		.fieldsPtr = fields,
		.fieldsLen = 3,
		.fieldsCap = 3,
	};
	char sa[16], sb[16], sc[16];
	strcpy(sa, "alpha-beta");
	strcpy(sb, "alpha-beta");
	strcpy(sc, "alpha-diff");
	testStruct v1 = {{sa, 10}, 11111, 42};
	testStruct v2 = {{sb, 10}, 99999, 42};
	testStruct v3 = {{sc, 10}, 11111, 42};
	testStruct v4 = {{sa, 10}, 11111, 43};
	if (rt_reflectTypehash(&structT.base, &v1, 42) != rt_reflectTypehash(&structT.base, &v2, 42)) {
		die("reflect.typehash struct with string + blank field differed across distinct backing buffers");
	}
	if (rt_reflectTypehash(&structT.base, &v1, 42) == rt_reflectTypehash(&structT.base, &v3, 42)) {
		die("reflect.typehash struct failed to distinguish string field content");
	}
	if (rt_reflectTypehash(&structT.base, &v1, 42) == rt_reflectTypehash(&structT.base, &v4, 42)) {
		die("reflect.typehash struct failed to distinguish int64 field");
	}

	// Array [2]string: identical content across distinct backing buffers must match.
	abiArrayType arrT = {
		.base = {.size = 2 * sizeof(goString), .hash = 0x7777, .tflag = 0, .kind = 17},
		.elem = &strT,
		.len = 2,
	};
	goString a1[2] = {{sa, 10}, {sc, 10}};
	goString a2[2] = {{sb, 10}, {sc, 10}};
	goString a3[2] = {{sa, 10}, {sa, 10}};
	if (rt_reflectTypehash(&arrT.base, a1, 55) != rt_reflectTypehash(&arrT.base, a2, 55)) {
		die("reflect.typehash [2]string differed across distinct backing buffers");
	}
	if (rt_reflectTypehash(&arrT.base, a1, 55) == rt_reflectTypehash(&arrT.base, a3, 55)) {
		die("reflect.typehash [2]string failed to distinguish differing element");
	}

	// Empty interface (any) and non-empty interface holding string across distinct backing buffers.
	abiInterfaceType efaceT = {
		.base = {.size = sizeof(goIface), .hash = 0x8888, .tflag = 0, .kind = 20},
		.methodsPtr = NULL,
		.methodsLen = 0,
		.methodsCap = 0,
	};
	abiType abiStrT = {.size = sizeof(goString), .hash = 0x9999, .kind = 24};
	goString s1 = {sa, 10}, s2 = {sb, 10}, s3 = {sc, 10};
	goIface ef1 = {&abiStrT, &s1};
	goIface ef2 = {&abiStrT, &s2};
	goIface ef3 = {&abiStrT, &s3};
	goIface efNil = {NULL, NULL};
	if (rt_reflectTypehash(&efaceT.base, &efNil, 77) != 77) {
		die("reflect.typehash nil any != seed");
	}
	if (rt_reflectTypehash(&efaceT.base, &ef1, 77) != rt_reflectTypehash(&efaceT.base, &ef2, 77)) {
		die("reflect.typehash any(string) differed across distinct backing buffers");
	}
	if (rt_reflectTypehash(&efaceT.base, &ef1, 77) == rt_reflectTypehash(&efaceT.base, &ef3, 77)) {
		die("reflect.typehash any(string) failed to distinguish string contents");
	}

	abiImethod dummyMethod[1] = {{0, 0}};
	abiInterfaceType ifaceT = {
		.base = {.size = sizeof(goIface), .hash = 0xaaaa, .tflag = 0, .kind = 20},
		.methodsPtr = dummyMethod,
		.methodsLen = 1,
		.methodsCap = 1,
	};
	abiITab tab = {.inter = &ifaceT, .typ = &abiStrT, .hash = 0x9999};
	goIface if1 = {&tab, &s1};
	goIface if2 = {&tab, &s2};
	if (rt_reflectTypehash(&ifaceT.base, &if1, 88) != rt_reflectTypehash(&ifaceT.base, &if2, 88)) {
		die("reflect.typehash non-empty iface(string) differed across distinct backing buffers");
	}

	// Verify reflect.ifaceE2I & internal/reflectlite.ifaceE2I construct a real
	// *abi.ITab (not blindly copying eface's *abi.Type into dst's itab slot!).
	struct {
		abiType base;
		uint8_t nameBytes[16];
	} sigDesc = {
		.base = {.hash = 0x999, .kind = 19},
		.nameBytes = {0x00, 9, 'f','u','n','c','(',')','-','>','(',')'},
	};
	sigDesc.base.str = (int32_t)offsetof(typeof(sigDesc), nameBytes);

	struct {
		abiInterfaceType inter;
		abiImethod       im[1];
		void            *sigSlot;
		uint8_t          mName[8];
	} interDesc = {0};
	interDesc.inter.base.kind = 20;
	interDesc.inter.methodsPtr = interDesc.im;
	interDesc.inter.methodsLen = 1;
	interDesc.inter.methodsCap = 1;
	interDesc.sigSlot = &sigDesc.base;
	interDesc.mName[0] = 0x01;
	interDesc.mName[1] = 3;
	interDesc.mName[2] = 'R'; interDesc.mName[3] = 'u'; interDesc.mName[4] = 'n';
	interDesc.im[0].name = (int32_t)offsetof(typeof(interDesc), mName);
	interDesc.im[0].typ  = (1 << 29) | (int32_t)offsetof(typeof(interDesc), sigSlot);

	struct {
		abiStructType   st;
		abiUncommonType ut;
		abiMethod       methods[1];
		void           *sigSlot;
		void           *fnSlot;
		uint8_t         mName[8];
	} concDesc = {0};
	concDesc.st.base.hash = 0x777;
	concDesc.st.base.tflag = (1 << 0);
	concDesc.st.base.kind = 25;
	concDesc.ut.mcount = 1;
	concDesc.ut.xcount = 1;
	concDesc.ut.moff = (uint32_t)(offsetof(typeof(concDesc), methods) - offsetof(typeof(concDesc), ut));
	concDesc.sigSlot = &sigDesc.base;
	concDesc.fnSlot = (void *)&dummy_impl_fn;
	concDesc.mName[0] = 0x01;
	concDesc.mName[1] = 3;
	concDesc.mName[2] = 'R'; concDesc.mName[3] = 'u'; concDesc.mName[4] = 'n';
	concDesc.methods[0].name = (int32_t)offsetof(typeof(concDesc), mName);
	concDesc.methods[0].mtyp = (1 << 29) | (int32_t)offsetof(typeof(concDesc), sigSlot);
	concDesc.methods[0].ifn  = (1 << 29) | (int32_t)offsetof(typeof(concDesc), fnSlot);
	concDesc.methods[0].tfn  = (1 << 29) | (int32_t)offsetof(typeof(concDesc), fnSlot);

	int payload = 1234;
	goIface src = {.tab = &concDesc.st.base, .data = &payload};
	goIface dst1 = {0}, dst2 = {0};
	rt_reflectIfaceE2I(&interDesc.inter.base, src, &dst1);
	rt_reflectliteIfaceE2I(&interDesc.inter.base, src, &dst2);
	if (dst1.tab == NULL || dst1.tab == &concDesc.st.base) die("reflect.ifaceE2I did not build real itab");
	if (dst1.tab != dst2.tab) die("reflect vs reflectlite ifaceE2I did not reuse cached itab");
	abiITab *it = (abiITab *)dst1.tab;
	if (it->inter != &interDesc.inter || it->typ != &concDesc.st.base || it->fun[0] != (void *)&dummy_impl_fn || dst1.data != &payload) {
		die("reflect.ifaceE2I constructed corrupt itab");
	}
}

int main(int argc, char **argv) {
	const char *mode = argc > 1 ? argv[1] : "main";
	if (strcmp(mode, "main") == 0) {
		run_main_checks();
		return 0;
	}
	uint8_t dummy[32] = {0};
	if (strcmp(mode, "panic_slice") == 0) {
		abiType sliceT = {.size = 24, .kind = 23};
		(void)rt_reflectTypehash(&sliceT, dummy, 1);
		return 0;
	}
	if (strcmp(mode, "panic_map") == 0) {
		abiType mapT = {.size = 8, .kind = 21};
		(void)rt_reflectTypehash(&mapT, dummy, 1);
		return 0;
	}
	if (strcmp(mode, "panic_func") == 0) {
		abiType funcT = {.size = 8, .kind = 19};
		(void)rt_reflectTypehash(&funcT, dummy, 1);
		return 0;
	}
	if (strcmp(mode, "panic_struct_slice") == 0) {
		abiType sliceT = {.size = 24, .kind = 23};
		const uint8_t nameF[3] = {1, 1, 'X'};
		abiStructField fields[1] = {{{nameF}, &sliceT, 0}};
		abiStructType st = {
			.base = {.size = 24, .kind = 25},
			.fieldsPtr = fields,
			.fieldsLen = 1,
			.fieldsCap = 1,
		};
		(void)rt_reflectTypehash(&st.base, dummy, 1);
		return 0;
	}
	return 1;
}
`
