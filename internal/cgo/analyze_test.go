package cgo

import (
	"context"
	"fmt"
	"go/ast"
	"go/importer"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestPtrVoidAutoUnsafeImportAndHeaderProbe(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	// File deliberately does NOT import "unsafe" -- rewriter must inject it when
	// rewriting `*C.void` into `unsafe.Pointer`.
	src := `package probe

/*
#include <custom_sdk.h>
*/
import "C"

func CallCustom(p *C.void) C.uint32_t {
	return C.sdk_checksum(p, C.SDK_SEED)
}
`
	fset, files, sources := parsePackageForTest(t, spec, map[string]string{"probe.go": src})

	// Without HeaderProbe, unresolved symbols produce LLGO0155 diagnostics.
	resMiss, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/probe",
		Target:  spec,
		Fset:    fset,
		Sources: sources,
	})
	if err != nil {
		t.Fatalf("Process without probe failed: %v", err)
	}
	foundUnresolved := false
	for _, d := range resMiss.Diagnostics {
		if d.Code == "LLGO0155" && d.IsError() {
			foundUnresolved = true
		}
	}
	if !foundUnresolved {
		t.Fatalf("expected LLGO0155 for unresolved C.sdk_checksum, got %+v", resMiss.Diagnostics)
	}

	// With mocked HeaderProbe returning preprocessed C declarations, everything resolves cleanly.
	probe := &mockHeaderProbe{
		fn: func(req HeaderProbeRequest) (*HeaderProbeResult, error) {
			if !slices.Contains(req.Includes, "<custom_sdk.h>") {
				t.Errorf("expected <custom_sdk.h> in probe request, got %v", req.Includes)
			}
			return &HeaderProbeResult{
				PreprocessedSource: `
#define SDK_SEED 0x1234U
extern uint32_t sdk_checksum(const void *buf, uint32_t seed);
`,
			}, nil
		},
	}
	resHit, err := Process(context.Background(), files, Options{
		PkgPath:     "example.com/probe",
		Target:      spec,
		Fset:        fset,
		Sources:     sources,
		HeaderProbe: probe,
	})
	if err != nil {
		t.Fatalf("Process with probe failed: %v", err)
	}
	assertNoErrors(t, resHit.Diagnostics)
	if probe.calls != 1 {
		t.Fatalf("expected 1 HeaderProbe call, got %d", probe.calls)
	}
	rw := string(resHit.RewrittenFiles[0].Content)
	if !strings.Contains(rw, `import "unsafe"`) || !strings.Contains(rw, "func CallCustom(p unsafe.Pointer) uint32") {
		t.Fatalf("expected auto-injected unsafe import and *C.void rewrite:\n%s", rw)
	}
	if resHit.CompanionCSource != nil {
		t.Fatalf("probed system header declarations must not synthesize CompanionCSource:\n%s", string(resHit.CompanionCSource.Content))
	}
	if strings.Contains(resHit.Analysis.Preamble.RawPreamble, "sdk_checksum") {
		t.Fatalf("probed preprocessed header must not pollute RawPreamble:\n%s", resHit.Analysis.Preamble.RawPreamble)
	}
	assertValidGoAndDirectives(t, spec, resHit.RewrittenFiles[0])
	assertValidGoAndDirectives(t, spec, *resHit.GeneratedGoFile)
}

func TestExportHeaderAndNegativeDiagnostics(t *testing.T) {
	spec64, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	spec32, err := target.Resolve("linux", "386", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	goodSrc := `package expdemo

/*
#include <stdint.h>
*/
import "C"
import "unsafe"

//export AddNums
func AddNums(a, b C.int) C.int {
	return a + b
}

//export DivMod
func DivMod(a, b C.int) (C.int, C.int) {
	return a / b, a % b
}

//export Notify
func Notify(msg string, buf []byte, ctx unsafe.Pointer) {
	_, _, _ = msg, buf, ctx
}
`
	for _, tc := range []struct {
		name      string
		spec      *target.Spec
		wantGoInt string
	}{
		{"lp64", spec64, "typedef GoInt64 GoInt;"},
		{"ilp32", spec32, "typedef GoInt32 GoInt;"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset, files, sources := parsePackageForTest(t, tc.spec, map[string]string{"exp.go": goodSrc})
			res, err := Process(context.Background(), files, Options{
				PkgPath: "example.com/expdemo",
				Target:  tc.spec,
				Fset:    fset,
				Sources: sources,
			})
			if err != nil {
				t.Fatalf("Process failed: %v", err)
			}
			assertNoErrors(t, res.Diagnostics)
			if res.ExportHeader == nil {
				t.Fatal("expected _cgo_export.h")
			}
			hdr := string(res.ExportHeader.Content)
			for _, want := range []string{
				tc.wantGoInt,
				"extern int AddNums(int a, int b);",
				"struct DivMod_return {",
				"extern struct DivMod_return DivMod(int a, int b);",
				"extern void Notify(GoString msg, GoSlice buf, void* ctx);",
				`extern "C" {`,
			} {
				if !strings.Contains(hdr, want) {
					t.Fatalf("_cgo_export.h missing %q:\n%s", want, hdr)
				}
			}
			if res.CompanionCSource == nil || !strings.Contains(string(res.CompanionCSource.Content), `#include "_cgo_export.h"`) {
				t.Fatalf("expected companion C source including _cgo_export.h")
			}
			assertValidGoAndDirectives(t, tc.spec, res.RewrittenFiles[0])
		})
	}

	// Negative //export diagnostic tests: generic, method, unexported, duplicate, C keyword, unsupported types.
	negCases := []struct {
		name     string
		files    map[string]string
		wantCode string
	}{
		{
			name: "generic_export",
			files: map[string]string{
				"a.go": "package neg\nimport \"C\"\n//export GenFn\nfunc GenFn[T any](x T) T { return x }\n",
			},
			wantCode: "LLGO0161",
		},
		{
			name: "method_export",
			files: map[string]string{
				"a.go": "package neg\nimport \"C\"\ntype S struct{}\n//export MethFn\nfunc (s S) MethFn() {}\n",
			},
			wantCode: "LLGO0160",
		},
		{
			name: "unexported_func",
			files: map[string]string{
				"a.go": "package neg\nimport \"C\"\n//export Hidden\nfunc hidden(x C.int) C.int { return x }\n",
			},
			wantCode: "LLGO0163",
		},
		{
			name: "duplicate_export",
			files: map[string]string{
				"a.go": "package neg\nimport \"C\"\n//export SameSym\nfunc First() {}\n",
				"b.go": "package neg\nimport \"C\"\n//export SameSym\nfunc Second() {}\n",
			},
			wantCode: "LLGO0164",
		},
		{
			name: "c_keyword_export_name",
			files: map[string]string{
				"a.go": "package neg\nimport \"C\"\n//export switch\nfunc GoodName() {}\n",
			},
			wantCode: "LLGO0162",
		},
		{
			name: "unsupported_chan_param",
			files: map[string]string{
				"a.go": "package neg\nimport \"C\"\n//export BadChan\nfunc BadChan(ch chan int) {}\n",
			},
			wantCode: "LLGO0165",
		},
		{
			name: "unsupported_variadic",
			files: map[string]string{
				"a.go": "package neg\nimport \"C\"\n//export BadVar\nfunc BadVar(xs ...int) {}\n",
			},
			wantCode: "LLGO0165",
		},
	}

	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			fset, files, sources := parsePackageForTest(t, spec64, tc.files)
			res, err := Process(context.Background(), files, Options{
				PkgPath: "example.com/neg",
				Target:  spec64,
				Fset:    fset,
				Sources: sources,
			})
			if err != nil {
				t.Fatalf("Process failed: %v", err)
			}
			matched := false
			for _, d := range res.Diagnostics {
				if d.Code == tc.wantCode && d.IsError() {
					matched = true
				}
			}
			if !matched {
				t.Fatalf("expected error diagnostic %s, got %+v", tc.wantCode, res.Diagnostics)
			}
		})
	}
}

func TestTypedefAnonStructAndSelfReferentialStructTypeCheck(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	src := `package structcheck

/*
typedef struct {
	int a;
	int b;
} Pair;

struct Node {
	int val;
	struct Node *next;
};

extern int sum_pair(Pair p);
*/
import "C"

func UseStructs(p C.Pair) (C.int, uintptr) {
	var n C.struct_Node
	n.val = C.sum_pair(p)
	n.next = &n
	return n.val, C.sizeof_struct_Node
}
`
	fset, files, sources := parsePackageForTest(t, spec, map[string]string{"s.go": src})
	res, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/structcheck",
		Target:  spec,
		Fset:    fset,
		Sources: sources,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	assertNoErrors(t, res.Diagnostics)
	assertValidGoAndDirectives(t, spec, res.RewrittenFiles[0])
	assertValidGoAndDirectives(t, spec, *res.GeneratedGoFile)

	// Full go/types.Check verifies anonymous typedef struct + self-referential struct + sizeof!
	checkFset := token.NewFileSet()
	f1, err := goparser.ParseFile(checkFset, res.RewrittenFiles[0].Filename, res.RewrittenFiles[0].Content, goparser.ParseComments)
	if err != nil {
		t.Fatalf("reparse user file: %v", err)
	}
	f2, err := goparser.ParseFile(checkFset, res.GeneratedGoFile.Filename, res.GeneratedGoFile.Content, goparser.ParseComments)
	if err != nil {
		t.Fatalf("reparse gotypes file: %v", err)
	}
	conf := gotypes.Config{Importer: importer.Default()}
	if _, err := conf.Check("example.com/structcheck", checkFset, []*ast.File{f1, f2}, nil); err != nil {
		t.Fatalf("go/types.Check failed: %v\n--- USER ---\n%s\n--- GOTYPES ---\n%s",
			err, res.RewrittenFiles[0].Content, res.GeneratedGoFile.Content)
	}
}

func TestSizeofEnumUnionAndRecursiveUnionLayout(t *testing.T) {
	src := `package layoutcheck

/*
#include <stdint.h>

enum Mode {
	MODE_A = 1,
	MODE_B = 2
};

struct Inner {
	char a;
	int64_t b;
};

union Small {
	char c[3];
	int i;
};

union Padded {
	char c[5];
	int i;
};

union Nested {
	struct Inner s;
	char raw[12];
};

union Matrix {
	int m[2][3];
	short s[4];
};
*/
import "C"

func Sizes() (uintptr, uintptr, uintptr, uintptr, uintptr) {
	var e C.enum_Mode
	_ = e
	return C.sizeof_enum_Mode, C.sizeof_union_Small, C.sizeof_union_Padded, C.sizeof_union_Nested, C.sizeof_union_Matrix
}
`
	for _, tc := range []struct {
		goos       string
		goarch     string
		wantNested string
		typeCheck  bool
	}{
		{"linux", "amd64", "type _Ctype_union_Nested [16]byte", true},
		{"linux", "386", "type _Ctype_union_Nested [12]byte", false},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			fset, files, sources := parsePackageForTest(t, spec, map[string]string{"layout.go": src})
			res, err := Process(context.Background(), files, Options{
				PkgPath: "example.com/layoutcheck",
				Target:  spec,
				Fset:    fset,
				Sources: sources,
			})
			if err != nil {
				t.Fatalf("Process failed: %v", err)
			}
			assertNoErrors(t, res.Diagnostics)
			gt := string(res.GeneratedGoFile.Content)
			for _, want := range []string{
				"const _Csizeof_enum_Mode = unsafe.Sizeof(*new(_Ctype_enum_Mode))",
				"const _Csizeof_union_Small = unsafe.Sizeof(*new(_Ctype_union_Small))",
				"type _Ctype_union_Small [4]byte",
				"type _Ctype_union_Padded [8]byte",
				tc.wantNested,
				"type _Ctype_union_Matrix [24]byte",
			} {
				if !strings.Contains(gt, want) {
					t.Fatalf("generated gotypes missing %q:\n%s", want, gt)
				}
			}
			assertValidGoAndDirectives(t, spec, res.RewrittenFiles[0])
			assertValidGoAndDirectives(t, spec, *res.GeneratedGoFile)

			if tc.typeCheck {
				checkFset := token.NewFileSet()
				f1, err := goparser.ParseFile(checkFset, res.RewrittenFiles[0].Filename, res.RewrittenFiles[0].Content, goparser.ParseComments)
				if err != nil {
					t.Fatalf("reparse user file: %v", err)
				}
				f2, err := goparser.ParseFile(checkFset, res.GeneratedGoFile.Filename, res.GeneratedGoFile.Content, goparser.ParseComments)
				if err != nil {
					t.Fatalf("reparse gotypes file: %v", err)
				}
				conf := gotypes.Config{Importer: importer.Default()}
				if _, err := conf.Check("example.com/layoutcheck", checkFset, []*ast.File{f1, f2}, nil); err != nil {
					t.Fatalf("go/types.Check failed: %v\n--- USER ---\n%s\n--- GOTYPES ---\n%s",
						err, res.RewrittenFiles[0].Content, res.GeneratedGoFile.Content)
				}
			}
		})
	}
}

func TestHeaderProbeIsolationAndHashStability(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	src := `package probeiso

/*
#include <host_sdk.h>
*/
import "C"

func Check(p *C.void) C.uint32_t {
	return C.sdk_checksum(p, C.SDK_SEED)
}
`
	fset, files, sources := parsePackageForTest(t, spec, map[string]string{"iso.go": src})

	minimalProbe := &mockHeaderProbe{
		fn: func(req HeaderProbeRequest) (*HeaderProbeResult, error) {
			return &HeaderProbeResult{
				PreprocessedSource: "#define SDK_SEED 7\nextern uint32_t sdk_checksum(const void *buf, uint32_t seed);\n",
			}, nil
		},
	}

	var hugeHost strings.Builder
	hugeHost.WriteString("#include <stdio.h>\n#define UNRELATED_MACRO 999\n")
	for i := range 200 {
		fmt.Fprintf(&hugeHost, "static inline int host_inline_%d(int x) { int y = x + %d; return y * 2; }\n", i, i)
	}
	hugeHost.WriteString("#define SDK_SEED 7\nextern uint32_t sdk_checksum(const void *buf, uint32_t seed);\n")
	bloatedProbe := &mockHeaderProbe{
		fn: func(req HeaderProbeRequest) (*HeaderProbeResult, error) {
			return &HeaderProbeResult{PreprocessedSource: hugeHost.String()}, nil
		},
	}

	resMin, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/probeiso", Target: spec, Fset: fset, Sources: sources, HeaderProbe: minimalProbe,
	})
	if err != nil {
		t.Fatalf("Process minimal probe failed: %v", err)
	}
	resBig, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/probeiso", Target: spec, Fset: fset, Sources: sources, HeaderProbe: bloatedProbe,
	})
	if err != nil {
		t.Fatalf("Process bloated probe failed: %v", err)
	}
	assertNoErrors(t, resMin.Diagnostics)
	assertNoErrors(t, resBig.Diagnostics)

	if resBig.CompanionCSource != nil {
		t.Fatalf("probed static inline headers must not trigger CompanionCSource:\n%s", resBig.CompanionCSource.Content)
	}
	if resBig.Analysis.Preamble.RawPreamble != resMin.Analysis.Preamble.RawPreamble {
		t.Fatalf("RawPreamble polluted by bloated probe:\ngot: %q\nwant: %q",
			resBig.Analysis.Preamble.RawPreamble, resMin.Analysis.Preamble.RawPreamble)
	}
	if resBig.CgoHash != resMin.CgoHash {
		t.Fatalf("CgoHash must not depend on extraneous host header content: min=%x big=%x", resMin.CgoHash, resBig.CgoHash)
	}
	if _, leaked := resBig.Analysis.Preamble.Funcs["host_inline_0"]; leaked {
		t.Fatalf("unreferenced host inline function leaked into Preamble.Funcs")
	}
}

func TestExportSliceElementValidation(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	okSrc := `package sliceok
import "C"
//export TakeBytes
func TakeBytes(a []byte, b []uint8) { _, _ = a, b }
`
	fset, files, sources := parsePackageForTest(t, spec, map[string]string{"ok.go": okSrc})
	res, err := Process(context.Background(), files, Options{PkgPath: "example.com/sliceok", Target: spec, Fset: fset, Sources: sources})
	if err != nil {
		t.Fatalf("Process sliceok failed: %v", err)
	}
	assertNoErrors(t, res.Diagnostics)
	if res.ExportHeader == nil || !strings.Contains(string(res.ExportHeader.Content), "extern void TakeBytes(GoSlice a, GoSlice b);") {
		t.Fatalf("expected valid TakeBytes export header")
	}

	for _, tc := range []struct {
		name string
		src  string
	}{
		{"int_slice", "package sbad\nimport \"C\"\n//export BadInt\nfunc BadInt(xs []int) { _ = xs }\n"},
		{"string_slice", "package sbad\nimport \"C\"\n//export BadStr\nfunc BadStr(xs []string) { _ = xs }\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs, fls, srcs := parsePackageForTest(t, spec, map[string]string{"bad.go": tc.src})
			r, err := Process(context.Background(), fls, Options{PkgPath: "example.com/sbad", Target: spec, Fset: fs, Sources: srcs})
			if err != nil {
				t.Fatalf("Process failed: %v", err)
			}
			found := false
			for _, d := range r.Diagnostics {
				if d.Code == "LLGO0165" && d.IsError() {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected LLGO0165 for %s, got %+v", tc.name, r.Diagnostics)
			}
		})
	}
}

func TestStructuralImportsIgnoreStringLiterals(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	src := `package strconst

/*
#include <stdlib.h>
#define DOC "unsafe.Pointer syscall.Errno structs.HostLayout"
*/
import "C"

func Info(x C.int) (string, C.int) {
	return C.DOC, C.abs(x)
}
`
	fset, files, sources := parsePackageForTest(t, spec, map[string]string{"doc.go": src})
	res, err := Process(context.Background(), files, Options{PkgPath: "example.com/strconst", Target: spec, Fset: fset, Sources: sources})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	assertNoErrors(t, res.Diagnostics)
	gt := string(res.GeneratedGoFile.Content)
	if strings.Contains(gt, `import`) {
		t.Fatalf("spurious import triggered by string literal in _llgo_cgo_gotypes.go:\n%s", gt)
	}

	checkFset := token.NewFileSet()
	f1, err := goparser.ParseFile(checkFset, res.RewrittenFiles[0].Filename, res.RewrittenFiles[0].Content, goparser.ParseComments)
	if err != nil {
		t.Fatalf("reparse user file: %v", err)
	}
	f2, err := goparser.ParseFile(checkFset, res.GeneratedGoFile.Filename, res.GeneratedGoFile.Content, goparser.ParseComments)
	if err != nil {
		t.Fatalf("reparse gotypes file: %v", err)
	}
	conf := gotypes.Config{Importer: importer.Default()}
	if _, err := conf.Check("example.com/strconst", checkFset, []*ast.File{f1, f2}, nil); err != nil {
		t.Fatalf("go/types.Check failed: %v\n%s", err, gt)
	}
}

func TestArrayMacroDimsMultiDimAndUnresolvedError(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	okSrc := `package arrcheck

/*
#define BASE 128
#define PATH_MAX (BASE * 32)
enum {
	ROWS = 2,
	COLS = 3
};

struct Buf {
	char name[PATH_MAX];
	int grid[ROWS][COLS];
};
*/
import "C"

func Check(b *C.struct_Buf) (int, int) {
	return len(b.name), len(b.grid[0])
}
`
	fset, files, sources := parsePackageForTest(t, spec, map[string]string{"arr.go": okSrc})
	res, err := Process(context.Background(), files, Options{PkgPath: "example.com/arrcheck", Target: spec, Fset: fset, Sources: sources})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	assertNoErrors(t, res.Diagnostics)
	gt := string(res.GeneratedGoFile.Content)
	if !strings.Contains(gt, "name [4096]int8") || !strings.Contains(gt, "grid [2][3]int32") {
		t.Fatalf("expected resolved [4096]int8 and [2][3]int32 in gotypes:\n%s", gt)
	}

	checkFset := token.NewFileSet()
	f1, err := goparser.ParseFile(checkFset, res.RewrittenFiles[0].Filename, res.RewrittenFiles[0].Content, goparser.ParseComments)
	if err != nil {
		t.Fatalf("reparse user file: %v", err)
	}
	f2, err := goparser.ParseFile(checkFset, res.GeneratedGoFile.Filename, res.GeneratedGoFile.Content, goparser.ParseComments)
	if err != nil {
		t.Fatalf("reparse gotypes file: %v", err)
	}
	conf := gotypes.Config{Importer: importer.Default()}
	if _, err := conf.Check("example.com/arrcheck", checkFset, []*ast.File{f1, f2}, nil); err != nil {
		t.Fatalf("go/types.Check failed: %v\n%s", err, gt)
	}

	badSrc := `package arrbad

/*
struct Bad {
	char bad[UNKNOWN_SIZE];
};
*/
import "C"

func Use(b *C.struct_Bad) { _ = b }
`
	fsetBad, filesBad, sourcesBad := parsePackageForTest(t, spec, map[string]string{"bad.go": badSrc})
	resBad, err := Process(context.Background(), filesBad, Options{PkgPath: "example.com/arrbad", Target: spec, Fset: fsetBad, Sources: sourcesBad})
	if err != nil {
		t.Fatalf("Process arrbad failed: %v", err)
	}
	foundErr := false
	for _, d := range resBad.Diagnostics {
		if d.Code == "LLGO0156" && d.IsError() && strings.Contains(d.Message, "UNKNOWN_SIZE") {
			foundErr = true
		}
	}
	if !foundErr {
		t.Fatalf("expected LLGO0156 diagnostic for UNKNOWN_SIZE, got %+v", resBad.Diagnostics)
	}
}

func TestWindowsLLP64OffTTimeTAndActionableDiag(t *testing.T) {
	winSpec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	src := `package wintime

/*
extern off_t get_offset(time_t t, long n);
*/
import "C"

func Use(t C.time_t, n C.long) C.off_t {
	return C.get_offset(t, n)
}
`
	fset, files, sources := parsePackageForTest(t, winSpec, map[string]string{"wintime.go": src})
	res, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/wintime",
		Target:  winSpec,
		Fset:    fset,
		Sources: sources,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	assertNoErrors(t, res.Diagnostics)
	rw := string(res.RewrittenFiles[0].Content)
	if !strings.Contains(rw, "func Use(t int64, n int32) int64") {
		t.Fatalf("expected off_t/time_t=int64 and long=int32 on windows/amd64:\n%s", rw)
	}
	gt := string(res.GeneratedGoFile.Content)
	if !strings.Contains(gt, "func _Cfunc_get_offset(t int64, n int32) int64") {
		t.Fatalf("expected _Cfunc_get_offset with int64 off_t/time_t on windows/amd64:\n%s", gt)
	}

	// Verify LLGO0155 diagnostic does not mention internal HeaderProbe API.
	missSrc := "package miss\nimport \"C\"\nfunc F() { C.missing_fn() }\n"
	fsetM, filesM, sourcesM := parsePackageForTest(t, winSpec, map[string]string{"miss.go": missSrc})
	resM, err := Process(context.Background(), filesM, Options{PkgPath: "example.com/miss", Target: winSpec, Fset: fsetM, Sources: sourcesM})
	if err != nil {
		t.Fatalf("Process miss failed: %v", err)
	}
	for _, d := range resM.Diagnostics {
		if d.Code == "LLGO0155" && strings.Contains(d.Message, "HeaderProbe") {
			t.Fatalf("LLGO0155 leaked internal HeaderProbe API name: %s", d.Message)
		}
	}
}
