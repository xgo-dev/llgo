package cgo

import (
	"context"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestUnexportedExportFuncPtrAndUintptrTypedef(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	filesSrc := map[string]string{
		"a.go": `package cbpkg

/*
#include <stdint.h>

typedef int (*callback_t)(int, uintptr_t);

int callbackTrampoline(int x, uintptr_t ud);

static int invoke_cb(callback_t cb, int x, uintptr_t ud) {
	return cb(x, ud);
}

static int invoke_direct(int (*fn)(int, uintptr_t), int x, uintptr_t ud) {
	return fn(x, ud);
}
*/
import "C"
import "unsafe"

func CallViaFuncPtr(x C.int, ud uintptr) C.int {
	fnPtr := (*[0]byte)(C.callbackTrampoline)
	a := C.invoke_cb(fnPtr, x, C.uintptr_t(ud))
	b := C.invoke_direct(C.callback_t(unsafe.Pointer(C.callbackTrampoline)), x, C.uintptr_t(ud))
	return a + b
}
`,
		"b.go": `package cbpkg

import "C"

//export callbackTrampoline
func callbackTrampoline(x C.int, ud C.uintptr_t) C.int {
	return x + C.int(ud)
}
`,
	}

	fset, files, sources := parsePackageForTest(t, spec, filesSrc)
	res, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/cbpkg",
		Target:  spec,
		Fset:    fset,
		Sources: sources,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	assertNoErrors(t, res.Diagnostics)

	if res.ExportHeader == nil {
		t.Fatal("expected _cgo_export.h for unexported //export function")
	}
	hdr := string(res.ExportHeader.Content)
	if !strings.Contains(hdr, "extern int callbackTrampoline(") {
		t.Fatalf("_cgo_export.h missing callbackTrampoline prototype:\n%s", hdr)
	}

	// Because a.go has non-trivial C code and forward-declares callbackTrampoline,
	// companion C source must omit #include "_cgo_export.h" to avoid conflicting
	// prototype redeclarations (standard cmd/cgo behavior used by go-sqlite3).
	if res.CompanionCSource == nil {
		t.Fatal("expected CompanionCSource for non-trivial C preamble")
	}
	if strings.Contains(string(res.CompanionCSource.Content), `#include "_cgo_export.h"`) {
		t.Fatalf("companion C source unexpectedly included _cgo_export.h despite preamble forward decl:\n%s", res.CompanionCSource.Content)
	}

	var allGo strings.Builder
	for _, rf := range res.RewrittenFiles {
		allGo.Write(rf.Content)
		allGo.WriteByte('\n')
		assertValidGoAndDirectives(t, spec, rf)
	}
	if res.GeneratedGoFile == nil {
		t.Fatal("expected GeneratedGoFile")
	}
	assertValidGoAndDirectives(t, spec, *res.GeneratedGoFile)
	synGo := string(res.GeneratedGoFile.Content)
	got := allGo.String()
	for _, want := range []string{
		"_Cfpvar_fp_callbackTrampoline",
		"uintptr(ud)",
		"func callbackTrampoline(x int32, ud uintptr) int32",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("rewritten Go missing %q:\n%s", want, got)
		}
	}
	for _, want := range []string{
		"type _Ctype_callback_t = *[0]byte",
		"_Cfpvar_fp_callbackTrampoline =",
	} {
		if !strings.Contains(synGo, want) {
			t.Fatalf("synthetic Go missing %q:\n%s", want, synGo)
		}
	}
}

func TestTypedefGidTPreservesHeaderSignedness(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	src := `package gidpkg

/*
typedef unsigned int gid_t;
static int take_gid(gid_t g) { return (int)g; }
*/
import "C"

func CallGid(g C.gid_t) C.int {
	return C.take_gid(g)
}
`
	fset, files, sources := parsePackageForTest(t, spec, map[string]string{"g.go": src})
	res, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/gidpkg",
		Target:  spec,
		Fset:    fset,
		Sources: sources,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	assertNoErrors(t, res.Diagnostics)
	if res.GeneratedGoFile == nil {
		t.Fatal("expected GeneratedGoFile")
	}
	synGo := string(res.GeneratedGoFile.Content)
	if !strings.Contains(synGo, "type _Ctype_gid_t = uint32") || !strings.Contains(synGo, "_Cfunc_take_gid(g uint32)") {
		t.Fatalf("expected gid_t to resolve to uint32 from typedef, got:\n%s", synGo)
	}
}
