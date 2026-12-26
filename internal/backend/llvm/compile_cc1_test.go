package llvm

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestParseCC1ProbeOutput(t *testing.T) {
	validStderr := `Homebrew clang version 22.1.8
Target: aarch64-apple-macosx
 (in-process)
 "/opt/llvm/bin/clang-22" "-cc1" "-triple" "arm64-apple-macosx" "-O2" "-emit-obj" "-main-file-name" "-" "-fdebug-compilation-dir=/old/dir" "-fcoverage-compilation-dir=/old/dir" "-o" "` + cc1OutSentinel + `" "-x" "ir" "-"
`
	tmpl, ok := parseCC1ProbeOutput(validStderr, "/tmp/custom")
	if !ok || !tmpl.Valid {
		t.Fatalf("expected valid cc1 template, got ok=%v tmpl=%+v", ok, tmpl)
	}
	if tmpl.Exe != "/opt/llvm/bin/clang-22" {
		t.Fatalf("Exe = %q", tmpl.Exe)
	}
	if tmpl.Args[tmpl.OutIdx] != cc1OutSentinel {
		t.Fatalf("OutIdx %d does not point to sentinel", tmpl.OutIdx)
	}
	if tmpl.DebugDirIdx < 0 || tmpl.CovDirIdx < 0 {
		t.Fatalf("expected debug/cov dir indices, got debug=%d cov=%d", tmpl.DebugDirIdx, tmpl.CovDirIdx)
	}
	inst := instantiateCC1Args(tmpl, "/out/test.o")
	if inst[tmpl.OutIdx] != "/out/test.o" {
		t.Fatalf("instantiated OutIdx = %q, want /out/test.o", inst[tmpl.OutIdx])
	}
	if tmpl.Args[tmpl.OutIdx] != cc1OutSentinel {
		t.Fatal("instantiateCC1Args mutated template slice")
	}

	rejectCases := []struct {
		name   string
		stderr string
	}{
		{"empty", "clang version 22.0.0\n"},
		{"unclosed_quote", `"/bin/clang" "-cc1` + "\n"},
		{"two_commands", "\"/bin/clang\" \"-cc1\" \"-o\" \"" + cc1OutSentinel + "\" \"-x\" \"ir\" \"-\"\n\"/bin/ld\" \"-o\" \"a.out\"\n"},
		{"not_cc1", `"/bin/clang" "-c" "-o" "` + cc1OutSentinel + `" "-x" "ir" "-"` + "\n"},
		{"missing_sentinel", `"/bin/clang" "-cc1" "-o" "other.o" "-x" "ir" "-"` + "\n"},
		{"duplicate_sentinel", `"/bin/clang" "-cc1" "-o" "` + cc1OutSentinel + `" "` + cc1OutSentinel + `" "-x" "ir" "-"` + "\n"},
		{"missing_x_ir", `"/bin/clang" "-cc1" "-o" "` + cc1OutSentinel + `" "-"` + "\n"},
		{"temp_path_arg", `"/bin/clang" "-cc1" "/tmp/driver-tmp.s" "-o" "` + cc1OutSentinel + `" "-x" "ir" "-"` + "\n"},
		{"custom_tmpdir_arg", `"/bin/clang" "-cc1" "/tmp/custom/tmp.s" "-o" "` + cc1OutSentinel + `" "-x" "ir" "-"` + "\n"},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := parseCC1ProbeOutput(tc.stderr, "/tmp/custom"); ok {
				t.Fatalf("expected parseCC1ProbeOutput to reject %s", tc.name)
			}
		})
	}
}

func TestDirectCC1MatchesClangDriverByteForByteAndCachesOnDisk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("direct -cc1 fast path is Unix-only")
	}
	cacheDir := t.TempDir()
	tmpDir := t.TempDir()
	t.Setenv("LLGO_CACHE", cacheDir)

	b, err := New(Config{TempDir: tmpDir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer b.Close()
	if b.ClangPath() == "" {
		t.Skip("clang not found on PATH")
	}

	// Build a non-trivial CGU with a loop and external call.
	cgu := lir.NewCGU("example.com/cc1eq", 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/cc1eq.Add",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}, {TypeID: i64}}, Results: []lir.TypeID{i64}},
	})
	blk := fn.AddBlock()
	p0 := fn.AddValue(blk, lir.OpParam, i64, 0, "")
	p1 := fn.AddValue(blk, lir.OpParam, i64, 1, "")
	s := fn.AddValue(blk, lir.OpIAdd, i64, 0, "", p0, p1)
	fn.SetBlock(blk, lir.BlockRet, []ssa.ValueID{s}, nil)

	cases := []struct {
		name string
		opts backend.Options
	}{
		{
			name: "host_O0_obj",
			opts: backend.Options{Target: &target.Spec{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, OptLevel: backend.OptO0, EmitObject: true},
		},
		{
			name: "host_O2_obj_bc",
			opts: backend.Options{Target: &target.Spec{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, OptLevel: backend.OptO2, EmitObject: true, EmitBitcode: true},
		},
		{
			name: "host_O2_debug",
			opts: backend.Options{Target: &target.Spec{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, OptLevel: backend.OptO2, DebugInfo: true, EmitObject: true},
		},
		{
			name: "linux_amd64_O2_obj",
			opts: backend.Options{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, OptLevel: backend.OptO2, EmitObject: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt, err := resolveTarget(tc.opts.Target, 8)
			if err != nil {
				t.Fatalf("resolveTarget: %v", err)
			}
			irText, err := emitModuleIR(cgu, rt, tc.opts, b.useLegacyNoCapture(), nil)
			if err != nil {
				t.Fatalf("emitModuleIR: %v", err)
			}
			baseArgs, err := b.buildClangBaseArgs(rt, tc.opts)
			if err != nil {
				t.Fatalf("buildClangBaseArgs: %v", err)
			}
			if !b.canUseDirectCC1(tc.opts) {
				t.Fatalf("expected direct -cc1 eligible for %s", tc.name)
			}

			// Probe synchronously and store so compileArtifact takes the direct -cc1 path.
			if tc.opts.EmitObject {
				tmpl := b.probeCC1Template(baseArgs, false)
				if !tmpl.Valid {
					t.Fatalf("probeCC1Template(obj) failed for %s", tc.name)
				}
				b.storeCC1Template(cc1CacheKey(baseArgs, false), tmpl)
			}
			if tc.opts.EmitBitcode {
				tmpl := b.probeCC1Template(baseArgs, true)
				if !tmpl.Valid {
					t.Fatalf("probeCC1Template(bc) failed for %s", tc.name)
				}
				b.storeCC1Template(cc1CacheKey(baseArgs, true), tmpl)
			}

			outCC1, err := b.CompileCGU(cgu, tc.opts)
			if err != nil {
				t.Fatalf("CompileCGU(cc1): %v", err)
			}

			// Force normal clang driver path and compare byte-for-byte!
			outDir := t.TempDir()
			if tc.opts.EmitObject {
				drvObjPath := filepath.Join(outDir, "drv.o")
				if err := b.runCommand(b.clangPath, driverArgsForArtifact(baseArgs, false, drvObjPath), irText); err != nil {
					t.Fatalf("driver obj compile: %v", err)
				}
				drvObj, err := os.ReadFile(drvObjPath)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(outCC1.Object, drvObj) {
					t.Fatalf("%s: direct -cc1 object (%d B) != driver object (%d B)", tc.name, len(outCC1.Object), len(drvObj))
				}
			}
			if tc.opts.EmitBitcode {
				drvBCPath := filepath.Join(outDir, "drv.bc")
				if err := b.runCommand(b.clangPath, driverArgsForArtifact(baseArgs, true, drvBCPath), irText); err != nil {
					t.Fatalf("driver bc compile: %v", err)
				}
				drvBC, err := os.ReadFile(drvBCPath)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(outCC1.Bitcode, drvBC) {
					t.Fatalf("%s: direct -cc1 bitcode (%d B) != driver bitcode (%d B)", tc.name, len(outCC1.Bitcode), len(drvBC))
				}
			}
		})
	}

	// Verify unsupported configs fall back cleanly.
	if b.canUseDirectCC1(backend.Options{Race: true}) || b.canUseDirectCC1(backend.Options{ASan: true}) || b.canUseDirectCC1(backend.Options{LLVMPGO: "generate"}) {
		t.Fatal("Race/ASan/PGO must not use direct -cc1 fast path")
	}

	// Verify disk probe cache file was populated in LLGO_CACHE and zero files leaked in TempDir.
	probeFile := filepath.Join(cacheDir, clangProbeCacheName)
	if _, err := os.Stat(probeFile); err != nil {
		t.Fatalf("expected disk probe cache file %q: %v", probeFile, err)
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("expected 0 leaked files in Config.TempDir, got %d (err=%v)", len(entries), err)
	}

	// Clear in-memory cache and open a fresh Backend: it must load version and -cc1 templates from disk!
	memClangProbeMu.Lock()
	clear(memClangProbes)
	memClangProbeMu.Unlock()

	b2, err := New(Config{TempDir: tmpDir})
	if err != nil {
		t.Fatalf("New(2): %v", err)
	}
	defer b2.Close()
	if b2.ClangVersion() != b.ClangVersion() {
		t.Fatalf("disk cached version %q != %q", b2.ClangVersion(), b.ClangVersion())
	}
	if len(b2.cc1Cache) == 0 {
		t.Fatal("expected second Backend to load cached -cc1 templates from disk")
	}

	// Verify small wrapper scripts bypass disk/memory stat caching cleanly.
	scriptPath := filepath.Join(t.TempDir(), "tiny-clang.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho 'clang version 22.0.0'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := statClangIdentity(scriptPath); ok {
		t.Fatal("expected tiny wrapper script to bypass statClangIdentity")
	}
	if _, ok := statClangIdentity("/nonexistent/llgo-clang-path"); ok {
		t.Fatal("expected nonexistent path to fail statClangIdentity")
	}

	// Verify stale/missing -cc1 executable automatically invalidates cache and falls back to clang driver.
	rt, err := resolveTarget(&target.Spec{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, 8)
	if err != nil {
		t.Fatal(err)
	}
	opts := backend.Options{Target: &target.Spec{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, OptLevel: backend.OptO2, EmitObject: true}
	baseArgs, err := b2.buildClangBaseArgs(rt, opts)
	if err != nil {
		t.Fatal(err)
	}
	key := cc1CacheKey(baseArgs, false)
	b2.storeCC1Template(key, cc1Template{
		Exe:         "/nonexistent/missing-cc1-bin",
		Args:        []string{"-cc1", "-o", cc1OutSentinel, "-x", "ir", "-"},
		OutIdx:      2,
		DebugDirIdx: -1,
		CovDirIdx:   -1,
		Valid:       true,
	})
	fallbackOut, err := b2.CompileCGU(cgu, opts)
	if err != nil || len(fallbackOut.Object) == 0 {
		t.Fatalf("expected automatic driver fallback when cached -cc1 binary disappears: err=%v len=%d", err, len(fallbackOut.Object))
	}

	// Verify Apple-style synchronous probe path works cleanly.
	bApple := &Backend{
		clangPath:    b.clangPath,
		clangVersion: b.clangVersion,
		clangMajor:   b.clangMajor,
		clangIsApple: true,
		tempDir:      tmpDir,
	}
	defer bApple.Close()
	if tmpl, ok := bApple.lookupOrProbeCC1(baseArgs, false); !ok || !tmpl.Valid {
		t.Fatalf("expected synchronous probe to succeed, got ok=%v tmpl=%+v", ok, tmpl)
	}
}

// SetProbeWellKnownWindowsClangForTest overrides well-known Windows clang
// probing for the duration of t so no-clang tests do not rely on PATH hacks.
func SetProbeWellKnownWindowsClangForTest(t *testing.T, enabled bool) {
	t.Helper()
	prev := probeWellKnownWindowsClang
	probeWellKnownWindowsClang = enabled
	t.Cleanup(func() { probeWellKnownWindowsClang = prev })
}

func TestWindowsDefaultPersonalityIsItaniumCompatible(t *testing.T) {
	cases := []struct {
		spec     *target.Spec
		addrSize int64
	}{
		{&target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"}, 8},
		{&target.Spec{GOOS: "windows", GOARCH: "arm64", Triple: "aarch64-pc-windows-msvc"}, 8},
		{&target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i686-pc-windows-msvc"}, 4},
		{&target.Spec{GOOS: "linux", GOARCH: "amd64"}, 8},
		{&target.Spec{GOOS: "darwin", GOARCH: "arm64"}, 8},
	}
	for _, tc := range cases {
		rt, err := resolveTarget(tc.spec, tc.addrSize)
		if err != nil {
			t.Fatalf("resolveTarget(%+v): %v", tc.spec, err)
		}
		if rt.defaultPersonality == "__C_specific_handler" {
			t.Fatalf("resolveTarget(%+v) chose WinEH personality __C_specific_handler which is incompatible with Itanium landingpad IR", tc.spec)
		}
		if rt.defaultPersonality != "__gxx_personality_v0" {
			t.Fatalf("resolveTarget(%+v) defaultPersonality = %q, want __gxx_personality_v0", tc.spec, rt.defaultPersonality)
		}
	}
}

func TestExtractFuncIRAndSupportsIR21Alignment(t *testing.T) {
	ir := strings.Join([]string{
		`@.decoy = private constant [32 x i8] c"define i64 @f() { ret i64 99 }\00"`,
		`define i64 @caller() { %v = call i64 @f() ret i64 %v }`,
		`define i64 @my_f() { ret i64 7 }`,
		`define i64 @f() { ret i64 0 }`,
		`define { i64, i1 } @"runtime.pairRet"(i64 %x) {`,
		`entry:`,
		`  %r = insertvalue { i64, i1 } zeroinitializer, i64 %x, 0`,
		`  ret { i64, i1 } %r`,
		`}`,
		`define void @structParam({ i32, i32 } %s, ptr captures(none) %p) "target-features"="+a,{b}" {`,
		`entry:`,
		`  ret void`,
		`}`,
		`define { i64, i1 } @singleLineBoth({ i32, i32 } %s) { ret { i64, i1 } zeroinitializer }`,
		`define void @"runtime.multi"(ptr %p) {`,
		`entry:`,
		`  ; comment with } brace`,
		`  call void asm sideeffect "nop ; }", ""()`,
		`  ret void`,
		`}`,
		`define void @tail() { ret void }`,
		``,
	}, "\n")

	if got := ExtractFuncIR(ir, "f"); got != "define i64 @f() { ret i64 0 }\n" {
		t.Fatalf("ExtractFuncIR(f) = %q, want exact single-line def", got)
	}
	pairRet := ExtractFuncIR(ir, "runtime.pairRet")
	if !strings.HasPrefix(pairRet, `define { i64, i1 } @"runtime.pairRet"(`) || !strings.Contains(pairRet, "insertvalue { i64, i1 }") || !strings.HasSuffix(pairRet, "\n}\n") || strings.Contains(pairRet, "@structParam") {
		t.Fatalf("ExtractFuncIR(runtime.pairRet) = %q", pairRet)
	}
	structParam := ExtractFuncIR(ir, "structParam")
	if !strings.HasPrefix(structParam, "define void @structParam({ i32, i32 } %s") || !strings.Contains(structParam, "ret void") || !strings.HasSuffix(structParam, "\n}\n") || strings.Contains(structParam, "@singleLineBoth") {
		t.Fatalf("ExtractFuncIR(structParam) = %q", structParam)
	}
	both := ExtractFuncIR(ir, "singleLineBoth")
	if both != "define { i64, i1 } @singleLineBoth({ i32, i32 } %s) { ret { i64, i1 } zeroinitializer }\n" {
		t.Fatalf("ExtractFuncIR(singleLineBoth) = %q", both)
	}
	multi := ExtractFuncIR(ir, "runtime.multi")
	if !strings.HasPrefix(multi, `define void @"runtime.multi"(`) || !strings.HasSuffix(multi, "\n}\n") || strings.Contains(multi, "@tail") {
		t.Fatalf("ExtractFuncIR(runtime.multi) = %q", multi)
	}
	if got := ExtractFuncIR(ir, "missing"); got != "" {
		t.Fatalf("ExtractFuncIR(missing) = %q, want empty", got)
	}

	// SupportsIR21Clang and useLegacyNoCapture must stay aligned for all cases,
	// including unparseable major==0 and Apple clang.
	cases := []struct {
		name      string
		b         *Backend
		wantIR21  bool
		wantLegNC bool
	}{
		{"no_clang", &Backend{}, false, false},
		{"unparsed_major_0", &Backend{clangPath: "/bin/clang", clangMajor: 0}, false, true},
		{"llvm_20", &Backend{clangPath: "/bin/clang", clangMajor: 20}, false, true},
		{"apple_clang_21", &Backend{clangPath: "/usr/bin/clang", clangMajor: 21, clangIsApple: true}, false, true},
		{"llvm_21", &Backend{clangPath: "/bin/clang", clangMajor: 21}, true, false},
		{"llvm_23", &Backend{clangPath: "/bin/clang", clangMajor: 23}, true, false},
	}
	for _, tc := range cases {
		if got := tc.b.SupportsIR21Clang(); got != tc.wantIR21 {
			t.Errorf("%s: SupportsIR21Clang()=%v, want %v", tc.name, got, tc.wantIR21)
		}
		if got := tc.b.useLegacyNoCapture(); got != tc.wantLegNC {
			t.Errorf("%s: useLegacyNoCapture()=%v, want %v", tc.name, got, tc.wantLegNC)
		}
	}
}

func TestCompileIRToAsm(t *testing.T) {
	// Verify configureCompileAsmProc wires process-group isolation on Unix.
	cmd := exec.CommandContext(t.Context(), "true")
	configureCompileAsmProc(cmd)
	if runtime.GOOS != "windows" && (cmd.SysProcAttr == nil || cmd.Cancel == nil) {
		t.Fatalf("expected Unix process-group SysProcAttr and Cancel hook on %s", runtime.GOOS)
	}

	b, err := New(Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer b.Close()
	if !b.SupportsIR21Clang() {
		t.Skipf("skipping clang CompileIRToAsm check (clang=%q ver=%q major=%d)", b.ClangPath(), b.ClangVersion(), b.ClangMajorVersion())
	}
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := b.CompileIRToAsm(canceledCtx, "define i64 @f() { ret i64 0 }\n", backend.Options{OptLevel: backend.OptO2}); err == nil {
		t.Fatal("expected error for canceled context")
	}

	ctx, cancel2 := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel2()
	asm, stderr, err := b.CompileIRToAsm(ctx, "define i64 @llgo_test_zero() { ret i64 0 }\n", backend.Options{OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("CompileIRToAsm failed: %v\n%s", err, stderr)
	}
	if !strings.Contains(asm, "llgo_test_zero") {
		t.Fatalf("expected llgo_test_zero symbol in asm output:\n%s", asm)
	}
}
