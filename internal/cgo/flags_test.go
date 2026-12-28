package cgo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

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

	// Security sanitizer must reject dangerous and driver passthrough flags while preserving safe ones.
	badSrc := `package badflags

// #cgo CFLAGS: -fplugin=evil.so @resp.txt -Wl,--dynamic-linker=/x -Wp,-MD,out.d -Wa,--execstack -DGOOD=1 -Wall -Wextra
// #cgo CPPFLAGS: -Wp,-imacros,evil.h -DGOOD=1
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
	if errCodes < 7 {
		t.Fatalf("expected >= 7 LLGO0150 security diagnostics, got %d: %+v", errCodes, resBad.Diagnostics)
	}
	if !slices.Equal(resBad.Flags.CFLAGS, []string{"-DGOOD=1", "-Wall", "-Wextra"}) {
		t.Fatalf("expected unsafe CFLAGS stripped leaving [-DGOOD=1 -Wall -Wextra], got %v", resBad.Flags.CFLAGS)
	}
	if !slices.Equal(resBad.Flags.CPPFLAGS, []string{"-DGOOD=1"}) {
		t.Fatalf("expected unsafe CPPFLAGS stripped leaving [-DGOOD=1], got %v", resBad.Flags.CPPFLAGS)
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

	if !slices.Contains(res.Flags.CFLAGS, "-I/llvm/include") || slices.Contains(res.Flags.CFLAGS, "-I/opt/sqlite/include") {
		t.Fatalf("unexpected CFLAGS (pkg-config --cflags must feed CPPFLAGS, not CFLAGS): %v", res.Flags.CFLAGS)
	}
	if !slices.Contains(res.Flags.CPPFLAGS, "-I/opt/sqlite/include") || !slices.Contains(res.Flags.CPPFLAGS, "-D__STDC_CONSTANT_MACROS") {
		t.Fatalf("unexpected CPPFLAGS: %v", res.Flags.CPPFLAGS)
	}
	if !slices.Contains(res.Flags.CXXFLAGS, "-std=c++17") {
		t.Fatalf("unexpected CXXFLAGS: %v", res.Flags.CXXFLAGS)
	}
	if !slices.Contains(res.Flags.LDFLAGS, "-LIBPATH:C:/llvm/lib") || !slices.Contains(res.Flags.LDFLAGS, "LLVMCore.lib") || !slices.Contains(res.Flags.LDFLAGS, "-lsqlite3") {
		t.Fatalf("unexpected Windows-normalized LDFLAGS: %v", res.Flags.LDFLAGS)
	}
}

func TestVariadicAndNoCFenceBindings(t *testing.T) {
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
	resolver := &mockFlagResolver{
		pkgHandler: func(args []string) ([]string, error) {
			return []string{"-I/opt/zlib/include"}, nil
		},
	}

	fset, files, sources := parsePackageForTest(t, spec, map[string]string{"extra.go": src})
	res, err := Process(context.Background(), files, Options{
		PkgPath:      "example.com/extra",
		Target:       spec,
		Fset:         fset,
		Sources:      sources,
		FlagResolver: resolver,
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

func TestMergeEnvWindowsCaseInsensitive(t *testing.T) {
	base := []string{"Path=C:\\Windows", "cgo_enabled=0", "HOME=/u"}
	overrides := []string{"PATH=C:\\LLVM\\bin", "CGO_ENABLED=1", "GOOS=windows"}

	winMerged := mergeEnvForOS("windows", base, overrides)
	wantWin := []string{"PATH=C:\\LLVM\\bin", "CGO_ENABLED=1", "HOME=/u", "GOOS=windows"}
	if !slices.Equal(winMerged, wantWin) {
		t.Fatalf("mergeEnvForOS(windows) = %v, want %v", winMerged, wantWin)
	}

	linuxMerged := mergeEnvForOS("linux", base, overrides)
	if len(linuxMerged) != 6 {
		t.Fatalf("mergeEnvForOS(linux) should keep distinct-case keys separate, got %v", linuxMerged)
	}
}

func TestCgoFlagSmugglingRejection(t *testing.T) {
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

func TestPkgConfigCFlagsFeedCPPFLAGSNotCFLAGS(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	src := `package inih

// #cgo CPPFLAGS: -DFROM_CPP=1
// #cgo CFLAGS: -std=c11
// #cgo CXXFLAGS: -std=c++17
// #cgo pkg-config: INIReader
import "C"
`
	fset, files, sources := parsePackageForTest(t, spec, map[string]string{"inih.go": src})
	resolver := &mockFlagResolver{
		pkgHandler: func(args []string) ([]string, error) {
			if slices.Contains(args, "--cflags") {
				return []string{"-I/opt/inih/include", "-DINIH_MAGIC=7"}, nil
			}
			return []string{"-L/opt/inih/lib", "-lINIReader"}, nil
		},
	}

	res, err := Process(context.Background(), files, Options{
		PkgPath:      "example.com/inih",
		Target:       spec,
		Fset:         fset,
		Sources:      sources,
		FlagResolver: resolver,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	assertNoErrors(t, res.Diagnostics)

	wantCPP := []string{"-DFROM_CPP=1", "-I/opt/inih/include", "-DINIH_MAGIC=7"}
	if !slices.Equal(res.Flags.CPPFLAGS, wantCPP) {
		t.Fatalf("CPPFLAGS = %v, want %v", res.Flags.CPPFLAGS, wantCPP)
	}
	if !slices.Equal(res.Flags.CFLAGS, []string{"-std=c11"}) {
		t.Fatalf("CFLAGS = %v, want [-std=c11]", res.Flags.CFLAGS)
	}
	if !slices.Equal(res.Flags.CXXFLAGS, []string{"-std=c++17"}) {
		t.Fatalf("CXXFLAGS = %v, want [-std=c++17]", res.Flags.CXXFLAGS)
	}
	if !slices.Equal(res.Flags.LDFLAGS, []string{"-L/opt/inih/lib", "-lINIReader"}) {
		t.Fatalf("LDFLAGS = %v, want [-L/opt/inih/lib -lINIReader]", res.Flags.LDFLAGS)
	}
}
