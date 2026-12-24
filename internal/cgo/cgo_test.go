package cgo

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/format"
	"go/importer"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"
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
