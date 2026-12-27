package dag

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestEntryMainCGU_ExportsArgcArgvGlobals(t *testing.T) {
	cases := []struct {
		name      string
		goos      string
		goarch    string
		board     string
		wantAlign string
		hasInit   bool
	}{
		{"darwin_arm64", "darwin", "arm64", "", "align 8", true},
		{"linux_amd64", "linux", "amd64", "", "align 8", true},
		{"linux_386", "linux", "386", "", "align 4", true},
		{"windows_amd64", "windows", "amd64", "", "align 8", true},
		{"wasip1_wasm32", "wasip1", "wasm", "", "align 4", false},
		{"js_wasm32", "js", "wasm", "", "align 4", false},
		{"emscripten_wasm64", "", "", "emscripten-memory64", "align 8", false},
	}

	targetsDir := filepath.Join("..", "..", "targets")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var spec *target.Spec
			var err error
			if tc.board != "" {
				spec, err = target.ResolveWithTargetsDir("", "", tc.board, targetsDir)
			} else {
				spec, err = target.Resolve(tc.goos, tc.goarch, "")
			}
			if err != nil {
				t.Fatalf("resolve %s: %v", tc.name, err)
			}

			opts := entryMainOpts{}
			if tc.hasInit {
				opts.initArgsEnvSym = "runtime.initArgsEnv"
			}
			cgu, err := buildEntryMainCGUWithOpts(spec, []string{"runtime.init"}, "main.main", opts)
			if err != nil {
				t.Fatalf("buildEntryMainCGUWithOpts: %v", err)
			}

			var foundArgc, foundArgv bool
			for _, g := range cgu.Globals {
				switch g.Sym {
				case "__llgo_argc":
					foundArgc = true
					if g.Linkage != lir.LinkExternal || g.Vis != lir.VisDefault || g.Align != 4 {
						t.Fatalf("__llgo_argc global spec = %+v", g)
					}
				case "__llgo_argv":
					foundArgv = true
					if g.Linkage != lir.LinkExternal || g.Vis != lir.VisDefault || int64(g.Align) != cgu.AddrSize {
						t.Fatalf("__llgo_argv global spec = %+v", g)
					}
				}
			}
			if !foundArgc || !foundArgv {
				t.Fatalf("missing exported globals: argc=%v argv=%v", foundArgc, foundArgv)
			}

			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			for _, want := range []string{
				"@__llgo_argc = global i32 zeroinitializer, align 4",
				"@__llgo_argv = global ptr zeroinitializer, " + tc.wantAlign,
				"store i32 %p0, ptr @__llgo_argc, align 4",
				"store ptr %p1, ptr @__llgo_argv, " + tc.wantAlign,
			} {
				if !strings.Contains(ir, want) {
					t.Fatalf("%s IR missing %q:\n%s", tc.name, want, ir)
				}
			}
			// Verify stores happen before initArgsEnv / runtime.init / main.main.
			idxArgcStore := strings.Index(ir, "store i32 %p0, ptr @__llgo_argc")
			idxArgvStore := strings.Index(ir, "store ptr %p1, ptr @__llgo_argv")
			wantMainCall := `call void @"main.main"()`
			if lower.TargetSupportsSwiftSelfTLS(spec) {
				wantMainCall = `call void @"main.main"(ptr swiftself nonnull dereferenceable(64) %v`
			}
			idxMainCall := strings.Index(ir, wantMainCall)
			if idxArgcStore < 0 || idxArgvStore < 0 || idxMainCall < 0 ||
				idxArgcStore >= idxMainCall || idxArgvStore >= idxMainCall {
				t.Fatalf("%s argc/argv stores must precede main.main:\n%s", tc.name, ir)
			}
			if tc.hasInit {
				idxInitArgs := strings.Index(ir, `call void @"runtime.initArgsEnv"`)
				if idxInitArgs < 0 || idxArgvStore >= idxInitArgs {
					t.Fatalf("%s argc/argv stores must precede runtime.initArgsEnv:\n%s", tc.name, ir)
				}
			}
		})
	}

	// Minimal direct-main (no runtime overlay, noUnwind) still exports and stores argc/argv.
	t.Run("minimal_direct_main", func(t *testing.T) {
		spec, err := target.Resolve("darwin", "arm64", "")
		if err != nil {
			t.Fatal(err)
		}
		cgu, err := buildEntryMainCGUWithOpts(spec, nil, "main.main", entryMainOpts{noUnwind: true})
		if err != nil {
			t.Fatal(err)
		}
		ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"@__llgo_argc = global i32 zeroinitializer, align 4",
			"@__llgo_argv = global ptr zeroinitializer, align 8",
			"store i32 %p0, ptr @__llgo_argc, align 4",
			"store ptr %p1, ptr @__llgo_argv, align 8",
			"alloca [64 x i8], align 8",
			`call void @"main.main"(ptr swiftself nonnull dereferenceable(64) %v`,
		} {
			if !strings.Contains(ir, want) {
				t.Fatalf("minimal entry IR missing %q:\n%s", want, ir)
			}
		}
		if strings.Contains(ir, "runtime.gTLS") {
			t.Fatalf("minimal direct-main must NOT reference runtime.gTLS:\n%s", ir)
		}
	})

	// Bare-metal embedded target has 0-param main() and must not emit __llgo_argc/__llgo_argv.
	t.Run("embedded_omits_argc_argv", func(t *testing.T) {
		spec, err := target.Resolve("", "", "cortex-m4")
		if err != nil {
			t.Fatal(err)
		}
		cgu, err := buildEntryMainCGUWithArgs(spec, []string{"runtime.init"}, "main.main", "runtime.initArgsEnv")
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range cgu.Globals {
			if g.Sym == "__llgo_argc" || g.Sym == "__llgo_argv" {
				t.Fatalf("bare-metal entry CGU unexpectedly emitted %s", g.Sym)
			}
		}
	})
}

func TestNativeUnit_CXXFlagsIsolationCacheAndCompilerResolution(t *testing.T) {
	for _, p := range []string{"a.cpp", "b.cc", "c.cxx", "d.mm", "E.CPP"} {
		if !isClangCXXSource(p) {
			t.Errorf("isClangCXXSource(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"a.c", "b.m", "c.S", "d.s", "e.h"} {
		if isClangCXXSource(p) {
			t.Errorf("isClangCXXSource(%q) = true, want false", p)
		}
	}

	cm := &cgoPkgMeta{
		pkgDir:   "/tmp/cxxpkg",
		cppFlags: []string{"-DSHARED=1"},
		cFlags:   []string{"-std=c11"},
		cxxFlags: []string{"-std=c++17"},
	}
	cCPP, cLang := nativeUnitCgoFlags(cm, false, cm.cxxFlags)
	if !slices.Equal(cCPP, []string{"-DSHARED=1"}) || !slices.Equal(cLang, []string{"-std=c11"}) {
		t.Fatalf(".c flags = (%v, %v), want ([-DSHARED=1], [-std=c11])", cCPP, cLang)
	}
	cxxCPP, cxxLang := nativeUnitCgoFlags(cm, true, cm.cxxFlags)
	if !slices.Equal(cxxCPP, []string{"-DSHARED=1"}) || !slices.Equal(cxxLang, []string{"-std=c++17"}) {
		t.Fatalf(".cpp flags = (%v, %v), want ([-DSHARED=1], [-std=c++17])", cxxCPP, cxxLang)
	}

	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	natTC := &toolchain.NativeToolchain{Clang: "/fake/bin/clang", ClangXX: "/fake/bin/clang++", SDKPath: "/fake/sdk"}

	var hdr [32]byte
	src := []byte("int f() { return 1; }\n")

	kCpp17 := computeNativeUnitCacheKey("/fake/bin/clang++", spec, natTC, "example.com/p", cm.pkgDir, "a.cpp", src, hdr, cm, cm.cxxFlags, true, false, false)
	kCpp20 := computeNativeUnitCacheKey("/fake/bin/clang++", spec, natTC, "example.com/p", cm.pkgDir, "a.cpp", src, hdr, cm, []string{"-std=c++20"}, true, false, false)
	if kCpp17 == kCpp20 {
		t.Fatal(".cpp cache key must change when CXXFLAGS change")
	}

	// Changing CFLAGS must NOT change .cpp cache key, and changing CXXFLAGS must NOT change .c cache key.
	cmAltC := *cm
	cmAltC.cFlags = []string{"-std=c99"}
	kCppAltC := computeNativeUnitCacheKey("/fake/bin/clang++", spec, natTC, "example.com/p", cm.pkgDir, "a.cpp", src, hdr, &cmAltC, cmAltC.cxxFlags, true, false, false)
	if kCpp17 != kCppAltC {
		t.Fatal(".cpp cache key must not depend on C-only CFLAGS")
	}

	kC1 := computeNativeUnitCacheKey("/fake/bin/clang", spec, natTC, "example.com/p", cm.pkgDir, "a.c", src, hdr, cm, cm.cxxFlags, false, false, false)
	kC2 := computeNativeUnitCacheKey("/fake/bin/clang", spec, natTC, "example.com/p", cm.pkgDir, "a.c", src, hdr, cm, []string{"-std=c++20"}, false, false, false)
	if kC1 != kC2 {
		t.Fatal(".c cache key must not depend on C++-only CXXFLAGS")
	}
	kCAltC := computeNativeUnitCacheKey("/fake/bin/clang", spec, natTC, "example.com/p", cm.pkgDir, "a.c", src, hdr, &cmAltC, cmAltC.cxxFlags, false, false, false)
	if kC1 == kCAltC {
		t.Fatal(".c cache key must change when CFLAGS change")
	}

	// Warm L2 disk cache sidecar round-trip for CXXFLAGS keyed by cgoHash.
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	cgoHash := [32]byte{0x42, 0x76}
	saveCachedCgoCXXFlags(dc, cgoHash, []string{"-std=c++17", "-fno-exceptions"})
	gotCXX := loadCachedCgoCXXFlags(dc, cgoHash)
	if !slices.Equal(gotCXX, []string{"-std=c++17", "-fno-exceptions"}) {
		t.Fatalf("loadCachedCgoCXXFlags = %v, want [-std=c++17 -fno-exceptions]", gotCXX)
	}
	if miss := loadCachedCgoCXXFlags(dc, [32]byte{0x99}); len(miss) != 0 {
		t.Fatalf("expected cache miss for unknown cgoHash, got %v", miss)
	}

	// Compiler resolution: prefers sibling clang++ for configured clang, then native.ClangXX.
	binDir := t.TempDir()
	fakeClang := filepath.Join(binDir, "clang")
	fakeClangXX := filepath.Join(binDir, "clang++")
	if err := os.WriteFile(fakeClang, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeClangXX, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := resolveClangXXFromConfig(fakeClang, fakeClang, natTC); got != fakeClangXX {
		t.Fatalf("resolveClangXXFromConfig(configured sibling) = %q, want %q", got, fakeClangXX)
	}
	if got := resolveClangXXFromConfig("", fakeClang, natTC); got != natTC.ClangXX {
		t.Fatalf("resolveClangXXFromConfig(native.ClangXX) = %q, want %q", got, natTC.ClangXX)
	}
	if !isClangXXBinary(fakeClangXX) || isClangXXBinary(fakeClang) {
		t.Fatalf("isClangXXBinary mismatch: clang++=%v clang=%v", isClangXXBinary(fakeClangXX), isClangXXBinary(fakeClang))
	}
}
