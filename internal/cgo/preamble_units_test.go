package cgo

import (
	"context"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/target"
)

func parseCgoTestFiles(t *testing.T, spec *target.Spec, srcs map[string]string) (*token.FileSet, []*parser.ParsedFile, map[string][]byte) {
	t.Helper()
	fset := token.NewFileSet()
	raw := make(map[string][]byte, len(srcs))
	var files []*parser.ParsedFile
	for name, content := range srcs {
		raw[name] = []byte(content)
		pf, err := parser.ParseFile(fset, name, raw[name], spec.GOOS, spec.GOARCH, directive.ScopeUser)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files = append(files, pf)
	}
	return fset, files, raw
}

func TestMultiFilePreamble_StaticFunctionIsolation(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve target: %v", err)
	}
	srcs := map[string]string{
		"a.go": `package multi

/*
#cgo CFLAGS: -DFLAG_A=10
static int helper(int x) { return x + 1; }
static int only_a(int x) { return x + 2; }
*/
import "C"

func CallA(x int) int { return int(C.helper(C.int(x))) + int(C.only_a(C.int(x))) }
`,
		"b.go": `package multi

/*
#cgo CFLAGS: -DFLAG_B=20
static int helper(int x) { return x * 10; }
*/
import "C"

func CallB(x int) int { return int(C.helper(C.int(x))) }
`,
	}

	fset, files, raw := parseCgoTestFiles(t, spec, srcs)
	res, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/multi",
		PkgName: "multi",
		Target:  spec,
		Fset:    fset,
		Sources: raw,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	for _, d := range res.Diagnostics {
		if d.IsError() {
			t.Fatalf("unexpected diagnostic: %s", d.Error())
		}
	}
	if len(res.CompanionCSources) != 2 {
		t.Fatalf("got %d companion C units, want 2", len(res.CompanionCSources))
	}

	unit0 := string(res.CompanionCSources[0].Content)
	unit1 := string(res.CompanionCSources[1].Content)
	if !strings.Contains(unit0, "_llgo_cgo_static_u0_helper") || !strings.Contains(unit0, "_llgo_cgo_static_only_a") {
		t.Fatalf("unit0 missing expected wrappers:\n%s", unit0)
	}
	if strings.Contains(unit0, "x * 10") {
		t.Fatalf("unit0 leaked b.go preamble:\n%s", unit0)
	}
	if !strings.Contains(unit1, "_llgo_cgo_static_u1_helper") {
		t.Fatalf("unit1 missing expected wrapper:\n%s", unit1)
	}
	if strings.Contains(unit1, "only_a") {
		t.Fatalf("unit1 leaked a.go preamble:\n%s", unit1)
	}

	gotypes := string(res.GeneratedGoFile.Content)
	for _, want := range []string{
		"//llgo:link _Cfunc_u0_helper C._llgo_cgo_static_u0_helper",
		"//llgo:link _Cfunc_u1_helper C._llgo_cgo_static_u1_helper",
		"//llgo:link _Cfunc_only_a C._llgo_cgo_static_only_a",
	} {
		if !strings.Contains(gotypes, want) {
			t.Fatalf("generated gotypes missing %q:\n%s", want, gotypes)
		}
	}

	rewritten := make(map[string]string, len(res.RewrittenFiles))
	for _, rf := range res.RewrittenFiles {
		rewritten[rf.Filename] = string(rf.Content)
	}
	if !strings.Contains(rewritten["a.go"], "_Cfunc_u0_helper") || !strings.Contains(rewritten["a.go"], "_Cfunc_only_a") {
		t.Fatalf("rewritten a.go mismatch:\n%s", rewritten["a.go"])
	}
	if !strings.Contains(rewritten["b.go"], "_Cfunc_u1_helper") {
		t.Fatalf("rewritten b.go mismatch:\n%s", rewritten["b.go"])
	}
}

func TestMultiFilePreamble_StaticVsExternSeparation(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve target: %v", err)
	}
	srcs := map[string]string{
		"a.go": `package mix

/*
static int work(int x) { return x + 100; }
*/
import "C"

func LocalWork(x int) int { return int(C.work(C.int(x))) }
`,
		"b.go": `package mix

/*
extern int work(int x);
*/
import "C"

func ExternWork(x int) int { return int(C.work(C.int(x))) }
`,
	}

	fset, files, raw := parseCgoTestFiles(t, spec, srcs)
	res, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/mix",
		PkgName: "mix",
		Target:  spec,
		Fset:    fset,
		Sources: raw,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	for _, d := range res.Diagnostics {
		if d.IsError() {
			t.Fatalf("unexpected diagnostic: %s", d.Error())
		}
	}
	gotypes := string(res.GeneratedGoFile.Content)
	if !strings.Contains(gotypes, "//llgo:link _Cfunc_u0_work C._llgo_cgo_static_u0_work") {
		t.Fatalf("missing scoped static binding:\n%s", gotypes)
	}
	if !strings.Contains(gotypes, "//llgo:link _Cfunc_work C.work") {
		t.Fatalf("missing extern binding:\n%s", gotypes)
	}
	if len(res.CompanionCSources) != 1 {
		t.Fatalf("expected 1 companion C unit (only a.go has code), got %d", len(res.CompanionCSources))
	}
}

func TestMultiFilePreamble_RejectsCrossFileStaticRef(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve target: %v", err)
	}

	cases := []struct {
		name string
		bSrc string
	}{
		{
			name: "other_file_with_preamble",
			bSrc: `package cross

/*
static int other(int x) { return x * 2; }
*/
import "C"

func CallFromB(x int) int { return int(C.helper(C.int(x))) + int(C.other(C.int(x))) }
`,
		},
		{
			name: "other_file_without_preamble",
			bSrc: `package cross

import "C"

func CallFromB(x int) int { return int(C.helper(C.int(x))) }
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srcs := map[string]string{
				"a.go": `package cross

/*
static int helper(int x) { return x + 1; }
*/
import "C"

func CallFromA(x int) int { return int(C.helper(C.int(x))) }
`,
				"b.go": tc.bSrc,
			}

			fset, files, raw := parseCgoTestFiles(t, spec, srcs)
			res, err := Process(context.Background(), files, Options{
				PkgPath: "example.com/cross",
				PkgName: "cross",
				Target:  spec,
				Fset:    fset,
				Sources: raw,
			})
			if err != nil {
				t.Fatalf("Process failed: %v", err)
			}

			foundDiag := false
			for _, d := range res.Diagnostics {
				if d.Code == "LLGO0155" && d.IsError() &&
					strings.Contains(d.Message, "C.helper") &&
					d.Span.File == "b.go" {
					foundDiag = true
				}
			}
			if !foundDiag {
				t.Fatalf("expected LLGO0155 error for C.helper in b.go, got diagnostics: %+v", res.Diagnostics)
			}

			if res.GeneratedGoFile != nil {
				gotypes := string(res.GeneratedGoFile.Content)
				if strings.Contains(gotypes, "C._llgo_cgo_static_helper") {
					t.Fatalf("generated gotypes leaked dangling unscoped static wrapper:\n%s", gotypes)
				}
			}
			if _, leaked := res.Analysis.Funcs["helper"]; leaked {
				t.Fatalf("unexpected unscoped helper entry in Analysis.Funcs: %+v", res.Analysis.Funcs)
			}
		})
	}
}

func compileCUnitsWithClang(t *testing.T, extraHeaders map[string]string, exportHeader []byte, units []GeneratedFile, extraC map[string]string) {
	t.Helper()
	clang, err := exec.LookPath("clang")
	if err != nil {
		return
	}
	dir := t.TempDir()
	for name, body := range extraHeaders {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write header %s: %v", name, err)
		}
	}
	if len(exportHeader) > 0 {
		if err := os.WriteFile(filepath.Join(dir, "_cgo_export.h"), exportHeader, 0o644); err != nil {
			t.Fatalf("write _cgo_export.h: %v", err)
		}
	}
	checkFile := func(name string, content []byte) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, content, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		cmd := exec.Command(clang, "-std=gnu99", "-fsyntax-only", "-Werror", "-I", dir, p)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("clang rejected %s: %v\n%s\n--- %s ---\n%s\n--- _cgo_export.h ---\n%s",
				name, err, out, name, content, exportHeader)
		}
	}
	for _, u := range units {
		checkFile(u.Filename, u.Content)
	}
	for name, body := range extraC {
		checkFile(name, []byte(body))
	}
}

func TestMultiFilePreamble_ExportHeaderTypedefsAndIsolation(t *testing.T) {
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatalf("resolve target: %v", err)
	}

	t.Run("TypedefInExportingFile_UnrelatedAndCallerUnits", func(t *testing.T) {
		srcs := map[string]string{
			"a.go": `package multicb

/*
typedef struct my_ctx my_ctx;
*/
import "C"

//export cb
func cb(c *C.my_ctx) {
	_ = c
}
`,
			"b.go": `package multicb

/*
static int unrelated_helper(int x) { return x + 1; }
*/
import "C"

func UseB(x int) int { return int(C.unrelated_helper(C.int(x))) }
`,
			"c.go": `package multicb

/*
static void invoke_cb(my_ctx *p) {
	cb(p);
}
*/
import "C"

func UseC(p *C.my_ctx) { C.invoke_cb(p) }
`,
			"d.go": `package multicb

/*
typedef struct my_ctx my_ctx;
void cb(my_ctx *p);
static void invoke_cb_declared(my_ctx *p) {
	cb(p);
}
*/
import "C"

func UseD(p *C.my_ctx) { C.invoke_cb_declared(p) }
`,
		}

		fset, files, raw := parseCgoTestFiles(t, spec, srcs)
		res, err := Process(context.Background(), files, Options{
			PkgPath: "example.com/multicb",
			PkgName: "multicb",
			Target:  spec,
			Fset:    fset,
			Sources: raw,
		})
		if err != nil {
			t.Fatalf("Process failed: %v", err)
		}
		for _, d := range res.Diagnostics {
			if d.IsError() {
				t.Fatalf("unexpected diagnostic: %s", d.Error())
			}
		}
		if res.ExportHeader == nil {
			t.Fatal("expected _cgo_export.h")
		}
		hdr := string(res.ExportHeader.Content)
		for _, want := range []string{"typedef struct my_ctx my_ctx;", "extern void cb(my_ctx* c);"} {
			if !strings.Contains(hdr, want) {
				t.Fatalf("_cgo_export.h missing %q:\n%s", want, hdr)
			}
		}
		if len(res.CompanionCSources) != 3 {
			t.Fatalf("got %d companion C units, want 3 (b.go, c.go, d.go)", len(res.CompanionCSources))
		}
		unitB := string(res.CompanionCSources[0].Content)
		unitC := string(res.CompanionCSources[1].Content)
		unitD := string(res.CompanionCSources[2].Content)
		if strings.Contains(unitB, `#include "_cgo_export.h"`) {
			t.Fatalf("unrelated unit b.go should not include _cgo_export.h:\n%s", unitB)
		}
		if !strings.Contains(unitC, `#include "_cgo_export.h"`) {
			t.Fatalf("caller unit c.go should include _cgo_export.h:\n%s", unitC)
		}
		if strings.Contains(unitD, `#include "_cgo_export.h"`) {
			t.Fatalf("forward-declaring unit d.go should not include _cgo_export.h:\n%s", unitD)
		}

		compileCUnitsWithClang(t, nil, res.ExportHeader.Content, res.CompanionCSources, map[string]string{
			"ext.c": "#include \"_cgo_export.h\"\nvoid ext_call(my_ctx *p) { cb(p); }\n",
		})
	})

	t.Run("GuardedIncludeInExportingFile_SQLitePattern", func(t *testing.T) {
		hdrDir := t.TempDir()
		bindingHdr := "#ifndef LOCAL_SQLITE_H\n#define LOCAL_SQLITE_H\ntypedef struct sqlite3_context sqlite3_context;\ntypedef struct sqlite3_value sqlite3_value;\n#endif\n"
		if err := os.WriteFile(filepath.Join(hdrDir, "local_sqlite.h"), []byte(bindingHdr), 0o644); err != nil {
			t.Fatalf("write local_sqlite.h: %v", err)
		}

		srcs := map[string]string{
			"callback.go": `package sqlitepat

/*
#ifndef USE_EXT_SQLITE
#include "local_sqlite.h"
#else
#include <nonexistent_ext_sqlite.h>
#endif
void _res_text(sqlite3_context* ctx, const char* s);
*/
import "C"

//export callbackTrampoline
func callbackTrampoline(ctx *C.sqlite3_context, argc int, argv **C.sqlite3_value) {
	_, _, _ = ctx, argc, argv
}
`,
			"context.go": `package sqlitepat

/*
#ifndef USE_EXT_SQLITE
#include "local_sqlite.h"
#else
#include <nonexistent_ext_sqlite.h>
#endif
static inline void my_result(sqlite3_context *ctx) { (void)ctx; }
*/
import "C"

func SetResult(ctx *C.sqlite3_context) { C.my_result(ctx) }
`,
			"driver.go": `package sqlitepat

/*
#ifndef USE_EXT_SQLITE
#include "local_sqlite.h"
#else
#include <nonexistent_ext_sqlite.h>
#endif
void _res_text(sqlite3_context* ctx, const char* s) { (void)ctx; (void)s; }
void callbackTrampoline(sqlite3_context*, int, sqlite3_value**);
static int noop_helper(void) { return 0; }
*/
import "C"

func Noop() int { return int(C.noop_helper()) }
`,
		}

		probe := &mockHeaderProbe{
			fn: func(req HeaderProbeRequest) (*HeaderProbeResult, error) {
				return &HeaderProbeResult{
					PreprocessedSource: "typedef struct sqlite3_context sqlite3_context;\ntypedef struct sqlite3_value sqlite3_value;\n",
				}, nil
			},
		}
		fset, files, raw := parseCgoTestFiles(t, spec, srcs)
		res, err := Process(context.Background(), files, Options{
			PkgPath:     "example.com/sqlitepat",
			PkgName:     "sqlitepat",
			Target:      spec,
			Fset:        fset,
			Sources:     raw,
			HeaderProbe: probe,
		})
		if err != nil {
			t.Fatalf("Process failed: %v", err)
		}
		for _, d := range res.Diagnostics {
			if d.IsError() {
				t.Fatalf("unexpected diagnostic: %s", d.Error())
			}
		}
		if res.ExportHeader == nil {
			t.Fatal("expected _cgo_export.h")
		}
		hdr := string(res.ExportHeader.Content)
		if !strings.Contains(hdr, "#ifndef USE_EXT_SQLITE") || !strings.Contains(hdr, `#include "local_sqlite.h"`) {
			t.Fatalf("_cgo_export.h missing guarded include block from callback.go:\n%s", hdr)
		}
		if len(res.CompanionCSources) != 2 {
			t.Fatalf("got %d companion C units, want 2 (context.go, driver.go)", len(res.CompanionCSources))
		}
		for _, u := range res.CompanionCSources {
			if strings.Contains(string(u.Content), `#include "_cgo_export.h"`) {
				t.Fatalf("companion unit %s unexpectedly included _cgo_export.h:\n%s", u.Filename, u.Content)
			}
		}

		compileCUnitsWithClang(t, map[string]string{"local_sqlite.h": bindingHdr}, res.ExportHeader.Content, res.CompanionCSources, map[string]string{
			"ext.c": "#include \"_cgo_export.h\"\nvoid ext_invoke(sqlite3_context *ctx, sqlite3_value **argv) { callbackTrampoline(ctx, 0, argv); }\n",
		})
	})

	t.Run("ExportingFileWithNonTrivialCodeAndInlineTypedef", func(t *testing.T) {
		srcs := map[string]string{
			"a.go": `package mixedexp

/*
typedef struct my_ctx my_ctx;
static int local_a(int x) { return x + 1; }
*/
import "C"

//export cb
func cb(c *C.my_ctx) { _ = c }

func UseA(x int) int { return int(C.local_a(C.int(x))) }
`,
			"b.go": `package mixedexp

/*
static void call_cb(my_ctx *p) { cb(p); }
*/
import "C"

func UseB(p *C.my_ctx) { C.call_cb(p) }
`,
		}

		fset, files, raw := parseCgoTestFiles(t, spec, srcs)
		res, err := Process(context.Background(), files, Options{
			PkgPath: "example.com/mixedexp",
			PkgName: "mixedexp",
			Target:  spec,
			Fset:    fset,
			Sources: raw,
		})
		if err != nil {
			t.Fatalf("Process failed: %v", err)
		}
		for _, d := range res.Diagnostics {
			if d.IsError() {
				t.Fatalf("unexpected diagnostic: %s", d.Error())
			}
		}
		hdr := string(res.ExportHeader.Content)
		if !strings.Contains(hdr, "typedef struct my_ctx my_ctx;") {
			t.Fatalf("_cgo_export.h missing fallback typedef:\n%s", hdr)
		}
		if strings.Contains(hdr, "local_a") {
			t.Fatalf("_cgo_export.h leaked static function from non-trivial preamble:\n%s", hdr)
		}
		compileCUnitsWithClang(t, nil, res.ExportHeader.Content, res.CompanionCSources, map[string]string{
			"ext.c": "#include \"_cgo_export.h\"\nvoid ext_call(my_ctx *p) { cb(p); }\n",
		})
	})
}
