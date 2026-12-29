package cgo

import (
	"context"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestCanonicalizeCBaseTypeAndGoType(t *testing.T) {
	lp64, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	llp64, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	ilp32, err := target.Resolve("linux", "386", "")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		raw       string
		wantCanon string
		wantLP64  string
		wantLLP64 string
		wantILP32 string
	}{
		{"long unsigned int", "ulong", "uint64", "uint32", "uint32"},
		{"unsigned long int", "ulong", "uint64", "uint32", "uint32"},
		{"long int unsigned", "ulong", "uint64", "uint32", "uint32"},
		{"long long unsigned int", "ulonglong", "uint64", "uint64", "uint64"},
		{"signed long long int", "longlong", "int64", "int64", "int64"},
		{"long signed", "long", "int64", "int32", "int32"},
		{"short unsigned int", "ushort", "uint16", "uint16", "uint16"},
		{"signed short int", "short", "int16", "int16", "int16"},
		{"signed char", "schar", "int8", "int8", "int8"},
		{"unsigned char", "uchar", "uint8", "uint8", "uint8"},
		{"signed int", "int", "int32", "int32", "int32"},
		{"unsigned int", "uint", "uint32", "uint32", "uint32"},
		{"signed", "int", "int32", "int32", "int32"},
		{"__signed__", "int", "int32", "int32", "int32"},
		{"__signed__ char", "schar", "int8", "int8", "int8"},
		{"__unsigned__ long", "ulong", "uint64", "uint32", "uint32"},
		{"__int8", "int8_t", "int8", "int8", "int8"},
		{"unsigned __int8", "uint8_t", "uint8", "uint8", "uint8"},
		{"__int16", "int16_t", "int16", "int16", "int16"},
		{"unsigned __int16", "uint16_t", "uint16", "uint16", "uint16"},
		{"__int32", "int32_t", "int32", "int32", "int32"},
		{"unsigned __int32", "uint32_t", "uint32", "uint32", "uint32"},
		{"__int64", "int64_t", "int64", "int64", "int64"},
		{"signed __int64", "int64_t", "int64", "int64", "int64"},
		{"unsigned __int64", "uint64_t", "uint64", "uint64", "uint64"},
		{"__int64 unsigned", "uint64_t", "uint64", "uint64", "uint64"},
		{"unsigned", "uint", "uint32", "uint32", "uint32"},
		{"_Complex float", "complexfloat", "complex64", "complex64", "complex64"},
		{"float _Complex", "complexfloat", "complex64", "complex64", "complex64"},
		{"_Complex double", "complexdouble", "complex128", "complex128", "complex128"},
		{"double _Complex", "complexdouble", "complex128", "complex128", "complex128"},
		{"long double", "double", "float64", "float64", "float64"},
		{"double long", "double", "float64", "float64", "float64"},
		{"char signed", "schar", "int8", "int8", "int8"},
		{"char unsigned", "uchar", "uint8", "uint8", "uint8"},
		{"char char", "char", "int8", "int8", "int8"},
		{"float float", "float", "float32", "float32", "float32"},
		{"int unsigned", "uint", "uint32", "uint32", "uint32"},
		{"int signed", "int", "int32", "int32", "int32"},
		{"short signed", "short", "int16", "int16", "int16"},
		{"long long signed", "longlong", "int64", "int64", "int64"},
		{"void void", "void", "[0]byte", "[0]byte", "[0]byte"},
		{"_Bool _Bool", "bool", "bool", "bool", "bool"},
		{"void", "void", "[0]byte", "[0]byte", "[0]byte"},
		{"_Bool", "_Bool", "bool", "bool", "bool"},
		{"size_t", "size_t", "uint64", "uint64", "uint32"},
		{"my_custom_t", "my_custom_t", "_Ctype_my_custom_t", "_Ctype_my_custom_t", "_Ctype_my_custom_t"},
		{"unsigned my_custom_t", "unsigned my_custom_t", "_Ctype_unsigned my_custom_t", "_Ctype_unsigned my_custom_t", "_Ctype_unsigned my_custom_t"},
	}

	for _, tc := range cases {
		if got := canonicalizeCBaseType(tc.raw); got != tc.wantCanon {
			t.Errorf("canonicalizeCBaseType(%q) = %q, want %q", tc.raw, got, tc.wantCanon)
		}
		ct := CType{Base: tc.raw}
		if got := ct.GoType(lp64, nil); got != tc.wantLP64 {
			t.Errorf("GoType(%q, lp64) = %q, want %q", tc.raw, got, tc.wantLP64)
		}
		if got := ct.GoType(llp64, nil); got != tc.wantLLP64 {
			t.Errorf("GoType(%q, llp64) = %q, want %q", tc.raw, got, tc.wantLLP64)
		}
		if got := ct.GoType(ilp32, nil); got != tc.wantILP32 {
			t.Errorf("GoType(%q, ilp32) = %q, want %q", tc.raw, got, tc.wantILP32)
		}
	}

	// Verify cTypeSizeAlign handles multi-word C arithmetic bases cleanly.
	if sz, al := cTypeSizeAlign(CType{Base: "long unsigned int"}, lp64, nil, nil); sz != 8 || al != 8 {
		t.Fatalf("cTypeSizeAlign(long unsigned int, lp64) = (%d, %d), want (8, 8)", sz, al)
	}
	if sz, al := cTypeSizeAlign(CType{Base: "long unsigned int"}, llp64, nil, nil); sz != 4 || al != 4 {
		t.Fatalf("cTypeSizeAlign(long unsigned int, llp64) = (%d, %d), want (4, 4)", sz, al)
	}
	if sz, al := cTypeSizeAlign(CType{Base: "long long unsigned int"}, ilp32, nil, nil); sz != 8 || al != 4 {
		t.Fatalf("cTypeSizeAlign(long long unsigned int, ilp32) = (%d, %d), want (8, 4)", sz, al)
	}
}

func TestPackageLevelTypeCDoesNotShadowImportC(t *testing.T) {
	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64"}
	src := `package bad

/*
#include <stdlib.h>
*/
import "C"

type C struct {
	X int
}

func Alloc() {
	p := C.malloc(16)
	C.free(p)
}

func LocalShadow() int {
	type localC struct{ malloc int }
	C := localC{malloc: 7}
	return C.malloc
}
`
	fset, parsed, sources := parsePackageForTest(t, spec, map[string]string{"bad.go": src})
	res, err := Process(context.Background(), parsed, Options{
		PkgPath: "example.com/bad",
		Target:  spec,
		Fset:    fset,
		Sources: sources,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	assertNoErrors(t, res.Diagnostics)

	if len(res.RewrittenFiles) != 1 {
		t.Fatalf("expected 1 rewritten file, got %d", len(res.RewrittenFiles))
	}
	rw := string(res.RewrittenFiles[0].Content)
	if !strings.Contains(rw, "_Cfunc_malloc(") || !strings.Contains(rw, "_Cfunc_free(") {
		t.Fatalf("expected package-level type C not to shadow import \"C\":\n%s", rw)
	}
	if !strings.Contains(rw, "return C.malloc") {
		t.Fatalf("expected function-local variable C to stay shadowed:\n%s", rw)
	}
	if res.GeneratedGoFile != nil {
		assertValidGoAndDirectives(t, spec, *res.GeneratedGoFile)
	}
}

func TestPOSIXSetenvHookEmissionByTarget(t *testing.T) {
	src := `package envcheck

/*
int add_one(int x) { return x + 1; }
*/
import "C"

func Call(x int) int {
	return int(C.add_one(C.int(x)))
}
`
	cases := []struct {
		name     string
		goos     string
		goarch   string
		triple   string
		wantHook bool
	}{
		{"darwin_arm64", "darwin", "arm64", "", true},
		{"linux_amd64", "linux", "amd64", "", true},
		{"windows_amd64", "windows", "amd64", "", false},
		{"wasip1_wasm", "wasip1", "wasm", "", false},
		{"baremetal", "none", "arm", "thumbv7em-none-eabihf", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, tc.triple)
			if err != nil {
				t.Fatalf("target.Resolve(%s): %v", tc.name, err)
			}
			fset, parsed, sources := parsePackageForTest(t, spec, map[string]string{"envcheck.go": src})
			res, err := Process(context.Background(), parsed, Options{
				PkgPath: "example.com/envcheck",
				Target:  spec,
				Fset:    fset,
				Sources: sources,
			})
			if err != nil {
				t.Fatalf("Process failed: %v", err)
			}
			assertNoErrors(t, res.Diagnostics)

			if res.GeneratedGoFile == nil {
				t.Fatalf("target %s: expected GeneratedGoFile", tc.name)
			}
			assertValidGoAndDirectives(t, spec, *res.GeneratedGoFile)
			gotypesSrc := string(res.GeneratedGoFile.Content)
			hasHook := strings.Contains(gotypesSrc, "runtime.rtRegisterCgoEnvHooks") &&
				strings.Contains(gotypesSrc, "C.setenv") &&
				strings.Contains(gotypesSrc, "C.unsetenv")
			if hasHook != tc.wantHook {
				t.Fatalf("target %s: hasHook=%v, want %v\ngotypes:\n%s", tc.name, hasHook, tc.wantHook, gotypesSrc)
			}
			if tc.wantHook && strings.Contains(gotypesSrc, `"unsafe"`) {
				t.Fatalf("POSIX env hook must not force an unused unsafe import:\n%s", gotypesSrc)
			}
		})
	}
}

func TestParseLeadingGNUQualifiersBeforeStruct(t *testing.T) {
	header := `
struct Foo { int x; };
int take(__const struct Foo *a, __volatile struct Foo *__restrict__ b);
`
	decls := ParseCPreamble(header)
	fn, ok := decls.Funcs["take"]
	if !ok || len(fn.Params) != 2 {
		t.Fatalf("expected 2 params for take, got %+v", fn)
	}
	if !fn.Params[0].Type.IsStruct || fn.Params[0].Type.Tag != "Foo" || !fn.Params[0].Type.IsConst {
		t.Fatalf("param 0 = %+v, want const struct Foo*", fn.Params[0].Type)
	}
	if !fn.Params[1].Type.IsStruct || fn.Params[1].Type.Tag != "Foo" {
		t.Fatalf("param 1 = %+v, want struct Foo*", fn.Params[1].Type)
	}
}

func TestParseMSVCFixedIntTypedefsDoNotCorruptIntptr(t *testing.T) {
	llp64, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	// Matches Windows MSVC <vcruntime.h> + <process.h> declarations where
	// `typedef unsigned __int64 size_t` precedes `typedef __int64 intptr_t`.
	header := `
typedef unsigned __int64 size_t;
typedef __int64 ptrdiff_t;
typedef __int64 intptr_t;
typedef unsigned __int64 uintptr_t;
static intptr_t llgo_demo_execlp_echo(void) { return -1; }
`
	decls := ParseCPreamble(header)
	if _, bad := decls.Typedefs["__int64"]; bad {
		t.Fatalf("unsigned __int64 typedef unexpectedly corrupted Typedefs[\"__int64\"] = %+v", decls.Typedefs["__int64"])
	}
	for name, wantGo := range map[string]string{
		"size_t":    "uint64",
		"ptrdiff_t": "int64",
		"intptr_t":  "int64",
		"uintptr_t": "uint64",
	} {
		td, ok := decls.Typedefs[name]
		if !ok {
			t.Fatalf("missing typedef %s", name)
		}
		if got := td.GoType(llp64, decls.Typedefs); got != wantGo {
			t.Errorf("typedef %s GoType(windows/amd64) = %q, want %q (ct=%+v)", name, got, wantGo, td)
		}
	}
	fn, ok := decls.Funcs["llgo_demo_execlp_echo"]
	if !ok {
		t.Fatalf("missing func llgo_demo_execlp_echo")
	}
	if got := fn.Return.GoType(llp64, decls.Typedefs); got != "int64" {
		t.Fatalf("llgo_demo_execlp_echo return GoType(windows/amd64) = %q, want int64", got)
	}

	// End-to-end Process on windows/amd64 matching _demo/go/commandrun/process_windows.go.
	goSrc := `package main

/*
#include <process.h>

static intptr_t llgo_demo_execlp_echo(void) {
	return _execlp("cmd.exe", "cmd.exe", "/d", "/c", "echo OK", (char *)0);
}
*/
import "C"

func runCExecChild() {
	if C.llgo_demo_execlp_echo() == -1 {
		panic("C _execlp failed")
	}
}
`
	fset, parsed, sources := parsePackageForTest(t, llp64, map[string]string{"process_windows.go": goSrc})
	res, err := Process(context.Background(), parsed, Options{
		PkgPath: "example.com/winexec",
		Target:  llp64,
		Fset:    fset,
		Sources: sources,
		HeaderProbe: &mockHeaderProbe{
			fn: func(_ HeaderProbeRequest) (*HeaderProbeResult, error) {
				return &HeaderProbeResult{
					PreprocessedSource: "typedef unsigned __int64 size_t;\ntypedef __int64 ptrdiff_t;\ntypedef __int64 intptr_t;\ntypedef unsigned __int64 uintptr_t;\nextern intptr_t _execlp(const char *, const char *, ...);\n",
				}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("Process(windows/amd64): %v", err)
	}
	assertNoErrors(t, res.Diagnostics)
	if res.GeneratedGoFile == nil {
		t.Fatal("expected GeneratedGoFile")
	}
	gen := string(res.GeneratedGoFile.Content)
	if !strings.Contains(gen, "func _Cfunc_llgo_demo_execlp_echo() int64") {
		t.Fatalf("expected _Cfunc_llgo_demo_execlp_echo() int64, got:\n%s", gen)
	}
}
