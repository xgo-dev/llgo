package linker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestPlanDarwinNonGlobalStripList(t *testing.T) {
	darwinSpec := &target.Spec{GOOS: "darwin", GOARCH: "arm64"}
	in := []Input{{Path: "main.o"}}

	// 1. Default direct ld64 attaches -non_global_symbols_strip_list without
	// exposing the staged placeholder as an external filesystem input.
	direct, err := PlanLink(Config{
		Target: darwinSpec,
		Tools:  &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk"},
		Output: "/tmp/app",
		Inputs: in,
	})
	if err != nil {
		t.Fatalf("PlanLink direct darwin: %v", err)
	}
	assertContainsSeq(t, direct.Args, "-non_global_symbols_strip_list", darwinNonGlobalStripPlaceholder)
	if direct.nonGlobalStripListBody == "" || direct.nonGlobalStripListArgPos == 0 {
		t.Fatalf("direct darwin plan missing staged non-global strip list metadata")
	}
	if ext := direct.ResolveExternalInputs(); len(ext) != 0 {
		t.Fatalf("ResolveExternalInputs unexpectedly included internal strip list placeholder: %+v", ext)
	}

	// 2. Default clang driver wraps -non_global_symbols_strip_list with -Wl,.
	clangPlan, err := PlanLink(Config{
		Target: darwinSpec,
		Output: "/tmp/app",
		Inputs: in,
	})
	if err != nil {
		t.Fatalf("PlanLink clang darwin: %v", err)
	}
	wantClangFlag := "-Wl,-non_global_symbols_strip_list," + darwinNonGlobalStripPlaceholder
	if !slices.Contains(clangPlan.Args, wantClangFlag) {
		t.Fatalf("clang darwin plan args = %v, want %q", clangPlan.Args, wantClangFlag)
	}
	if ext := clangPlan.ResolveExternalInputs(); len(ext) != 0 {
		t.Fatalf("clang ResolveExternalInputs unexpectedly included placeholder: %+v", ext)
	}

	// 3. Strip (-s / -x) omits the redundant strip list.
	stripped, err := PlanLink(Config{
		Target: darwinSpec,
		Tools:  &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk"},
		Output: "/tmp/app",
		Inputs: in,
		Strip:  true,
	})
	if err != nil {
		t.Fatalf("PlanLink stripped darwin: %v", err)
	}
	if slices.Contains(stripped.Args, "-non_global_symbols_strip_list") || stripped.nonGlobalStripListBody != "" {
		t.Fatalf("stripped darwin plan unexpectedly emitted non-global strip list: %v", stripped.Args)
	}

	// 4. User-provided -non_global_symbols_no_strip_list disables the default list
	// so ld64 never fails with mutually exclusive strip-list flags.
	userOverride, err := PlanLink(Config{
		Target:     darwinSpec,
		Tools:      &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk"},
		Output:     "/tmp/app",
		Inputs:     in,
		ExtraFlags: []string{"-Wl,-non_global_symbols_no_strip_list,/tmp/keep.list"},
	})
	if err != nil {
		t.Fatalf("PlanLink override darwin: %v", err)
	}
	if slices.Contains(userOverride.Args, "-non_global_symbols_strip_list") || userOverride.nonGlobalStripListBody != "" {
		t.Fatalf("override darwin plan unexpectedly emitted default strip list: %v", userOverride.Args)
	}

	// 5. ConfigDigest must change when nonGlobalStripListBody changes.
	modified := *direct
	modified.nonGlobalStripListBody += "_extra*\n"
	if ConfigDigest(direct) == ConfigDigest(&modified) {
		t.Fatal("ConfigDigest failed to distinguish modified nonGlobalStripListBody")
	}

	// 6. Verify required preserved symbols are NOT stripped by the default pattern list,
	//    while deduplicated constant symbols (_$lc$*) ARE stripped on unstripped Darwin links.
	for _, forbidden := range []string{"_rtti.gcdata.*", "_runtime.rtLocalSymProbeAnchor", "_rtti.thunk.*", "_rtti.eq.*"} {
		if strings.Contains(darwinNonGlobalStripList, forbidden) {
			t.Fatalf("darwinNonGlobalStripList must not strip %q", forbidden)
		}
	}
	for _, want := range []string{"_$lc$*\n", "_$lcp$*\n"} {
		if !strings.Contains(darwinNonGlobalStripList, want) {
			t.Fatalf("darwinNonGlobalStripList missing %q pattern", strings.TrimSpace(want))
		}
	}
}

func TestPlanDarwinLLDUsesSafeICF(t *testing.T) {
	darwinSpec := &target.Spec{GOOS: "darwin", GOARCH: "arm64"}
	in := []Input{{Path: "main.o"}}

	// 1. Direct ld64.lld enables --icf=safe by default.
	lldPlan, err := PlanLink(Config{
		Target: darwinSpec,
		Tools:  &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk", Linker: "/opt/homebrew/bin/ld64.lld"},
		Output: "/tmp/app",
		Inputs: in,
	})
	if err != nil {
		t.Fatalf("PlanLink ld64.lld: %v", err)
	}
	if !slices.Contains(lldPlan.Args, "--icf=safe") {
		t.Fatalf("ld64.lld plan missing --icf=safe: %v", lldPlan.Args)
	}

	// 2. FastLink omits --icf=safe on ld64.lld.
	fastPlan, err := PlanLink(Config{
		Target:   darwinSpec,
		Tools:    &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk", Linker: "/opt/homebrew/bin/ld64.lld"},
		Output:   "/tmp/app",
		Inputs:   in,
		FastLink: true,
	})
	if err != nil {
		t.Fatalf("PlanLink ld64.lld fast: %v", err)
	}
	if slices.Contains(fastPlan.Args, "--icf=safe") {
		t.Fatalf("ld64.lld FastLink plan unexpectedly included --icf=safe: %v", fastPlan.Args)
	}

	// 3. Direct Apple ld64 and clang-driver links must NOT pass --icf=safe.
	ld64Plan, err := PlanLink(Config{
		Target: darwinSpec,
		Tools:  &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk", Linker: "/usr/bin/ld"},
		Output: "/tmp/app",
		Inputs: in,
	})
	if err != nil {
		t.Fatalf("PlanLink ld64: %v", err)
	}
	if slices.Contains(ld64Plan.Args, "--icf=safe") {
		t.Fatalf("Apple ld64 plan must not include --icf=safe: %v", ld64Plan.Args)
	}

	clangPlan, err := PlanLink(Config{
		Target: darwinSpec,
		Tools:  &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk", Linker: "/opt/homebrew/bin/ld64.lld"},
		Output: "/tmp/app",
		Inputs: in,
		Race:   true,
	})
	if err != nil {
		t.Fatalf("PlanLink clang race: %v", err)
	}
	if slices.Contains(clangPlan.Args, "-Wl,--icf=safe") || slices.Contains(clangPlan.Args, "--icf=safe") {
		t.Fatalf("clang driver darwin plan must not pass --icf=safe: %v", clangPlan.Args)
	}
}

func TestLinkDarwinStripsInternalMetadataPreservesGoFuncs(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only host link test")
	}
	sdkBytes, err := exec.Command("xcrun", "--show-sdk-path").Output()
	if err != nil {
		t.Skipf("xcrun sdk unavailable: %v", err)
	}
	sdkPath := strings.TrimSpace(string(sdkBytes))
	spec, err := target.Resolve("darwin", runtime.GOARCH, "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	tmpDir := t.TempDir()
	asmPath := filepath.Join(tmpDir, "sym.s")
	objPath := filepath.Join(tmpDir, "sym.o")
	outPath := filepath.Join(tmpDir, "app")
	asmSrc := `
.text
.globl _main
_main:
	mov w0, #0
	ret
.private_extern _main.helper
_main.helper:
	ret
.section __DATA_CONST,__const
.private_extern _rtti.type.foo
_rtti.type.foo:
	.quad 0
.private_extern _$ls$abc
_$ls$abc:
	.quad 0
.private_extern _main.fn$fval
_main.fn$fval:
	.quad _main
.private_extern _rtti.gcdata.01
_rtti.gcdata.01:
	.byte 1
.section __TEXT,__gcc_except_tab
GCC_except_table0:
	.byte 0
`
	if runtime.GOARCH == "amd64" {
		asmSrc = strings.Replace(asmSrc, "mov w0, #0", "xorl %eax, %eax", 1)
	}
	if err := os.WriteFile(asmPath, []byte(asmSrc), 0o600); err != nil {
		t.Fatalf("write asm: %v", err)
	}
	arch := darwinArch(spec)
	if out, err := exec.Command("clang", "-arch", arch, "-c", asmPath, "-o", objPath).CombinedOutput(); err != nil {
		t.Fatalf("assemble test object: %v\n%s", err, out)
	}

	res, err := Link(context.Background(), Config{
		Target: spec,
		Tools:  &toolchain.NativeToolchain{SDKPath: sdkPath, Linker: "/usr/bin/ld"},
		Output: outPath,
		Inputs: []Input{{Path: objPath, Kind: InputObject}},
	})
	if err != nil {
		t.Fatalf("Link darwin: %v", err)
	}
	if res.OutputSize == 0 {
		t.Fatal("linked binary has zero size")
	}

	nmOut, err := exec.Command("nm", "-ap", outPath).CombinedOutput()
	if err != nil {
		t.Fatalf("nm %s: %v\n%s", outPath, err, nmOut)
	}
	syms := string(nmOut)
	for _, want := range []string{"_main", "_main.helper", "_rtti.gcdata.01"} {
		if !strings.Contains(syms, want) {
			t.Errorf("expected preserved symbol %q in nm output:\n%s", want, syms)
		}
	}
	for _, unwanted := range []string{"_rtti.type.foo", "_$ls$abc", "_main.fn$fval", "GCC_except_table0"} {
		if strings.Contains(syms, unwanted) {
			t.Errorf("expected compiler-internal symbol %q to be stripped from nm output:\n%s", unwanted, syms)
		}
	}
}
