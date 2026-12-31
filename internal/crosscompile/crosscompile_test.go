package crosscompile

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/crosscompile/compile"
	"github.com/xgo-dev/llgo/target"
)

func TestESPClangHostDownload(t *testing.T) {
	tests := []struct {
		goos, goarch string
		wantPlatform string
	}{
		{"darwin", "arm64", "aarch64-apple-darwin"},
		{"darwin", "amd64", "x86_64-apple-darwin"},
		{"linux", "arm64", "aarch64-linux-gnu"},
		{"linux", "amd64", "x86_64-linux-gnu"},
		{"windows", "386", "i686-w64-mingw32"},
		{"windows", "amd64", "x86_64-w64-mingw32"},
		{"windows", "arm64", "aarch64-w64-mingw32"},
	}
	for _, test := range tests {
		platform := getESPClangPlatform(test.goos, test.goarch)
		if platform != test.wantPlatform {
			t.Errorf("getESPClangPlatform(%q, %q) = %q, want %q", test.goos, test.goarch, platform, test.wantPlatform)
			continue
		}
		if espClangSHA256[platform] == "" {
			t.Errorf("ESP Clang %s %s has no checksum", espClangVersion, platform)
		}
	}
}

func TestMalformedESPPinsFailBeforeUse(t *testing.T) {
	for name, data := range map[string]string{
		"truncated JSON":     "{",
		"wrong release type": `{"release":22}`,
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("malformed embedded pins must fail before download URLs or checksums are used")
				}
			}()
			mustParseESPPins([]byte(data))
		})
	}
}

func TestESPClangPinsMatchDownloads(t *testing.T) {
	for platform, pin := range espPins.Payloads {
		if pin.Asset != "clang-esp-"+espClangVersion+"-"+platform+".tar.xz" {
			t.Errorf("wrong %s download asset: %s", platform, pin.Asset)
		}
		if len(pin.SHA256) != 64 || espClangSHA256[platform] != pin.SHA256 {
			t.Errorf("missing %s payload checksum", platform)
		}
		if !strings.Contains(espClangCacheDir(platform), espPins.Release+"-"+platform) {
			t.Errorf("wrong %s cache key", platform)
		}
	}
	if len(espPins.Payloads) != 7 {
		t.Fatal("ESP payloads must cover four Unix and three Windows hosts")
	}
}

func TestESPClangCacheSeparatesHosts(t *testing.T) {
	legacy := filepath.Join(cacheDir(), "esp-clang-"+espClangVersion)
	x86 := espClangCacheDir(getESPClangPlatform("windows", "386"))
	x64 := espClangCacheDir(getESPClangPlatform("windows", "amd64"))
	arm64 := espClangCacheDir(getESPClangPlatform("windows", "arm64"))
	if x86 == x64 || x86 == arm64 || x64 == arm64 || x64 == legacy || arm64 == legacy {
		t.Fatalf("ESP payload caches overlap: x64=%q arm64=%q legacy=%q", x64, arm64, legacy)
	}
}

func TestESPClangDoesNotReuseLegacyCache(t *testing.T) {
	writeTestLLGORoot(t, "", "")
	originalCacheRoot, originalBaseURL := cacheRoot, espClangBaseUrl
	root := t.TempDir()
	cacheRoot = func() string { return root }
	server := httptest.NewServer(http.NotFoundHandler())
	espClangBaseUrl = server.URL
	t.Cleanup(func() {
		cacheRoot, espClangBaseUrl = originalCacheRoot, originalBaseURL
		server.Close()
	})
	legacy := filepath.Join(cacheDir(), "esp-clang-"+espClangVersion)
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := getESPClangRoot(true)
	if got != "" || err == nil || !strings.Contains(err.Error(), "404 Not Found") {
		t.Fatalf("getESPClangRoot() = %q, %v; want a fresh download instead of legacy cache %q", got, err, legacy)
	}
}

func TestESPClangRejectsMissingChecksum(t *testing.T) {
	writeTestLLGORoot(t, "", "")
	checksums := espClangSHA256
	espClangSHA256 = nil
	t.Cleanup(func() { espClangSHA256 = checksums })

	root, err := getESPClangRoot(true)
	platform := getESPClangPlatform(runtime.GOOS, runtime.GOARCH)
	if platform == "" {
		if err == nil || !strings.Contains(err.Error(), "is not supported for download") {
			t.Fatalf("unsupported host error = %v", err)
		}
		return
	}
	if root != "" || err == nil || err.Error() != "missing ESP Clang checksum for "+platform {
		t.Fatalf("getESPClangRoot() = %q, %v; want missing checksum error", root, err)
	}
}

func TestCompileWithConfigRejectsFileAsOutputDir(t *testing.T) {
	output := filepath.Join(t.TempDir(), "output")
	if err := os.WriteFile(output, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := compileWithConfig(compile.CompileConfig{}, output, compile.CompileOptions{}); err == nil || !strings.Contains(err.Error(), "create compiled library cache") {
		t.Fatalf("compileWithConfig error = %v", err)
	}
}

// targetConfiguration exercises real target resolution from targets/*.json and
// offline fake bundled esp-clang + stubbed library compilation so every target
// configuration test runs deterministically offline.
func targetConfiguration(t *testing.T, name string, level OptLevel, mode LTOMode) (Export, error) {
	t.Helper()
	fakeRoot := safeTempDir(t)
	writeFakeESPClangFixture(t, fakeRoot)
	writeVendoredRTFixture(t, fakeRoot)
	cfg := EnvConfig{
		CacheDir:   t.TempDir(),
		LLGORoot:   fakeRoot,
		TargetsDir: repoTargetsDir(t),
	}
	skipDownload := needSkipDownload
	needSkipDownload = true
	t.Cleanup(func() { needSkipDownload = skipDownload })
	return useTarget(cfg, name, nil, level, mode, func(cc compile.CompileConfig, _ string, options compile.CompileOptions) ([]string, error) {
		if len(cc.Groups) == 0 || options.CC == "" {
			t.Fatal("missing target library build plan")
		}
		return nil, nil
	})
}

func TestUseTarget(t *testing.T) {
	testCases := []struct {
		name        string
		targetName  string
		expectError bool
		expectLLVM  string
		expectCPU   string
		expectMarch string
		expectGDB   []string
	}{
		{
			name:        "RP2040 Target",
			targetName:  "rp2040",
			expectError: false,
			expectLLVM:  "thumbv6m-unknown-unknown-eabi",
			expectCPU:   "cortex-m0plus",
			expectGDB:   []string{"gdb-multiarch", "arm-none-eabi-gdb", "gdb"},
		},
		{
			name:        "Cortex-M Target",
			targetName:  "cortex-m",
			expectError: true,
		},
		{
			name:        "Arduino Target",
			targetName:  "arduino",
			expectError: false,
			expectLLVM:  "avr",
			expectCPU:   "atmega328p",
		},
		{
			name:        "RISC-V32 Target",
			targetName:  "riscv32",
			expectError: false,
			expectLLVM:  "riscv32-unknown-none",
			expectCPU:   "generic-rv32",
			expectMarch: "-march=rv32imac",
		},
		{
			name:        "ESP32 Target Xtensa",
			targetName:  "esp32",
			expectError: false,
			expectLLVM:  "xtensa",
			expectCPU:   "esp32",
		},
		{
			name:        "ESP32-C3 Target ESP RISC-V",
			targetName:  "esp32c3",
			expectError: false,
			expectLLVM:  "riscv32-esp-elf",
			expectCPU:   "generic-rv32",
			expectMarch: "-march=rv32imc",
		},
		{
			name:        "Nonexistent Target",
			targetName:  "nonexistent-target",
			expectError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			export, err := targetConfiguration(t, tc.targetName, OptOz, LTOThin)
			if tc.expectError {
				if err == nil {
					t.Errorf("Expected error for target %s, but got none", tc.targetName)
				}
				return
			}
			if err != nil {
				t.Fatalf("Unexpected error for target %s: %v", tc.targetName, err)
			}
			if !export.DebugInfo.CanRetain() {
				t.Fatalf("target %s debug-info policy = %+v, want retainable ELF DWARF", tc.targetName, export.DebugInfo)
			}
			if slices.Contains(export.LDFLAGS, "-S") {
				t.Fatalf("target %s unconditionally strips DWARF: %v", tc.targetName, export.LDFLAGS)
			}
			if !slices.Equal(export.DebugInfo.OmitLinkFlags, []string{"-S"}) {
				t.Fatalf("target %s debug omission flags = %v, want [-S]", tc.targetName, export.DebugInfo.OmitLinkFlags)
			}
			if len(export.DebugInfo.PreserveDriverFlags) != 0 {
				t.Fatalf("direct linker received compiler-driver flags: %v", export.DebugInfo.PreserveDriverFlags)
			}
			if tc.expectGDB != nil && !slices.Equal(export.GDB, tc.expectGDB) {
				t.Fatalf("target %s GDB candidates = %v, want %v", tc.targetName, export.GDB, tc.expectGDB)
			}
			if tc.expectLLVM != "" && !slices.Contains(export.CCFLAGS, "--target="+tc.expectLLVM) {
				t.Errorf("Expected --target=%s in CCFLAGS, got %v", tc.expectLLVM, export.CCFLAGS)
			}
			if tc.expectCPU != "" {
				hasCPU := hasMllvmOption(export.LDFLAGS, "-mcpu="+tc.expectCPU) ||
					slices.Contains(export.CCFLAGS, "-mcpu="+tc.expectCPU) ||
					slices.Contains(export.CCFLAGS, "-mmcu="+tc.expectCPU)
				if !hasCPU {
					t.Errorf("Expected CPU %s in LDFLAGS or CCFLAGS, got LDFLAGS=%v CCFLAGS=%v", tc.expectCPU, export.LDFLAGS, export.CCFLAGS)
				}
			}
			if tc.expectMarch != "" && !slices.Contains(export.CCFLAGS, tc.expectMarch) {
				t.Errorf("Expected %s in CCFLAGS, got %v", tc.expectMarch, export.CCFLAGS)
			}
		})
	}
}

func TestUseTargetRISCV32HardFloatFlags(t *testing.T) {
	fakeRoot := safeTempDir(t)
	writeFakeESPClangFixture(t, fakeRoot)
	cfg := EnvConfig{CacheDir: t.TempDir(), LLGORoot: fakeRoot}
	spec := &target.Spec{
		Name:             "rv32-hardfloat",
		Triple:           "riscv32-esp-elf",
		CPU:              "generic-rv32",
		TargetABI:        "ilp32f",
		CFlags:           []string{"-march=rv32imafc"},
		DefaultStackSize: 4096,
	}
	export, err := useTarget(cfg, spec.Name, spec, OptOz, LTOOff, func(compile.CompileConfig, string, compile.CompileOptions) ([]string, error) {
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(export.CCFLAGS, "-march=rv32imafc") || slices.Contains(export.CCFLAGS, "-march=rv32imc") {
		t.Errorf("CCFLAGS = %v, want the target's -march=rv32imafc in place of the ESP default", export.CCFLAGS)
	}
	if !slices.Contains(export.CCFLAGS, "-mabi=ilp32f") {
		t.Errorf("CCFLAGS = %v, want -mabi=ilp32f", export.CCFLAGS)
	}
	if export.DefaultStackSize != 4096 {
		t.Errorf("DefaultStackSize = %d, want 4096", export.DefaultStackSize)
	}
}

func TestUseTargetExportsDefaultStackSize(t *testing.T) {
	export, err := targetConfiguration(t, "esp32c3-basic", OptOz, LTOOff)
	if err != nil {
		t.Fatal(err)
	}
	if export.DefaultStackSize != 2048 {
		t.Errorf("DefaultStackSize = %d, want the target's 2048", export.DefaultStackSize)
	}
}

func TestUseTargetESPClangPathsOffline(t *testing.T) {
	fakeRoot := safeTempDir(t)
	embeddedRoot := writeFakeESPClangFixture(t, fakeRoot)
	cfg := EnvConfig{
		CacheDir:   t.TempDir(),
		LLGORoot:   fakeRoot,
		TargetsDir: repoTargetsDir(t),
	}
	prevSkip := needSkipDownload
	needSkipDownload = true
	t.Cleanup(func() { needSkipDownload = prevSkip })

	export, err := useTarget(cfg, "rp2040", nil, OptOz, LTOThin, func(compile.CompileConfig, string, compile.CompileOptions) ([]string, error) {
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wantCC := filepath.Join(embeddedRoot, "bin", "clang++")
	if export.CC != wantCC || export.ClangRoot != embeddedRoot {
		t.Fatalf("RP2040 compiler = %q under %q, want %q under %q", export.CC, export.ClangRoot, wantCC, embeddedRoot)
	}
	wantLinker := filepath.Join(embeddedRoot, "bin", "ld.lld")
	if export.Linker != wantLinker {
		t.Fatalf("RP2040 linker = %q, want %q", export.Linker, wantLinker)
	}
	if export.FormatDetail != "0xe48bff56" || export.BinaryFormat != "uf2" {
		t.Fatalf("RP2040 format = %q/%q, want uf2/0xe48bff56", export.BinaryFormat, export.FormatDetail)
	}
	nt := export.NativeToolchainHint()
	if nt.EspClang == "" || nt.Linker != wantLinker {
		t.Fatalf("NativeToolchainHint = %+v", nt)
	}
	nopts := export.NativeOptions(cfg.CacheDir, nil)
	if nopts.CacheDir != cfg.CacheDir || !strings.HasPrefix(nopts.Clang, embeddedRoot) {
		t.Fatalf("NativeOptions = %+v", nopts)
	}
}

func TestNormalizeLibraryNameNoneSentinel(t *testing.T) {
	cases := map[string]string{
		"":             "",
		"none":         "",
		"None":         "",
		"  none  ":     "",
		"newlib-esp32": "newlib-esp32",
		"picolibc":     "picolibc",
	}
	for in, want := range cases {
		if got := normalizeLibraryName(in); got != want {
			t.Errorf("normalizeLibraryName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUseTargetESPClangDownloadError(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)

	root := writeTestLLGORoot(t, "esp-test", `{"llvm-target":"xtensa","cpu":"esp32","build-tags":["esp"]}`)
	originalBaseURL := espClangBaseUrl
	espClangBaseUrl = server.URL
	t.Cleanup(func() { espClangBaseUrl = originalBaseURL })

	cfg := EnvConfig{CacheDir: t.TempDir(), LLGORoot: root}
	_, err := UseTargetWithConfig(cfg, "esp-test", OptOz, LTOThin)
	if err == nil || !strings.Contains(err.Error(), "404 Not Found") {
		t.Fatalf("UseTargetWithConfig(esp-test) error = %v, want download 404", err)
	}
}

func TestUseSpecWithNativeAndEmbedded(t *testing.T) {
	if _, err := UseSpec(nil, UseOptions{}); err == nil {
		t.Fatal("UseSpec(nil) should fail")
	}
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		t.Setenv("SDKROOT", writeMacOSSDK(t, filepath.Join(t.TempDir(), "MacOSX26.sdk"), "26.0"))
	}
	export, err := UseSpec(spec, UseOptions{
		OptLevel: OptO2,
		LTO:      LTOOff,
		Env:      EnvConfig{CacheDir: t.TempDir(), LLGORoot: t.TempDir()},
	})
	if err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("Windows native probe requires clang on PATH: %v", err)
		}
		t.Fatal(err)
	}
	if !slices.Contains(export.CCFLAGS, "-O2") {
		t.Fatalf("UseSpec CCFLAGS = %v, want -O2", export.CCFLAGS)
	}
}

func TestNativeToolchain(t *testing.T) {
	tests := []struct {
		goos string
		want NativeToolchain
	}{
		{"darwin", NativeToolchain{ABI: PlatformABIDarwin, ObjectFormat: ObjectFormatMachO, Driver: DriverFlavorClangGNU, Linker: LinkerFlavorMachO}},
		{"linux", NativeToolchain{ABI: PlatformABIGNU, ObjectFormat: ObjectFormatELF, Driver: DriverFlavorClangGNU, Linker: LinkerFlavorELFLLD}},
		{"windows", NativeToolchain{ABI: PlatformABIMsvc, ObjectFormat: ObjectFormatCOFF, Driver: DriverFlavorClangGNU, Linker: LinkerFlavorCOFFLLD}},
		{"freebsd", NativeToolchain{}},
	}
	for _, tt := range tests {
		t.Run(tt.goos, func(t *testing.T) {
			if got := nativeToolchain(tt.goos); got != tt.want {
				t.Fatalf("nativeToolchain(%q) = %+v, want %+v", tt.goos, got, tt.want)
			}
		})
	}
}

func TestNativeExternalLinkOptions(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Unix native linker path")
	}
	if runtime.GOOS == "darwin" {
		t.Setenv("SDKROOT", writeMacOSSDK(t, filepath.Join(t.TempDir(), "MacOSX26.sdk"), "26.0"))
	}
	input := NativeToolchainInput{
		ExternalLinker: []string{"custom-clang++", "--driver-prefix"},
		ExternalFlags:  []string{"-Wl,--custom-link-flag", "path with spaces"},
	}
	export, err := UseWithGOARMAndToolchain(runtime.GOOS, runtime.GOARCH, "", "", false, OptO3, LTOFull, false, input)
	if err != nil {
		t.Fatal(err)
	}
	if export.Linker != input.ExternalLinker[0] || !slices.Equal(export.LinkerArgs, input.ExternalLinker[1:]) {
		t.Fatalf("external linker = %q %q, want %q", export.Linker, export.LinkerArgs, input.ExternalLinker)
	}
	if n := len(export.LDFLAGS) - len(input.ExternalFlags); n < 0 || !slices.Equal(export.LDFLAGS[n:], input.ExternalFlags) {
		t.Fatalf("external flags must follow generated flags: %q", export.LDFLAGS)
	}
	input.ExternalLinker[1] = "changed"
	input.ExternalFlags[0] = "changed"
	if export.LinkerArgs[0] != "--driver-prefix" || export.LDFLAGS[len(export.LDFLAGS)-2] != "-Wl,--custom-link-flag" {
		t.Fatal("export aliases external linker input")
	}
}

func TestNativeDebugInfoPolicy(t *testing.T) {
	tests := []struct {
		goos     string
		omit     []string
		preserve []string
	}{
		{goos: "darwin", omit: []string{"-Wl,-S"}},
		{goos: "linux", omit: []string{"-Wl,-S"}},
		{goos: "windows", omit: []string{"-Wl,/debug:none"}, preserve: []string{"-Wl,/debug:dwarf"}},
		{goos: "freebsd"},
	}
	for _, tt := range tests {
		t.Run(tt.goos, func(t *testing.T) {
			policy := nativeDebugInfoPolicy(nativeToolchain(tt.goos))
			if !policy.CanRetain() || !slices.Equal(policy.OmitLinkFlags, tt.omit) || !slices.Equal(policy.PreserveLinkFlags, tt.preserve) {
				t.Fatalf("nativeDebugInfoPolicy(%q) = %+v, want omit=%v preserve=%v", tt.goos, policy, tt.omit, tt.preserve)
			}
			if !slices.Equal(policy.PreserveDriverFlags, []string{"-gdwarf-4"}) {
				t.Fatalf("native compiler-driver DWARF flags = %v, want -gdwarf-4", policy.PreserveDriverFlags)
			}
		})
	}
}

func TestTargetDebugInfoPolicy(t *testing.T) {
	tests := []struct {
		name      string
		linker    string
		target    string
		canRetain bool
		omitFlags []string
	}{
		{name: "ELF lld", linker: "ld.lld", target: "thumbv7em-none-unknown-eabi", canRetain: true, omitFlags: []string{"-S"}},
		{name: "Wasm lld", linker: "wasm-ld", target: "wasm32-unknown-unknown", canRetain: true, omitFlags: []string{"-S"}},
		{name: "mismatched ELF linker", linker: "ld.lld", target: "wasm32-unknown-unknown"},
		{name: "mismatched Wasm linker", linker: "wasm-ld", target: "thumbv7em-none-unknown-eabi"},
		{name: "unknown linker", linker: "custom-ld", target: "thumbv7em-none-unknown-eabi"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := targetDebugInfoPolicy(tt.linker, tt.target)
			if got.CanRetain() != tt.canRetain || !slices.Equal(got.OmitLinkFlags, tt.omitFlags) {
				t.Fatalf("targetDebugInfoPolicy(%q, %q) = %+v, want retain=%v flags=%v", tt.linker, tt.target, got, tt.canRetain, tt.omitFlags)
			}
		})
	}
}

func TestOptimizationAndLTOHelpers(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want OptLevel
	}{
		{"0", OptO0}, {"-O1", OptO1}, {"o2", OptO2}, {"O3", OptO3}, {"s", OptOs}, {"-Oz", OptOz},
	} {
		got, err := ParseOptLevel(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ParseOptLevel(%q) = %v, %v; want %v", tc.in, got, err, tc.want)
		}
	}
	if _, err := ParseOptLevel("O9"); err == nil {
		t.Error("ParseOptLevel accepted invalid level")
	}
	for _, tc := range []struct {
		in   string
		want LTOMode
	}{
		{"", LTOOff}, {"off", LTOOff}, {"thin", LTOThin}, {"FULL", LTOFull},
	} {
		got, err := ParseLTOMode(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ParseLTOMode(%q) = %v, %v; want %v", tc.in, got, err, tc.want)
		}
	}
	if _, err := ParseLTOMode("invalid"); err == nil {
		t.Error("ParseLTOMode accepted invalid mode")
	}
	if got := TargetTripleWithGOARM("linux", "arm", "6,softfloat"); got != "armv6-unknown-linux-gnueabi" {
		t.Fatalf("GOARM triple = %q, want armv6-unknown-linux-gnueabi", got)
	}
	if got := TargetTripleWithGOARM("linux", "arm", "7,hardfloat"); got != "armv7-unknown-linux-gnueabihf" {
		t.Fatalf("GOARM triple = %q, want armv7-unknown-linux-gnueabihf", got)
	}
	if got := ExpandTemplate("{root}/bin {}", map[string]string{"root": "/opt/llgo"}, "out.elf"); got != "/opt/llgo/bin out.elf" {
		t.Fatalf("ExpandTemplate = %q", got)
	}
}

func TestLTOLinkerOptFlagAndCOFF(t *testing.T) {
	tests := []struct {
		level    OptLevel
		wantLLD  string
		wantCOFF string
	}{
		{OptO0, "--lto-O0", "0"},
		{OptO1, "--lto-O1", "1"},
		{OptO2, "--lto-O2", "2"},
		{OptO3, "--lto-O3", "3"},
		{OptOs, "--lto-O2", "2"},
		{OptOz, "--lto-O2", "2"},
		{OptUnset, "", "2"},
	}
	for _, tt := range tests {
		if got := ltoLinkerOptFlag(tt.level); got != tt.wantLLD {
			t.Errorf("ltoLinkerOptFlag(%v) = %q, want %q", tt.level, got, tt.wantLLD)
		}
		if got := coffLTOLevel(tt.level); got != tt.wantCOFF {
			t.Errorf("coffLTOLevel(%v) = %q, want %q", tt.level, got, tt.wantCOFF)
		}
	}
}

func TestNativeWindowsLLDAndSectionFlags(t *testing.T) {
	toolchain := nativeToolchain("windows")
	flags := nativeLLDFlags(toolchain, OptO2, LTOOff)
	for _, want := range []string{"-fuse-ld=lld", "-Wl,/errorlimit:0", "-Wl,/opt:noicf"} {
		if !slices.Contains(flags, want) {
			t.Errorf("native Windows LLD flags = %v, want %q", flags, want)
		}
	}
	for _, unwanted := range []string{"-Wl,--error-limit=0", "-Wl,--icf=none"} {
		if slices.Contains(flags, unwanted) {
			t.Errorf("native Windows LLD flags = %v, do not want %q", flags, unwanted)
		}
	}
	thin := nativeLLDFlags(toolchain, OptO3, LTOThin)
	for _, want := range []string{"-flto=thin", "-Wl,/opt:lldlto=3"} {
		if !slices.Contains(thin, want) {
			t.Errorf("native Windows ThinLTO flags = %v, want %q", thin, want)
		}
	}
	ccflags, ldflags := nativeSectionFlags(toolchain)
	for _, want := range []string{"-fdata-sections", "-ffunction-sections"} {
		if !slices.Contains(ccflags, want) {
			t.Errorf("native Windows CCFLAGS = %v, want %q", ccflags, want)
		}
	}
	for _, want := range []string{"-fdata-sections", "-ffunction-sections", "--rtlib=compiler-rt", "-Wl,/opt:ref", "-llegacy_stdio_definitions"} {
		if !slices.Contains(ldflags, want) {
			t.Errorf("native Windows LDFLAGS = %v, want %q", ldflags, want)
		}
	}
}

func TestUsesNativePlatformToolchain(t *testing.T) {
	for _, test := range []struct {
		name                                   string
		hostOS, hostArch, targetOS, targetArch string
		resolveWindows, want                   bool
	}{
		{name: "same platform", hostOS: "linux", hostArch: "amd64", targetOS: "linux", targetArch: "amd64", want: true},
		{name: "Windows linked cross architecture", hostOS: "windows", hostArch: "amd64", targetOS: "windows", targetArch: "arm64", resolveWindows: true, want: true},
		{name: "Windows IR-only cross architecture", hostOS: "windows", hostArch: "amd64", targetOS: "windows", targetArch: "arm64"},
		{name: "Windows linked cross host", hostOS: "darwin", hostArch: "arm64", targetOS: "windows", targetArch: "386", resolveWindows: true, want: true},
		{name: "Windows IR-only cross host", hostOS: "linux", hostArch: "amd64", targetOS: "windows", targetArch: "amd64"},
		{name: "non-Windows cross architecture", hostOS: "darwin", hostArch: "arm64", targetOS: "darwin", targetArch: "amd64"},
		{name: "cross OS", hostOS: "windows", hostArch: "amd64", targetOS: "linux", targetArch: "amd64"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := usesNativePlatformToolchain(test.hostOS, test.hostArch, test.targetOS, test.targetArch, test.resolveWindows); got != test.want {
				t.Fatalf("usesNativePlatformToolchain() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestNativeLTOAndGlobalDCEFlags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("native Windows LTO test requires host clang probe")
	}
	if runtime.GOOS == "darwin" {
		t.Setenv("SDKROOT", writeMacOSSDK(t, filepath.Join(t.TempDir(), "MacOSX26.sdk"), "26.0"))
	}
	export, err := use(runtime.GOOS, runtime.GOARCH, false, OptO2, LTOOff, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, flag := range export.CCFLAGS {
		if strings.HasPrefix(flag, "-flto") {
			t.Fatalf("unexpected LTO ccflag when disabled: %q", flag)
		}
	}
	thin, err := use(runtime.GOOS, runtime.GOARCH, false, OptO2, LTOThin, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(thin.CCFLAGS, "-flto=thin") || !slices.Contains(thin.LDFLAGS, "-flto=thin") {
		t.Fatalf("missing thin LTO flags: CC=%v LD=%v", thin.CCFLAGS, thin.LDFLAGS)
	}
	fullGlobalDCE, err := use(runtime.GOOS, runtime.GOARCH, false, OptO2, LTOFull, true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(fullGlobalDCE.CCFLAGS, "-fvirtual-function-elimination") ||
		!slices.Contains(fullGlobalDCE.CCFLAGS, "-fwhole-program-vtables") {
		t.Fatalf("missing global DCE flags: %v", fullGlobalDCE.CCFLAGS)
	}
}

func TestUseTargetCodegenFlagsOnlyAddedToLDFlagsWithLTO(t *testing.T) {
	const targetName = "k210"
	noLTO, err := targetConfiguration(t, targetName, OptOz, LTOOff)
	if err != nil {
		t.Fatalf("UseTarget(%q, off) error: %v", targetName, err)
	}
	if hasMllvmOption(noLTO.LDFLAGS, "-code-model=medium") || hasMllvmOption(noLTO.LDFLAGS, "-target-abi=lp64") {
		t.Fatalf("unexpected LTO codegen flags in LDFLAGS when LTO disabled: %v", noLTO.LDFLAGS)
	}
	if !slices.Contains(noLTO.CCFLAGS, "-mcmodel=medium") || !slices.Contains(noLTO.CCFLAGS, "-mabi=lp64") {
		t.Fatalf("missing codegen flags in CCFLAGS: %v", noLTO.CCFLAGS)
	}

	withLTO, err := targetConfiguration(t, targetName, OptOz, LTOThin)
	if err != nil {
		t.Fatalf("UseTarget(%q, thin) error: %v", targetName, err)
	}
	if !slices.Contains(withLTO.CCFLAGS, "-flto=thin") || !slices.Contains(withLTO.LDFLAGS, "--lto-O2") {
		t.Fatalf("missing thin LTO flags: CC=%v LD=%v", withLTO.CCFLAGS, withLTO.LDFLAGS)
	}
	if !hasMllvmOption(withLTO.LDFLAGS, "-code-model=medium") || !hasMllvmOption(withLTO.LDFLAGS, "-target-abi=lp64") {
		t.Fatalf("missing LTO codegen flags in LDFLAGS: %v", withLTO.LDFLAGS)
	}

	fullLTO, err := targetConfiguration(t, targetName, OptOz, LTOFull)
	if err != nil {
		t.Fatalf("UseTarget(%q, full) error: %v", targetName, err)
	}
	if !slices.Contains(fullLTO.CCFLAGS, "-flto=full") {
		t.Fatalf("missing full LTO ccflag: %v", fullLTO.CCFLAGS)
	}
}

func hasMllvmOption(flags []string, opt string) bool {
	for i := 0; i+1 < len(flags); i++ {
		if flags[i] == "-mllvm" && flags[i+1] == opt {
			return true
		}
	}
	return false
}

func hasFlagValue(flags []string, flag, value string) bool {
	for i := 0; i+1 < len(flags); i++ {
		if flags[i] == flag && flags[i+1] == value {
			return true
		}
	}
	return false
}
