package cgo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/importer"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func parsePackageForTest(t *testing.T, spec *target.Spec, files map[string]string) (*token.FileSet, []*parser.ParsedFile, map[string][]byte) {
	t.Helper()
	fset := token.NewFileSet()
	var parsed []*parser.ParsedFile
	sources := make(map[string][]byte, len(files))
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		src := []byte(files[name])
		sources[name] = src
		pf, err := parser.ParseFile(fset, name, src, spec.GOOS, spec.GOARCH, directive.ScopeUser)
		if err != nil {
			t.Fatalf("ParseFile(%s) failed: %v", name, err)
		}
		parsed = append(parsed, pf)
	}
	return fset, parsed, sources
}

func assertValidGoAndDirectives(t *testing.T, spec *target.Spec, gf GeneratedFile) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := goparser.ParseFile(fset, gf.Filename, gf.Content, goparser.ParseComments)
	if err != nil {
		t.Fatalf("generated file %s failed go/parser:\n%v\n--- SOURCE ---\n%s", gf.Filename, err, gf.Content)
	}
	fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	if diags := fd.Diagnostics(); len(diags) > 0 {
		t.Fatalf("generated file %s produced directive diagnostics: %+v\n--- SOURCE ---\n%s", gf.Filename, diags, gf.Content)
	}
}

func assertNoErrors(t *testing.T, diags []diag.Diagnostic) {
	t.Helper()
	for _, d := range diags {
		if d.IsError() {
			t.Fatalf("unexpected error diagnostic: %s", d.Error())
		}
	}
}

type mockFlagResolver struct {
	mu          sync.Mutex
	pkgCalls    [][]string
	llvmCalls   [][]string
	pkgHandler  func(args []string) ([]string, error)
	llvmHandler func(args []string) ([]string, error)
}

func (m *mockFlagResolver) PkgConfig(_ context.Context, args []string) ([]string, error) {
	m.mu.Lock()
	m.pkgCalls = append(m.pkgCalls, slices.Clone(args))
	h := m.pkgHandler
	m.mu.Unlock()
	if h == nil {
		return nil, errors.New("unexpected pkg-config call")
	}
	return h(args)
}

func (m *mockFlagResolver) LLVMConfig(_ context.Context, args []string) ([]string, error) {
	m.mu.Lock()
	m.llvmCalls = append(m.llvmCalls, slices.Clone(args))
	h := m.llvmHandler
	m.mu.Unlock()
	if h == nil {
		return nil, errors.New("unexpected llvm-config call")
	}
	return h(args)
}

type mockHeaderProbe struct {
	calls int
	fn    func(req HeaderProbeRequest) (*HeaderProbeResult, error)
}

func (m *mockHeaderProbe) Probe(_ context.Context, req HeaderProbeRequest) (*HeaderProbeResult, error) {
	m.calls++
	return m.fn(req)
}

type mockCommandRunner struct {
	calls [][]string
	fn    func(name string, args []string) ([]byte, []byte, error)
}

func (m *mockCommandRunner) Run(_ context.Context, _ string, _ []string, name string, args ...string) ([]byte, []byte, error) {
	entry := append([]string{name}, args...)
	m.calls = append(m.calls, entry)
	return m.fn(name, args)
}

func TestModeNonePureGoPackage(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	fset, files, sources := parsePackageForTest(t, spec, map[string]string{
		"pure.go": "package pure\nfunc Add(a, b int) int { return a + b }\n",
	})
	if got := Classify(files); got != ModeNone {
		t.Fatalf("Classify = %v, want ModeNone", got)
	}
	res, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/pure",
		Target:  spec,
		Fset:    fset,
		Sources: sources,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	if res.Mode != ModeNone || len(res.RewrittenFiles) != 0 || res.GeneratedGoFile != nil {
		t.Fatalf("unexpected non-empty result for ModeNone: %+v", res)
	}
	if res.CgoHash == ([32]byte{}) {
		t.Fatal("expected non-zero deterministic CgoHash")
	}
}

func TestFlagOnlyCgoZeroSubprocessAndSanitization(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	src := `package mathbind

// #cgo CFLAGS: -I${SRCDIR}/include -O2 -I${SRCDIR}/include
// #cgo LDFLAGS: -L${SRCDIR}/lib -lm -framework Security -framework CoreFoundation -framework Security
// #cgo noescape sqrt
// #cgo nocallback sqrt
import "C"

//go:linkname Sqrt C.sqrt
func Sqrt(x float64) float64
`
	fset, files, sources := parsePackageForTest(t, spec, map[string]string{"math.go": src})
	if got := Classify(files); got != ModeFlagOnly {
		t.Fatalf("Classify = %v, want ModeFlagOnly", got)
	}

	// Resolver must NEVER be invoked for literal-flag-only packages.
	resolver := &mockFlagResolver{}
	pkgDir := filepath.FromSlash("/workspace/pkg/mathbind")
	res, err := Process(context.Background(), files, Options{
		PkgPath:      "example.com/mathbind",
		PkgDir:       pkgDir,
		Target:       spec,
		Fset:         fset,
		Sources:      sources,
		FlagResolver: resolver,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	assertNoErrors(t, res.Diagnostics)

	if res.Mode != ModeFlagOnly {
		t.Fatalf("Mode = %v, want ModeFlagOnly", res.Mode)
	}
	if len(resolver.pkgCalls) != 0 || len(resolver.llvmCalls) != 0 {
		t.Fatalf("flag-only package unexpectedly invoked external resolvers: pkg=%v llvm=%v", resolver.pkgCalls, resolver.llvmCalls)
	}
	if res.GeneratedGoFile != nil || res.ExportHeader != nil || res.CompanionCSource != nil {
		t.Fatalf("flag-only package must not emit companion files")
	}

	wantCFlags := []string{"-I" + filepath.Clean(pkgDir) + "/include", "-O2"}
	if !slices.Equal(res.Flags.CFLAGS, wantCFlags) {
		t.Fatalf("CFLAGS = %v, want %v", res.Flags.CFLAGS, wantCFlags)
	}
	wantLDFlags := []string{"-L" + filepath.Clean(pkgDir) + "/lib", "-lm", "-framework", "Security", "-framework", "CoreFoundation"}
	if !slices.Equal(res.Flags.LDFLAGS, wantLDFlags) {
		t.Fatalf("LDFLAGS = %v, want %v", res.Flags.LDFLAGS, wantLDFlags)
	}
	if !res.Flags.IsNoEscape("sqrt") || !res.Flags.IsNoCallback("sqrt") {
		t.Fatalf("expected noescape and nocallback for sqrt")
	}

	if len(res.RewrittenFiles) != 1 {
		t.Fatalf("expected 1 rewritten file, got %d", len(res.RewrittenFiles))
	}
	rw := string(res.RewrittenFiles[0].Content)
	if strings.Contains(rw, `import "C"`) || strings.Contains(rw, "#cgo") {
		t.Fatalf("import \"C\" or #cgo leaked into rewritten flag-only file:\n%s", rw)
	}
	if !strings.Contains(rw, "//go:linkname Sqrt C.sqrt") {
		t.Fatalf("lost //go:linkname in rewritten flag-only file:\n%s", rw)
	}
	assertValidGoAndDirectives(t, spec, res.RewrittenFiles[0])

	// Security sanitizer must reject dangerous flags.
	badSrc := `package badflags

// #cgo CFLAGS: -fplugin=evil.so @resp.txt -DGOOD=1
// #cgo LDFLAGS: -Wl,--plugin=bad.so -lm
import "C"
`
	fsetBad, filesBad, sourcesBad := parsePackageForTest(t, spec, map[string]string{"bad.go": badSrc})
	resBad, err := Process(context.Background(), filesBad, Options{
		PkgPath:      "example.com/badflags",
		Target:       spec,
		Fset:         fsetBad,
		Sources:      sourcesBad,
		FlagResolver: resolver,
	})
	if err != nil {
		t.Fatalf("Process bad flags returned fatal error: %v", err)
	}
	errCodes := 0
	for _, d := range resBad.Diagnostics {
		if d.Code == "LLGO0150" && d.IsError() {
			errCodes++
		}
	}
	if errCodes < 3 {
		t.Fatalf("expected >= 3 LLGO0150 security diagnostics, got %d: %+v", errCodes, resBad.Diagnostics)
	}
	if !slices.Equal(resBad.Flags.CFLAGS, []string{"-DGOOD=1"}) {
		t.Fatalf("expected unsafe CFLAGS stripped leaving [-DGOOD=1], got %v", resBad.Flags.CFLAGS)
	}
	if !slices.Equal(resBad.Flags.LDFLAGS, []string{"-lm"}) {
		t.Fatalf("expected unsafe LDFLAGS stripped leaving [-lm], got %v", resBad.Flags.LDFLAGS)
	}
}

func TestPkgConfigAndLLVMConfigResolution(t *testing.T) {
	winSpec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	src := `package llvmdemo

// #cgo pkg-config: sqlite3
// #cgo llgo llvm-config: --link-static core support
// #cgo llgo CFLAGS: ${llvm-config --cflags}
import "C"
`
	fset, files, sources := parsePackageForTest(t, winSpec, map[string]string{"llvm.go": src})
	resolver := &mockFlagResolver{
		pkgHandler: func(args []string) ([]string, error) {
			if slices.Contains(args, "--cflags") {
				return []string{"-I/opt/sqlite/include"}, nil
			}
			return []string{"-L/opt/sqlite/lib", "-lsqlite3"}, nil
		},
		llvmHandler: func(args []string) ([]string, error) {
			switch args[0] {
			case "--cppflags":
				return []string{"-I/llvm/include", "-D__STDC_CONSTANT_MACROS"}, nil
			case "--cxxflags":
				return []string{"-std=c++17", "-fno-rtti"}, nil
			case "--cflags":
				return []string{"-I/llvm/include"}, nil
			case "--ldflags":
				return []string{"/LIBPATH:C:/llvm/lib", "LLVMCore.lib", "LLVMSupport.lib"}, nil
			default:
				return nil, errors.New("unexpected llvm-config args")
			}
		},
	}

	res, err := Process(context.Background(), files, Options{
		PkgPath:      "example.com/llvmdemo",
		Target:       winSpec,
		Fset:         fset,
		Sources:      sources,
		FlagResolver: resolver,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	assertNoErrors(t, res.Diagnostics)

	if !slices.Contains(res.Flags.CFLAGS, "-I/opt/sqlite/include") || !slices.Contains(res.Flags.CFLAGS, "-I/llvm/include") {
		t.Fatalf("unexpected CFLAGS: %v", res.Flags.CFLAGS)
	}
	if !slices.Contains(res.Flags.CPPFLAGS, "-D__STDC_CONSTANT_MACROS") {
		t.Fatalf("unexpected CPPFLAGS: %v", res.Flags.CPPFLAGS)
	}
	if !slices.Contains(res.Flags.CXXFLAGS, "-std=c++17") {
		t.Fatalf("unexpected CXXFLAGS: %v", res.Flags.CXXFLAGS)
	}
	if !slices.Contains(res.Flags.LDFLAGS, "-LIBPATH:C:/llvm/lib") || !slices.Contains(res.Flags.LDFLAGS, "LLVMCore.lib") || !slices.Contains(res.Flags.LDFLAGS, "-lsqlite3") {
		t.Fatalf("unexpected Windows-normalized LDFLAGS: %v", res.Flags.LDFLAGS)
	}
}

func TestDirectCABIRewritingAcrossTargets(t *testing.T) {
	src := `package abicheck

/*
#include <stdio.h>
#include <stdlib.h>
#include <stdint.h>
*/
import "C"

func Demo(x C.int, y C.long, u C.uint32_t, n C.size_t, ch C.char, s *C.char) (C.int, C.long) {
	_ = u
	_ = n
	_ = ch
	_ = C.puts(s)
	return C.abs(x), y + C.long(1)
}
`
	cases := []struct {
		goos      string
		goarch    string
		wantModel DataModel
		wantLong  string
		wantSizeT string
		wantChar  string
	}{
		{"linux", "amd64", DataModelLP64, "int64", "uint64", "int8"},
		{"darwin", "arm64", DataModelLP64, "int64", "uint64", "int8"},
		{"linux", "arm64", DataModelLP64, "int64", "uint64", "uint8"},
		{"windows", "amd64", DataModelLLP64, "int32", "uint64", "int8"},
		{"linux", "386", DataModelILP32, "int32", "uint32", "int8"},
	}

	for _, tc := range cases {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			fset, files, sources := parsePackageForTest(t, spec, map[string]string{"abi.go": src})
			res, err := Process(context.Background(), files, Options{
				PkgPath: "example.com/abicheck",
				Target:  spec,
				Fset:    fset,
				Sources: sources,
			})
			if err != nil {
				t.Fatalf("Process failed: %v", err)
			}
			assertNoErrors(t, res.Diagnostics)

			if res.Mode != ModeFull {
				t.Fatalf("Mode = %v, want ModeFull", res.Mode)
			}
			if res.Analysis.DataModel != tc.wantModel {
				t.Fatalf("DataModel = %v, want %v", res.Analysis.DataModel, tc.wantModel)
			}

			rw := string(res.RewrittenFiles[0].Content)
			wantSig := "func Demo(x int32, y " + tc.wantLong + ", u uint32, n " + tc.wantSizeT + ", ch " + tc.wantChar + ", s *" + tc.wantChar + ") (int32, " + tc.wantLong + ")"
			if !strings.Contains(rw, wantSig) {
				t.Fatalf("signature mismatch:\ngot:\n%s\nwant substring:\n%s", rw, wantSig)
			}
			if !strings.Contains(rw, "_Cfunc_puts(s)") || !strings.Contains(rw, "_Cfunc_abs(x)") {
				t.Fatalf("expected direct _Cfunc_puts / _Cfunc_abs calls:\n%s", rw)
			}
			if !strings.Contains(rw, tc.wantLong+"(1)") {
				t.Fatalf("expected C.long(1) rewritten to %s(1):\n%s", tc.wantLong, rw)
			}
			if strings.Contains(rw, `import "C"`) {
				t.Fatalf("import \"C\" must be removed:\n%s", rw)
			}
			assertValidGoAndDirectives(t, spec, res.RewrittenFiles[0])

			if res.GeneratedGoFile == nil {
				t.Fatal("expected GeneratedGoFile")
			}
			gt := string(res.GeneratedGoFile.Content)
			if !strings.Contains(gt, "//llgo:link _Cfunc_puts C.puts") {
				t.Fatalf("missing //llgo:link for puts:\n%s", gt)
			}
			if !strings.Contains(gt, "//llgo:link _Cfunc_abs C.abs\n//llgo:nonblocking\n") {
				t.Fatalf("expected allowlisted nonblocking annotation on abs:\n%s", gt)
			}
			if strings.Contains(gt, "//llgo:link _Cfunc_puts C.puts\n//llgo:nonblocking") {
				t.Fatalf("puts is NOT allowlisted nonblocking:\n%s", gt)
			}
			assertValidGoAndDirectives(t, spec, *res.GeneratedGoFile)
		})
	}
}

func TestHelpersErrnoAndAnnotationsTypeCheck(t *testing.T) {
	src := `package bridge

/*
#include <stdlib.h>
#include <unistd.h>
#include <stdint.h>

#cgo noescape fast_hash
#cgo nocallback fast_hash

#define MAGIC_NUM 0x2A
#define GREETING "hi"

typedef uint64_t hash_t;

struct Point {
	int x;
	int y;
	int type;
};

union Val {
	int i;
	double d;
};

enum Status {
	STATUS_OK = 0,
	STATUS_ERR = -1
};

extern int global_counter;
extern hash_t fast_hash(const void *data, size_t n);
extern void void_sync(int fd);
static int add_inline(int a, int b) {
	return a + b;
}
*/
import "C"
import "unsafe"

func RoundTrip(s string, raw []byte) (string, []byte, int, error) {
	cs := C.CString(s)
	defer C.free(unsafe.Pointer(cs))
	gotStr := C.GoString(cs)
	gotPrefix := C.GoStringN(cs, C.int(len(s)))
	_ = gotPrefix

	cb := C.CBytes(raw)
	defer C.free(cb)
	gotBytes := C.GoBytes(cb, C.int(len(raw)))

	var pt C.struct_Point
	pt.x = C.MAGIC_NUM
	pt._type = C.STATUS_OK
	var uv C.union_Val
	_ = uv
	_ = C.GREETING
	_ = C.sizeof_int
	_ = C.global_counter
	_ = C.fast_hash(cb, C.size_t(len(raw)))
	sum := C.add_inline(pt.x, C.int(2))

	if err := C.void_sync(1); err != nil {
		return "", nil, 0, err
	}
	n, err := C.write(1, cb, C.size_t(len(raw)))
	return gotStr, gotBytes, int(sum) + int(n), err
}

func ShadowCheck() int {
	C := struct{ int int }{int: 99}
	return C.int
}
`
	targetCases := []struct {
		goos      string
		goarch    string
		errnoSym  string
		typeCheck bool
	}{
		{"linux", "amd64", "__errno_location", true},
		{"darwin", "arm64", "__error", false},
		{"windows", "amd64", "_errno", false},
	}

	for _, tc := range targetCases {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			fset, files, sources := parsePackageForTest(t, spec, map[string]string{"bridge.go": src})
			res, err := Process(context.Background(), files, Options{
				PkgPath: "example.com/bridge",
				Target:  spec,
				Fset:    fset,
				Sources: sources,
			})
			if err != nil {
				t.Fatalf("Process failed: %v", err)
			}
			assertNoErrors(t, res.Diagnostics)

			rw := string(res.RewrittenFiles[0].Content)
			for _, want := range []string{
				"_Cgo_CString(s)",
				"_Cfunc_free(unsafe.Pointer(cs))",
				"_Cgo_GoString(cs)",
				"_Cgo_GoStringN(cs, int32(len(s)))",
				"_Cgo_CBytes(raw)",
				"_Cgo_GoBytes(cb, int32(len(raw)))",
				"var pt _Ctype_struct_Point",
				"var uv _Ctype_union_Val",
				"pt.x = _Cconst_MAGIC_NUM",
				"pt._type = _Cconst_STATUS_OK",
				"_Cvar_global_counter",
				"_Cfunc_fast_hash(",
				"_Cfunc_add_inline(",
				"err := _Cfunc_void_sync_errno(1)",
				"n, err := _Cfunc_write_errno(1, cb,",
				"return C.int", // shadowed C must NOT be rewritten
			} {
				if !strings.Contains(rw, want) {
					t.Fatalf("rewritten Go missing %q:\n%s", want, rw)
				}
			}
			assertValidGoAndDirectives(t, spec, res.RewrittenFiles[0])

			gt := string(res.GeneratedGoFile.Content)
			for _, want := range []string{
				"//llgo:link _Cfunc_fast_hash C.fast_hash\n//llgo:nonblocking\n//go:noescape",
				"//llgo:link _Cfunc_add_inline C._llgo_cgo_static_add_inline",
				"//llgo:link _Cfunc_write C.write",
				"func _Cfunc_write_errno(",
				"func _Cfunc_void_sync_errno(fd int32) error",
				"//llgo:link _Cgo_errno_ptr C." + tc.errnoSym,
				"func _Cgo_CString(",
				"func _Cgo_GoString(",
				"func _Cgo_GoStringN(",
				"func _Cgo_CBytes(",
				"func _Cgo_GoBytes(",
				"structs.HostLayout",
				"_type int32",
				"type _Ctype_union_Val [8]byte",
			} {
				if !strings.Contains(gt, want) {
					t.Fatalf("generated gotypes missing %q:\n%s", want, gt)
				}
			}
			assertValidGoAndDirectives(t, spec, *res.GeneratedGoFile)

			if res.CompanionCSource == nil {
				t.Fatal("expected CompanionCSource for static preamble function")
			}
			csrc := string(res.CompanionCSource.Content)
			if !strings.Contains(csrc, "int _llgo_cgo_static_add_inline(int p0, int p1)") {
				t.Fatalf("missing direct C-ABI static wrapper in companion C source:\n%s", csrc)
			}

			var foundFastHash, foundWrite bool
			for _, b := range res.Bindings {
				if b.LocalSym == "_Cfunc_fast_hash" {
					foundFastHash = true
					if !b.NoEscape || !b.NoCallback {
						t.Fatalf("fast_hash binding missing noescape/nocallback: %+v", b)
					}
				}
				if b.LocalSym == "_Cfunc_write" {
					foundWrite = true
					if !b.UsesErrno {
						t.Fatalf("write binding expected UsesErrno=true: %+v", b)
					}
				}
			}
			if !foundFastHash || !foundWrite {
				t.Fatalf("missing expected bindings in %+v", res.Bindings)
			}

			// End-to-end stdlib go/types check on the rewritten Go package.
			if tc.typeCheck {
				checkFset := token.NewFileSet()
				f1, err := goparser.ParseFile(checkFset, res.RewrittenFiles[0].Filename, res.RewrittenFiles[0].Content, goparser.ParseComments)
				if err != nil {
					t.Fatalf("reparse rewritten file: %v", err)
				}
				f2, err := goparser.ParseFile(checkFset, res.GeneratedGoFile.Filename, res.GeneratedGoFile.Content, goparser.ParseComments)
				if err != nil {
					t.Fatalf("reparse generated gotypes: %v", err)
				}
				conf := gotypes.Config{Importer: importer.Default()}
				if _, err := conf.Check("example.com/bridge", checkFset, []*ast.File{f1, f2}, nil); err != nil {
					t.Fatalf("rewritten direct C-ABI package failed go/types.Check: %v\n--- USER ---\n%s\n--- GOTYPES ---\n%s",
						err, res.RewrittenFiles[0].Content, res.GeneratedGoFile.Content)
				}
			}
		})
	}
}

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

func TestPreprocessOverlayAndRewriteCgo1Go(t *testing.T) {
	src := []byte(`package overlay

// #cgo CFLAGS: -O2
// #cgo llgo llvm-config: --link-static core
// #cgo llgo,linux CFLAGS: ${llvm-config --cflags}
// #include <stdlib.h>
import "C"

func F() {}
`)
	stripped := PreprocessLLGoCgoOverlay(src)
	if bytes.Count(stripped, []byte("\n")) != bytes.Count(src, []byte("\n")) {
		t.Fatalf("PreprocessLLGoCgoOverlay changed line count: got %d, want %d",
			bytes.Count(stripped, []byte("\n")), bytes.Count(src, []byte("\n")))
	}
	if strings.Contains(string(stripped), "llvm-config") || strings.Contains(string(stripped), "#cgo llgo") {
		t.Fatalf("expected #cgo llgo / llvm-config lines stripped:\n%s", stripped)
	}
	if !strings.Contains(string(stripped), "#cgo CFLAGS: -O2") || !strings.Contains(string(stripped), "#include <stdlib.h>") {
		t.Fatalf("standard #cgo / #include lines must remain intact:\n%s", stripped)
	}

	cgo1Src := []byte(`package p

func Callers(p *int32, n int32) (int32, error) {
	a := func() int32 {
		_cgo0 := p
		_cgoCheckPointer(_cgo0, nil)
		return _Cfunc_read_val(_cgo0, n)
	}()
	func() {
		_cgo0 := p
		_cgoCheckPointer(_cgo0, true)
		_Cfunc_touch(_cgo0)
	}()
	// Multi-use temp must NOT be elided to avoid duplicating side effects.
	b := func() int32 {
		_cgo0 := nextPtr()
		_cgoCheckPointer(_cgo0, nil)
		return _Cfunc_pair(_cgo0, _cgo0)
	}()
	_ = a
	_ = b
	return func() (int32, error) {
		_cgo0 := p
		_cgoCheckPointer(_cgo0, nil)
		return _Cfunc_write_val(_cgo0)
	}()
}
`)
	rewritten, elided, err := RewriteCgo1Go(token.NewFileSet(), "p.cgo1.go", cgo1Src)
	if err != nil {
		t.Fatalf("RewriteCgo1Go failed: %v", err)
	}
	if elided != 3 {
		t.Fatalf("elided = %d, want 3\n--- OUTPUT ---\n%s", elided, rewritten)
	}
	out := string(rewritten)
	for _, want := range []string{
		"a := _Cfunc_read_val(p, n)",
		"_Cfunc_touch(p)",
		"return _Cfunc_write_val(p)",
		"_Cfunc_pair(_cgo0, _cgo0)", // preserved multi-use temp
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("RewriteCgo1Go output missing %q:\n%s", want, out)
		}
	}
	if _, err := goparser.ParseFile(token.NewFileSet(), "p.cgo1.go", rewritten, goparser.ParseComments); err != nil {
		t.Fatalf("rewritten cgo1.go failed go/parser: %v", err)
	}
}

func TestRunCgoBindingAndClassicFallback(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	// Go 1.28 with working `-binding`.
	tc28 := &toolchain.GoToolchain{GOROOT: "/go128", Version: "go1.28.0", Minor: 28, CgoTool: "/go128/pkg/tool/linux_amd64/cgo"}
	runnerOK := &mockCommandRunner{
		fn: func(name string, args []string) ([]byte, []byte, error) {
			return []byte("ok"), nil, nil
		},
	}
	r1, err := RunCgoBinding(context.Background(), BindingRunOptions{
		GoToolchain: tc28,
		Target:      spec,
		PkgPath:     "example.com/pkg",
		ObjDir:      "/tmp/obj",
		GoFiles:     []string{"a.go"},
		Mode:        BindingModeAuto,
		Runner:      runnerOK,
	})
	if err != nil {
		t.Fatalf("RunCgoBinding(go1.28) failed: %v", err)
	}
	if !r1.UsedBindingFlag || r1.FallbackClassic || !slices.Contains(r1.Args, "-binding") {
		t.Fatalf("expected -binding invocation, got %+v", r1)
	}

	// Go 1.28 where cgo rejects `-binding`: must gracefully fall back to classic.
	attempt := 0
	runnerFallback := &mockCommandRunner{
		fn: func(name string, args []string) ([]byte, []byte, error) {
			attempt++
			if attempt == 1 {
				return nil, []byte("flag provided but not defined: -binding"), errors.New("exit status 2")
			}
			return []byte("classic ok"), nil, nil
		},
	}
	r2, err := RunCgoBinding(context.Background(), BindingRunOptions{
		GoToolchain: tc28,
		Target:      spec,
		PkgPath:     "example.com/pkg",
		ObjDir:      "/tmp/obj",
		GoFiles:     []string{"a.go"},
		Mode:        BindingModeAuto,
		Runner:      runnerFallback,
	})
	if err != nil {
		t.Fatalf("RunCgoBinding fallback failed: %v", err)
	}
	if r2.UsedBindingFlag || !r2.FallbackClassic || slices.Contains(r2.Args, "-binding") || attempt != 2 {
		t.Fatalf("expected classic fallback after 2 attempts, got attempt=%d res=%+v", attempt, r2)
	}

	// Go 1.27 uses classic mode directly without trying `-binding`.
	tc27 := &toolchain.GoToolchain{GOROOT: "/go127", Version: "go1.27.4", Minor: 27, CgoTool: "/go127/pkg/tool/linux_amd64/cgo"}
	runner27 := &mockCommandRunner{
		fn: func(name string, args []string) ([]byte, []byte, error) {
			return nil, nil, nil
		},
	}
	r3, err := RunCgoBinding(context.Background(), BindingRunOptions{
		GoToolchain: tc27,
		Target:      spec,
		PkgPath:     "example.com/pkg",
		GoFiles:     []string{"a.go"},
		Mode:        BindingModeAuto,
		Runner:      runner27,
	})
	if err != nil {
		t.Fatalf("RunCgoBinding(go1.27) failed: %v", err)
	}
	if r3.UsedBindingFlag || r3.FallbackClassic || slices.Contains(r3.Args, "-binding") {
		t.Fatalf("expected direct classic mode on Go 1.27, got %+v", r3)
	}
}

func TestCgoHashDeterminismAndConcurrencyRace(t *testing.T) {
	specLinux, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	specWin, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	pkgFiles := map[string]string{
		"a.go": `package racepkg

/*
#include <stdlib.h>
#cgo CFLAGS: -O2
#cgo LDFLAGS: -lm
#cgo nocallback abs
*/
import "C"

func A(x C.int) C.int { return C.abs(x) }
`,
		"b.go": `package racepkg

/*
#include <unistd.h>
*/
import "C"
import "unsafe"

func B(fd C.int, buf []byte) (C.ssize_t, error) {
	return C.write(fd, unsafe.Pointer(&buf[0]), C.size_t(len(buf)))
}
`,
	}

	fset, files, sources := parsePackageForTest(t, specLinux, pkgFiles)

	// Capture original formatted AST before concurrent processing to prove zero mutation.
	var origA bytes.Buffer
	if err := format.Node(&origA, fset, files[0].AST); err != nil {
		t.Fatalf("format origA: %v", err)
	}

	// Reversed file slice order must produce identical CgoHash.
	reversed := []*parser.ParsedFile{files[1], files[0]}
	resForward, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/racepkg",
		Target:  specLinux,
		Fset:    fset,
		Sources: sources,
	})
	if err != nil {
		t.Fatalf("Process forward failed: %v", err)
	}
	assertNoErrors(t, resForward.Diagnostics)
	if !strings.Contains(string(resForward.RewrittenFiles[1].Content), "return _Cfunc_write_errno(") {
		t.Fatalf("expected direct two-result return errno rewrite in b.go:\n%s", resForward.RewrittenFiles[1].Content)
	}

	resReverse, err := Process(context.Background(), reversed, Options{
		PkgPath: "example.com/racepkg",
		Target:  specLinux,
		Fset:    fset,
		Sources: sources,
	})
	if err != nil {
		t.Fatalf("Process reverse failed: %v", err)
	}
	if resForward.CgoHash != resReverse.CgoHash {
		t.Fatalf("CgoHash must be order-independent: forward=%x reverse=%x", resForward.CgoHash, resReverse.CgoHash)
	}

	// Different target MUST produce a different CgoHash.
	resWin, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/racepkg",
		Target:  specWin,
		Fset:    fset,
		Sources: sources,
	})
	if err != nil {
		t.Fatalf("Process windows failed: %v", err)
	}
	if resWin.CgoHash == resForward.CgoHash {
		t.Fatalf("expected different CgoHash across linux/amd64 vs windows/amd64")
	}

	// 16 concurrent goroutines processing the exact same shared []*parser.ParsedFile.
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	hashes := make([][32]byte, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r, err := Process(context.Background(), files, Options{
				PkgPath: "example.com/racepkg",
				Target:  specLinux,
				Fset:    fset,
				Sources: sources,
			})
			if err != nil {
				errs <- err
				return
			}
			hashes[idx] = r.CgoHash
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Process error: %v", err)
	}
	for i, h := range hashes {
		if h != resForward.CgoHash {
			t.Fatalf("worker %d hash %x != expected %x", i, h, resForward.CgoHash)
		}
	}

	// Verify original input AST was NEVER mutated.
	var afterA bytes.Buffer
	if err := format.Node(&afterA, fset, files[0].AST); err != nil {
		t.Fatalf("format afterA: %v", err)
	}
	if !bytes.Equal(origA.Bytes(), afterA.Bytes()) {
		t.Fatalf("input AST was mutated during Process!\nBEFORE:\n%s\nAFTER:\n%s", origA.String(), afterA.String())
	}
}

func TestVariadicNoCFenceAndRunnerWrappers(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	src := `package extra

/*
#include <stdio.h>
#cgo llgo CFLAGS: ${pkg-config --cflags zlib}
extern int setjmp(void *env);
*/
import "C"

func UseVariadicAndSetjmp(fmtStr *C.char, env *C.void) C.int {
	_ = C.printf(fmtStr, C.int(1))
	return C.setjmp(env)
}
`
	runner := &mockCommandRunner{
		fn: func(name string, args []string) ([]byte, []byte, error) {
			switch {
			case strings.Contains(name, "pkg-config"):
				return []byte("-I/opt/zlib/include"), nil, nil
			case strings.Contains(name, "clang"):
				return []byte("extern int probed_fn(int x);\n"), nil, nil
			default:
				return []byte("-L/opt/llvm/lib"), nil, nil
			}
		},
	}

	execFlags := &ExecFlagResolver{
		Native: &toolchain.NativeToolchain{LLVMConfig: "/opt/llvm/bin/llvm-config", Clang: "/opt/llvm/bin/clang", SDKPath: "/SDK"},
		Runner: runner,
	}
	clangProbe := &ClangHeaderProbe{
		Native: execFlags.Native,
		Runner: runner,
	}

	fset, files, sources := parsePackageForTest(t, spec, map[string]string{"extra.go": src})
	res, err := Process(context.Background(), files, Options{
		PkgPath:      "example.com/extra",
		Target:       spec,
		Fset:         fset,
		Sources:      sources,
		FlagResolver: execFlags,
		HeaderProbe:  clangProbe,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	assertNoErrors(t, res.Diagnostics)

	if !slices.Contains(res.Flags.CFLAGS, "-I/opt/zlib/include") {
		t.Fatalf("expected inline ${pkg-config} flag in CFLAGS, got %v", res.Flags.CFLAGS)
	}
	gt := string(res.GeneratedGoFile.Content)
	if !strings.Contains(gt, "__llgo_va_list ...any") {
		t.Fatalf("expected variadic __llgo_va_list ...any on _Cfunc_printf:\n%s", gt)
	}
	if strings.Contains(gt, "//llgo:link _Cfunc_setjmp C.setjmp\n//llgo:nonblocking") {
		t.Fatalf("returns_twice function setjmp must never be marked //llgo:nonblocking:\n%s", gt)
	}
	var foundSetjmp, foundPrintf bool
	for _, b := range res.Bindings {
		if b.LocalSym == "_Cfunc_setjmp" {
			foundSetjmp = true
			if !b.NoCFence {
				t.Fatalf("expected setjmp NoCFence=true: %+v", b)
			}
		}
		if b.LocalSym == "_Cfunc_printf" {
			foundPrintf = true
			if !b.Variadic {
				t.Fatalf("expected printf Variadic=true: %+v", b)
			}
		}
	}
	if !foundSetjmp || !foundPrintf {
		t.Fatalf("missing setjmp/printf bindings: %+v", res.Bindings)
	}
	assertValidGoAndDirectives(t, spec, res.RewrittenFiles[0])
	assertValidGoAndDirectives(t, spec, *res.GeneratedGoFile)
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

func TestHelperDumpEnv(t *testing.T) {
	if os.Getenv("LLGO_TEST_DUMP_ENV") != "1" {
		return
	}
	for _, k := range []string{"PATH", "GOOS", "CGO_ENABLED", "CGO_CFLAGS"} {
		fmt.Fprintf(os.Stdout, "%s=%s\n", k, os.Getenv(k))
	}
}

func TestExecCommandRunnerPreservesEnv(t *testing.T) {
	merged := mergeEnv(
		[]string{"PATH=/usr/bin", "HOME=/home/test", "GOOS=darwin"},
		[]string{"GOOS=linux", "CGO_ENABLED=1"},
	)
	if !slices.Contains(merged, "PATH=/usr/bin") || !slices.Contains(merged, "HOME=/home/test") {
		t.Fatalf("mergeEnv dropped inherited variables: %v", merged)
	}
	if !slices.Contains(merged, "GOOS=linux") || slices.Contains(merged, "GOOS=darwin") {
		t.Fatalf("mergeEnv did not replace overridden GOOS: %v", merged)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	stdout, stderr, err := (ExecCommandRunner{}).Run(
		context.Background(),
		"",
		[]string{"LLGO_TEST_DUMP_ENV=1", "GOOS=linux", "CGO_ENABLED=1", "CGO_CFLAGS=-O2"},
		exe,
		"-test.run=^TestHelperDumpEnv$",
	)
	if err != nil {
		t.Fatalf("ExecCommandRunner.Run failed: %v\nstderr=%s", err, stderr)
	}
	out := string(stdout)
	if wantPath := os.Getenv("PATH"); wantPath != "" && !strings.Contains(out, "PATH="+wantPath+"\n") {
		t.Fatalf("expected inherited PATH=%q in child env, got:\n%s", wantPath, out)
	}
	for _, want := range []string{"GOOS=linux\n", "CGO_ENABLED=1\n", "CGO_CFLAGS=-O2\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected override %q in child env, got:\n%s", want, out)
		}
	}
}

func TestCgoEnvQuotingAndFlagSmugglingRejection(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	// Attack vector: quoted whitespace smuggling in LDFLAGS and CFLAGS MUST be rejected.
	attackSrc := `package smuggle

// #cgo LDFLAGS: "-lm -Wl,--plugin=/tmp/evil.so" -lpthread
// #cgo CFLAGS: "-I/tmp -fplugin=/tmp/evil.so" -O2
import "C"
`
	fset, files, sources := parsePackageForTest(t, spec, map[string]string{"smuggle.go": attackSrc})
	res, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/smuggle",
		Target:  spec,
		Fset:    fset,
		Sources: sources,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	if !slices.Equal(res.Flags.LDFLAGS, []string{"-lpthread"}) {
		t.Fatalf("smuggled LDFLAGS must be rejected leaving [-lpthread], got %v", res.Flags.LDFLAGS)
	}
	if !slices.Equal(res.Flags.CFLAGS, []string{"-O2"}) {
		t.Fatalf("smuggled CFLAGS must be rejected leaving [-O2], got %v", res.Flags.CFLAGS)
	}
	secErrs := 0
	for _, d := range res.Diagnostics {
		if d.Code == "LLGO0150" && d.IsError() {
			secErrs++
		}
	}
	if secErrs < 2 {
		t.Fatalf("expected >= 2 LLGO0150 smuggling diagnostics, got %+v", res.Diagnostics)
	}

	// Legitimate -DMSG="a b" must pass sanitization and be safely single-quoted in CGO_CFLAGS.
	validSrc := `package defines

// #cgo CFLAGS: '-DMSG="a b"' -O2
import "C"
`
	fset2, files2, sources2 := parsePackageForTest(t, spec, map[string]string{"def.go": validSrc})
	res2, err := Process(context.Background(), files2, Options{
		PkgPath: "example.com/defines",
		Target:  spec,
		Fset:    fset2,
		Sources: sources2,
	})
	if err != nil {
		t.Fatalf("Process defines failed: %v", err)
	}
	assertNoErrors(t, res2.Diagnostics)
	if !slices.Equal(res2.Flags.CFLAGS, []string{`-DMSG="a b"`, "-O2"}) {
		t.Fatalf("CFLAGS = %#v, want [-DMSG=\"a b\" -O2]", res2.Flags.CFLAGS)
	}

	env, err := buildCgoEnv(spec, res2.Flags)
	if err != nil {
		t.Fatalf("buildCgoEnv failed: %v", err)
	}
	wantEnv := `CGO_CFLAGS='-DMSG="a b"' -O2`
	if !slices.Contains(env, wantEnv) {
		t.Fatalf("expected quoted %q in env, got %v", wantEnv, env)
	}

	// Token containing both single and double quotes cannot be quoted for cmd/go and must fail.
	if _, err := joinQuotedCgoFlags([]string{`-DBAD='a' "b"`}); err == nil {
		t.Fatal("expected error when flag contains both single and double quotes")
	}
}

func TestCompilerFlagsRejectDriverPassthrough(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	src := `package wflags

// #cgo CFLAGS: -Wl,--dynamic-linker=/x -Wp,-MD,out.d -Wa,--execstack -Wall -Wextra
// #cgo CPPFLAGS: -Wp,-imacros,evil.h -DGOOD=1
import "C"
`
	fset, files, sources := parsePackageForTest(t, spec, map[string]string{"wflags.go": src})
	res, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/wflags",
		Target:  spec,
		Fset:    fset,
		Sources: sources,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	if !slices.Equal(res.Flags.CFLAGS, []string{"-Wall", "-Wextra"}) {
		t.Fatalf("expected only [-Wall -Wextra] in CFLAGS, got %v", res.Flags.CFLAGS)
	}
	if !slices.Equal(res.Flags.CPPFLAGS, []string{"-DGOOD=1"}) {
		t.Fatalf("expected only [-DGOOD=1] in CPPFLAGS, got %v", res.Flags.CPPFLAGS)
	}
	rejected := 0
	for _, d := range res.Diagnostics {
		if d.Code == "LLGO0150" && d.IsError() {
			rejected++
		}
	}
	if rejected != 4 {
		t.Fatalf("expected 4 LLGO0150 diagnostics for -Wl,/-Wp,/-Wa,, got %d: %+v", rejected, res.Diagnostics)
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

func TestRewriteCgo1GoUnusedAndChainedTemps(t *testing.T) {
	src := []byte(`package elide

func Cases(p *int32) (int32, int32, int32) {
	// Unused temp with side effect must NOT be dropped.
	a := func() int32 {
		_cgo0 := sideEffect()
		_cgo1 := p
		_cgoCheckPointer(_cgo1, _cgo0)
		return _Cfunc_one(_cgo1)
	}()
	// Chained temps where each binding is evaluated exactly once MUST elide recursively.
	b := func() int32 {
		_cgo0 := f()
		_cgo1 := g(_cgo0)
		_cgoCheckPointer(_cgo1, nil)
		return _Cfunc_one(_cgo1)
	}()
	// Chained temp referenced both directly and via _cgo1 (2 total uses) must NOT elide.
	c := func() int32 {
		_cgo0 := f()
		_cgo1 := g(_cgo0)
		_cgoCheckPointer(_cgo1, nil)
		return _Cfunc_two(_cgo0, _cgo1)
	}()
	return a, b, c
}
`)
	rewritten, elided, err := RewriteCgo1Go(token.NewFileSet(), "elide.cgo1.go", src)
	if err != nil {
		t.Fatalf("RewriteCgo1Go failed: %v", err)
	}
	if elided != 1 {
		t.Fatalf("elided = %d, want 1\n--- OUTPUT ---\n%s", elided, rewritten)
	}
	out := string(rewritten)
	if !strings.Contains(out, "_cgo0 := sideEffect()") {
		t.Fatalf("unused temp sideEffect() was wrongly dropped:\n%s", out)
	}
	if !strings.Contains(out, "b := _Cfunc_one(g(f()))") {
		t.Fatalf("chained temps did not substitute recursively:\n%s", out)
	}
	if !strings.Contains(out, "_Cfunc_two(_cgo0, _cgo1)") {
		t.Fatalf("multi-use chained temp closure was wrongly elided:\n%s", out)
	}
	if _, err := goparser.ParseFile(token.NewFileSet(), "elide.cgo1.go", rewritten, goparser.ParseComments); err != nil {
		t.Fatalf("rewritten file failed go/parser: %v", err)
	}
}

func TestFlagDiagnosticsSourceSpansAndInlinePkgConfigSanitization(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	// Line 1: package spancheck
	// Line 2: (blank)
	// Line 3: // #cgo CFLAGS: -O2
	// Line 4: // #cgo CFLAGS: -Wl,--dynamic-linker=/x
	// Line 5: // #cgo pkg-config: --evil-flag mylib
	// Line 6: // #cgo llgo CFLAGS: ${pkg-config --bad-opt zlib}
	// Line 7: import "C"
	src := "package spancheck\n\n// #cgo CFLAGS: -O2\n// #cgo CFLAGS: -Wl,--dynamic-linker=/x\n// #cgo pkg-config: --evil-flag mylib\n// #cgo llgo CFLAGS: ${pkg-config --bad-opt zlib}\nimport \"C\"\n"

	fset, files, sources := parsePackageForTest(t, spec, map[string]string{"spans.go": src})
	resolver := &mockFlagResolver{
		pkgHandler: func(args []string) ([]string, error) {
			return nil, errors.New("package mylib not found")
		},
	}
	res, err := Process(context.Background(), files, Options{
		PkgPath:      "example.com/spancheck",
		Target:       spec,
		Fset:         fset,
		Sources:      sources,
		FlagResolver: resolver,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}

	var sawLine4, sawLine5BadFlag, sawLine5Err, sawLine6Inline bool
	for _, d := range res.Diagnostics {
		if d.Span.File != "spans.go" || d.Span.Line <= 1 {
			t.Errorf("diagnostic missing exact file:line span: %+v", d)
		}
		switch {
		case d.Code == "LLGO0150" && d.Span.Line == 4 && strings.Contains(d.Message, "-Wl,--dynamic-linker"):
			sawLine4 = true
		case d.Code == "LLGO0150" && d.Span.Line == 5 && strings.Contains(d.Message, "--evil-flag"):
			sawLine5BadFlag = true
		case d.Code == "LLGO0152" && d.Span.Line == 5 && strings.Contains(d.Message, "mylib"):
			sawLine5Err = true
		case d.Code == "LLGO0150" && d.Span.Line == 6 && strings.Contains(d.Message, "--bad-opt"):
			sawLine6Inline = true
		}
	}
	if !sawLine4 || !sawLine5BadFlag || !sawLine5Err || !sawLine6Inline {
		t.Fatalf("missing expected line-accurate diagnostics (l4=%v l5flag=%v l5err=%v l6=%v): %+v",
			sawLine4, sawLine5BadFlag, sawLine5Err, sawLine6Inline, res.Diagnostics)
	}
	// Inline ${pkg-config --bad-opt zlib} must be blocked before calling resolver.
	for _, call := range resolver.pkgCalls {
		if slices.Contains(call, "--bad-opt") || slices.Contains(call, "zlib") {
			t.Fatalf("unsafe inline ${pkg-config} reached resolver: %v", call)
		}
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
