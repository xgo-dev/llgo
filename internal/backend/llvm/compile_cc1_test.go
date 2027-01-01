package llvm

import (
	"bytes"
	"context"
	"debug/macho"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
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
	// Exercise the direct -cc1 fast path even when a sibling llc binary is
	// installed alongside clang (llc omits ELF .llvm_addrsig at -O0).
	b.llcPath = ""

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
			compat := irCompat{
				legacyNoCapture: b.useLegacyNoCapture(),
				enumNoOutline:   b.useEnumNoOutline(),
			}
			var irText string
			if tc.opts.EmitIR {
				irText, err = emitModuleIR(cgu, rt, tc.opts, compat, nil)
			} else {
				irText, err = emitModuleIRUnnamed(cgu, rt, tc.opts, compat, false, nil)
			}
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
				tmpl := b.probeCC1Template(baseArgs, false, false)
				if !tmpl.Valid {
					t.Fatalf("probeCC1Template(obj) failed for %s", tc.name)
				}
				b.storeCC1Template(cc1CacheKey(baseArgs, false, false), tmpl)
			}
			if tc.opts.EmitBitcode {
				tmpl := b.probeCC1Template(baseArgs, true, tc.opts.LTOThin)
				if !tmpl.Valid {
					t.Fatalf("probeCC1Template(bc) failed for %s", tc.name)
				}
				b.storeCC1Template(cc1CacheKey(baseArgs, true, tc.opts.LTOThin), tmpl)
			}

			outCC1, err := b.CompileCGU(cgu, tc.opts)
			if err != nil {
				t.Fatalf("CompileCGU(cc1): %v", err)
			}

			// Force normal clang driver path and compare byte-for-byte!
			outDir := t.TempDir()
			if tc.opts.EmitObject {
				drvObjPath := filepath.Join(outDir, "drv.o")
				if err := b.runCommand(b.clangPath, driverArgsForArtifact(baseArgs, false, false, drvObjPath), irText); err != nil {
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
				if err := b.runCommand(b.clangPath, driverArgsForArtifact(baseArgs, true, tc.opts.LTOThin, drvBCPath), irText); err != nil {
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
	key := cc1CacheKey(baseArgs, false, false)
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
	if tmpl, ok := bApple.lookupOrProbeCC1(baseArgs, false, false); !ok || !tmpl.Valid {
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

	// SupportsIR21Clang and useLegacyNoCapture are complements whenever clang is
	// configured (including unparseable major==0 and Apple clang), while both
	// return false when no clang is configured.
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
	b, err := New(Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if b.ClangPath() == "" {
		t.Skip("skipping clang CompileIRToAsm check (no clang found)")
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
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, _, err := b.CompileIRToAsm(ctx, "define i64 @llgo_test_zero() { ret i64 0 }\n", backend.Options{OptLevel: backend.OptO2}); err == nil {
		t.Fatal("expected error when calling CompileIRToAsm on closed backend")
	}
}

func TestDisableShrinkWrapClangArgsAndDarwinArm64Object(t *testing.T) {
	b, err := New(Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })

	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	rt, err := resolveTarget(spec, 8)
	if err != nil {
		t.Fatal(err)
	}

	// 1. buildClangBaseArgs & canUseDirectCC1 must wire DisableShrinkWrap cleanly.
	argsOn, err := b.buildClangBaseArgs(rt, backend.Options{Target: spec, OptLevel: backend.OptO2, DisableShrinkWrap: true})
	if err != nil {
		t.Fatal(err)
	}
	hasDisableFlag := false
	for i := 0; i+1 < len(argsOn); i++ {
		if argsOn[i] == "-mllvm" && argsOn[i+1] == "-enable-shrink-wrap=false" {
			hasDisableFlag = true
			break
		}
	}
	if !hasDisableFlag {
		t.Fatalf("DisableShrinkWrap=true missing -mllvm -enable-shrink-wrap=false in %v", argsOn)
	}
	if b.canUseDirectCC1(backend.Options{Target: spec, OptLevel: backend.OptO2, DisableShrinkWrap: true}) {
		t.Fatal("canUseDirectCC1 must be false when DisableShrinkWrap=true")
	}
	argsOff, err := b.buildClangBaseArgs(rt, backend.Options{Target: spec, OptLevel: backend.OptO2, DisableShrinkWrap: false})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(argsOff, "-enable-shrink-wrap=false") {
		t.Fatalf("DisableShrinkWrap=false unexpectedly emitted -enable-shrink-wrap=false in %v", argsOff)
	}

	if b.ClangPath() == "" || !b.SupportsIR21Clang() {
		return
	}

	// 2. Build a darwin/arm64 CGU with minimal debug metadata (so
	//    shouldProcessPCLN returns true and compileObjectWithPCLN runs for
	//    PCLNEmbedded!) and a shrink-wrappable checkNil + load leaf.
	cgu := lir.NewCGU("example.com/noshrink", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.checkNil",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoReturn | lir.AttrCold,
		Sig:     lir.FuncSig{},
	})
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "leafFirstInsn",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoInline | lir.AttrPreserveFP,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT}},
			Results: []lir.TypeID{i8T},
		},
	})
	bEntry := fn.AddBlock()
	bNil := fn.AddBlock()
	bOK := fn.AddBlock()
	p0 := fn.AddValue(bEntry, lir.OpParam, ptrT, 0, "p0")
	nullP := fn.AddValue(bEntry, lir.OpConstNull, ptrT, 0, "")
	isNil := fn.AddValue(bEntry, lir.OpICmp, i1T, lir.ICmpEQ, "", p0, nullP)
	fn.SetBlock(bEntry, lir.BlockIf, []ssa.ValueID{isNil}, []ssa.BlockID{bNil, bOK})
	_ = fn.AddValue(bNil, lir.OpCall, voidT, 0, "runtime.checkNil")
	fn.SetBlock(bNil, lir.BlockUnreachable, nil, nil)
	ld := fn.AddValue(bOK, lir.OpLoad, i8T, 1, "", p0)
	fn.SetBlock(bOK, lir.BlockRet, []ssa.ValueID{ld}, nil)
	cgu.Debug = &lir.DebugInfo{
		Producer:     "LLGo",
		UnitName:     "noshrink",
		AddrSize:     8,
		DWARFVersion: 5,
		Files:        []string{"leaf.go"},
		Subprograms: []lir.DebugSubprogram{
			{Sym: "leafFirstInsn", LinkageName: "leafFirstInsn", Line: 10, IsDefined: true, Loc: lir.SrcLoc{FileIdx: 1, Line: 10}},
		},
	}

	inspectObj := func(objBytes []byte) (uint32, bool) {
		t.Helper()
		mf, err := macho.NewFile(bytes.NewReader(objBytes))
		if err != nil {
			t.Fatalf("macho.NewFile: %v", err)
		}
		sec := mf.Section("__text")
		if sec == nil {
			t.Fatal("missing __text section")
		}
		data, err := sec.Data()
		if err != nil {
			t.Fatalf("read __text: %v", err)
		}
		hasPCLN := mf.Section("__llgo_pcln") != nil
		for _, sym := range mf.Symtab.Syms {
			if sym.Name == "_leafFirstInsn" {
				off := sym.Value - sec.Addr
				if int(off)+4 > len(data) {
					t.Fatalf("symbol _leafFirstInsn offset %d out of range %d", off, len(data))
				}
				return binary.LittleEndian.Uint32(data[off : off+4]), hasPCLN
			}
		}
		t.Fatal("_leafFirstInsn symbol not found in Mach-O object")
		return 0, false
	}

	isArm64FrameStore := func(w uint32) bool {
		return (w & 0xff407c1f) == 0xa900781d
	}

	for _, pm := range []struct {
		name     string
		mode     backend.PCLNMode
		wantPCLN bool
	}{
		{"PCLNNone", backend.PCLNNone, false},
		{"PCLNEmbedded", backend.PCLNEmbedded, true},
	} {
		outOn, err := b.CompileCGU(cgu, backend.Options{
			Target:            spec,
			OptLevel:          backend.OptO2,
			EmitObject:        true,
			PCLNMode:          pm.mode,
			DisableShrinkWrap: true,
		})
		if err != nil {
			t.Fatalf("%s DisableShrinkWrap=true CompileCGU: %v", pm.name, err)
		}
		wOn, hasPCLN := inspectObj(outOn.Object)
		if hasPCLN != pm.wantPCLN {
			t.Fatalf("%s: hasPCLN=%v, want %v (compileObjectWithPCLN must execute for PCLNEmbedded)", pm.name, hasPCLN, pm.wantPCLN)
		}
		if !isArm64FrameStore(wOn) {
			t.Fatalf("%s DisableShrinkWrap=true: first insn %#08x is not stp x29, x30 (shrink-wrap remained enabled!)", pm.name, wOn)
		}
	}

	// Negative control: with DisableShrinkWrap=false on the exact same CGU,
	// LLVM shrink-wraps the prologue past cbz/ldrb.
	outOff, err := b.CompileCGU(cgu, backend.Options{
		Target:            spec,
		OptLevel:          backend.OptO2,
		EmitObject:        true,
		PCLNMode:          backend.PCLNNone,
		DisableShrinkWrap: false,
	})
	if err != nil {
		t.Fatalf("DisableShrinkWrap=false CompileCGU: %v", err)
	}
	if wOff, _ := inspectObj(outOff.Object); isArm64FrameStore(wOff) {
		t.Fatalf("negative control: expected DisableShrinkWrap=false to shrink-wrap past entry, got stp %#08x", wOff)
	}
}

func TestUWTableAsyncAndThinLTOBitcodeSummary(t *testing.T) {
	// 1. AttrUWTableAsync and backend.Options.AsyncUnwind emit uwtable(async)
	//    (never uwtable(sync)) on DWARF-EH and Windows targets, even on
	//    AttrNoUnwind runtime helpers such as runtime.memequal.
	cgu := lir.NewCGU("example.com/uwasync", 8)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/uwasync.Load",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoInline | lir.AttrPreserveFP | lir.AttrUWTableAsync,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	b0 := fn.AddBlock()
	p0 := fn.AddValue(b0, lir.OpParam, i64T, 0, "x")
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{p0}, nil)
	fnRT := cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.memequal",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoInline | lir.AttrNoUnwind,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	br0 := fnRT.AddBlock()
	pr0 := fnRT.AddValue(br0, lir.OpParam, i64T, 0, "x")
	fnRT.SetBlock(br0, lir.BlockRet, []ssa.ValueID{pr0}, nil)
	cgu.Debug = &lir.DebugInfo{
		Producer:     "LLGo",
		UnitName:     "uwasync",
		AddrSize:     8,
		DWARFVersion: 5,
		Files:        []string{"uw.go"},
		Subprograms: []lir.DebugSubprogram{
			{Sym: "example.com/uwasync.Load", LinkageName: "example.com/uwasync.Load", Line: 5, IsDefined: true, Loc: lir.SrcLoc{FileIdx: 1, Line: 5}},
		},
	}

	for _, tgt := range [][2]string{{"linux", "arm64"}, {"linux", "amd64"}, {"darwin", "arm64"}, {"windows", "amd64"}} {
		spec, err := target.Resolve(tgt[0], tgt[1], "")
		if err != nil {
			t.Fatal(err)
		}
		ir, err := EmitIR(cgu, backend.Options{Target: spec, AsyncUnwind: true})
		if err != nil {
			t.Fatalf("%v EmitIR: %v", tgt, err)
		}
		if !strings.Contains(ir, "uwtable(async)") || strings.Contains(ir, "uwtable(sync)") {
			t.Fatalf("%v expected uwtable(async) without uwtable(sync):\n%s", tgt, ir)
		}
		if !strings.Contains(ir, "nounwind uwtable(async)") {
			t.Fatalf("%v expected AttrNoUnwind runtime.memequal to retain nounwind + uwtable(async):\n%s", tgt, ir)
		}
	}

	// 2. ThinLTO bitcode args & actual ThinLTO module summary emission.
	thinArgs := driverArgsForArtifact([]string{"-x", "ir", "-O2"}, true, true, "out.bc")
	if !slices.Contains(thinArgs, "-flto=thin") || slices.Contains(thinArgs, "-emit-llvm") {
		t.Fatalf("driverArgsForArtifact(thin) = %v, want -flto=thin without -emit-llvm", thinArgs)
	}
	fullArgs := driverArgsForArtifact([]string{"-x", "ir", "-O2"}, true, false, "out.bc")
	if !slices.Contains(fullArgs, "-emit-llvm") || slices.Contains(fullArgs, "-flto=thin") {
		t.Fatalf("driverArgsForArtifact(full) = %v, want -emit-llvm without -flto=thin", fullArgs)
	}
	if cc1CacheKey([]string{"-O2"}, true, true) == cc1CacheKey([]string{"-O2"}, true, false) {
		t.Fatal("cc1CacheKey must distinguish thin vs full bitcode")
	}

	b, err := New(Config{})
	if err != nil || b.ClangPath() == "" || !b.SupportsIR21Clang() {
		return
	}
	t.Cleanup(func() { _ = b.Close() })
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatal(err)
	}
	outThin, err := b.CompileCGU(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2, EmitBitcode: true, LTOThin: true})
	if err != nil {
		t.Fatalf("CompileCGU(LTOThin=true): %v", err)
	}
	outFull, err := b.CompileCGU(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2, EmitBitcode: true, LTOThin: false})
	if err != nil {
		t.Fatalf("CompileCGU(LTOThin=false): %v", err)
	}
	if len(outThin.Bitcode) < 4 || len(outFull.Bitcode) < 4 {
		t.Fatalf("empty bitcode: thin=%d full=%d", len(outThin.Bitcode), len(outFull.Bitcode))
	}
	disBin, err := exec.LookPath("llvm-dis")
	if err != nil {
		disBin = filepath.Join(filepath.Dir(b.ClangPath()), "llvm-dis")
		if _, stErr := os.Stat(disBin); stErr != nil {
			return
		}
	}
	disText := func(bc []byte) string {
		t.Helper()
		cmd := exec.Command(disBin, "-", "-o", "-")
		cmd.Stdin = bytes.NewReader(bc)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("llvm-dis: %v\n%s", err, out)
		}
		return string(out)
	}
	thinDis := disText(outThin.Bitcode)
	fullDis := disText(outFull.Bitcode)
	if !strings.Contains(thinDis, "^0 = module:") {
		t.Fatalf("LTOThin=true bitcode missing ThinLTO module summary (^0 = module:)")
	}
	if strings.Contains(fullDis, "^0 = module:") {
		t.Fatalf("LTOThin=false bitcode unexpectedly contains ThinLTO module summary")
	}

	// 3. Combined EmitObject + EmitBitcode + LTOThin + PCLNEmbedded (exercises
	//    the wantPCLN bitcode leg in CompileCGU) must emit BOTH embedded PCLN
	//    on the object AND ThinLTO summary on the bitcode.
	outBoth, err := b.CompileCGU(cgu, backend.Options{
		Target:      spec,
		OptLevel:    backend.OptO2,
		EmitObject:  true,
		EmitBitcode: true,
		LTOThin:     true,
		PCLNMode:    backend.PCLNEmbedded,
	})
	if err != nil {
		t.Fatalf("CompileCGU(EmitObject+EmitBitcode+LTOThin+PCLNEmbedded): %v", err)
	}
	if len(outBoth.Object) == 0 || !strings.Contains(disText(outBoth.Bitcode), "^0 = module:") {
		t.Fatalf("wantPCLN bitcode leg dropped LTOThin (obj=%d B, missing ^0 = module:)", len(outBoth.Object))
	}
}
