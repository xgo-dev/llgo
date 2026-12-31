package crosscompile

import (
	"errors"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// Export describes resolved compiler/linker commands, flags, SDK/sysroot paths,
// and target metadata produced by crosscompile.
type Export struct {
	CC      string // C compiler executable
	CCArgs  []string
	CXX     string // C++ compiler executable
	CXXArgs []string
	CCFLAGS []string
	CFLAGS  []string
	LDFLAGS []string
	// CompilerIdentity values are stable version strings used to keep cached
	// packages separate when an explicit native toolchain changes.
	CCIdentity  string
	CXXIdentity string
	// Toolchain records the ABI and flag dialect selected for native-format
	// outputs. It is independent of the host shell and remains empty for named
	// embedded/WebAssembly targets that drive their linker directly.
	Toolchain NativeToolchain
	// WasmProfile is the selected memory/host ABI pair. WasmProvider identifies
	// the concrete host implementation without creating another source profile.
	// Both values participate in package-cache identity.
	WasmProfile  WasmProfile
	WasmProvider WasmProvider

	// Additional fields from target configuration
	BuildTags      []string
	GOOS           string
	GOARCH         string
	Libc           string
	Linker         string // Link command: compiler driver or target-specific raw linker
	LinkerArgs     []string
	LinkerIdentity string
	ExtraFiles     []string // Extra files to compile and link (e.g., .s, .c files)
	ClangRoot      string   // Root directory of custom/ESP clang installation
	ClangBinPath   string   // Path to clang binary directory
	// DefaultStackSize is the target's default-stack-size, used by baremetal
	// schedulers as the goroutine stack default.
	DefaultStackSize int64
	SDKPath          string // Resolved macOS SDK, Linux sysroot, or WASI sysroot path
	Sysroot          string // Resolved Linux/WASI sysroot path when set

	LLVMTarget   string   // LLVM Target triple
	TargetABI    string   // RISC-V Target ABI (e.g., "lp64", "lp64d")
	BinaryFormat string   // Binary format (e.g., "elf", "esp32", "uf2")
	FormatDetail string   // For uf2, the uf2FamilyID
	Emulator     string   // Emulator command template (e.g., "qemu-system-arm -M {} -kernel {}")
	GDB          []string // GDB command candidates in preference order
	DebugInfo    DebugInfoPolicy
	WasmPostLink WasmPostLink
	WasmRuntime  WasmRuntime
	// WASIInitialMemory is a target default applied at final link only when
	// explicit linker arguments do not already select an initial memory/heap.
	WASIInitialMemory uint64

	// Flashing/Debugging configuration
	Device DeviceConfig
}

// NativeOptions converts an Export into dev's toolchain.NativeOptions so
// callers can anchor toolchain.ResolveNative on the selected Clang/SDK.
func (e Export) NativeOptions(cacheDir string, spec *target.Spec) toolchain.NativeOptions {
	clangPath := e.CC
	if e.ClangRoot != "" {
		bin := "clang"
		if runtime.GOOS == "windows" {
			bin = "clang.exe"
		}
		clangPath = filepath.Join(e.ClangRoot, "bin", bin)
	}
	return toolchain.NativeOptions{
		Target:   spec,
		Clang:    clangPath,
		CacheDir: cacheDir,
	}
}

// NativeToolchainHint builds a dev toolchain.NativeToolchain populated with
// paths resolved by crosscompile (Clang, ClangXX, Linker, SDKPath, EspClang).
func (e Export) NativeToolchainHint() *toolchain.NativeToolchain {
	nt := &toolchain.NativeToolchain{
		Clang:   e.CC,
		ClangXX: e.CXX,
		Linker:  e.Linker,
		SDKPath: e.SDKPath,
	}
	if nt.SDKPath == "" {
		nt.SDKPath = e.Sysroot
	}
	if e.ClangRoot != "" {
		exe := "clang"
		exeXX := "clang++"
		if runtime.GOOS == "windows" {
			exe = "clang.exe"
			exeXX = "clang++.exe"
		}
		espBin := filepath.Join(e.ClangRoot, "bin", exe)
		nt.EspClang = espBin
		if nt.Clang == "" {
			nt.Clang = espBin
		}
		if nt.ClangXX == "" {
			nt.ClangXX = filepath.Join(e.ClangRoot, "bin", exeXX)
		}
	}
	return nt
}

// WasmRuntime describes entry behavior implemented by the selected runtime.
type WasmRuntime struct {
	// RunMainTask asks the host-provided entry point to invoke LLGo's logical
	// Go main task. Emscripten's PROXY_TO_PTHREAD owns main in worker mode.
	RunMainTask bool
}

// NativeToolchain describes the externally visible ABI and the tools used to
// produce a native object. Keep these choices explicit: in particular, a
// Windows host does not imply either the MSVC or MinGW ABI.
type NativeToolchain struct {
	ABI            PlatformABI
	ObjectFormat   ObjectFormat
	Driver         DriverFlavor
	Linker         LinkerFlavor
	TargetTriple   string
	CRT            CRTFlavor
	CXXRuntime     CXXRuntimeFlavor
	SDKVersion     string
	CRTVersion     string
	ToolsetVersion string
}

// WasmProfile is a hosted memory ABI and host ABI pair. C interoperability is
// a capability of the profile rather than a separate profile family.
type WasmProfile string

const (
	// WASIThreadedEmulator runs shared-memory modules with standard Wasm EH
	// and SIMD. Wasmer chooses an available backend; the pinned Windows CLI
	// uses V8 and supported Unix builds prefer Cranelift for these modules.
	// wasi-libc manages its own heap inside the module memory.
	// The runner resolves the working-directory preopen to an absolute path
	// before execution and also grants Go's default /tmp directory.
	WASIThreadedEmulator     = `wasmer run --enable-exceptions --enable-simd --stack-size=1048576 --volume=. --volume=/tmp "{}"`
	defaultWASIStackFlag     = "stack-size=10485760"
	defaultWASIMaxMemoryFlag = "-Wl,--max-memory=536870912"

	WasmProfileNone WasmProfile = ""
	WasmProfileJ32  WasmProfile = "j32"
	WasmProfileJ64  WasmProfile = "j64"
	WasmProfileW32  WasmProfile = "w32"

	WasmProviderNone       WasmProvider = ""
	WasmProviderGoJS       WasmProvider = "gojs"
	WasmProviderEmscripten WasmProvider = "emscripten"
	WasmProviderWASI       WasmProvider = "wasi"

	emscriptenBrowserEnvironment = "-sENVIRONMENT=web,worker"
	emscriptenNamedEnvironment   = "-sENVIRONMENT=web,worker,node"
	emscriptenAllowTableGrowth   = "-sALLOW_TABLE_GROWTH=1"
	emscriptenAsyncifyImports    = "-sASYNCIFY_IMPORTS=llgo_wasm_host_wait_async,ffi_call_js"
	emscriptenAsyncifyRemove     = `-sASYNCIFY_REMOVE=["*PushCallerLocationFrameWasm*","*RecordCallerLocationWasm*","*RecordPanicLocationWasm*","*PushCallerLocationFrameID*","*RecordCallerLocationID*","*RecordPanicLocationID*","*tinygogc*Alloc*"]`
	wasm32LibffiRelDir           = "runtime/internal/clite/ffi/wasm32"
	wasm64LibffiRelDir           = "runtime/internal/clite/ffi/wasm64"
)

func (profile WasmProfile) valid() bool {
	switch profile {
	case WasmProfileNone, WasmProfileJ32, WasmProfileJ64, WasmProfileW32:
		return true
	default:
		return false
	}
}

// WasmProvider selects imports, host glue, and packaging for a profile.
type WasmProvider string

func (provider WasmProvider) valid() bool {
	switch provider {
	case WasmProviderNone, WasmProviderGoJS, WasmProviderEmscripten, WasmProviderWASI:
		return true
	default:
		return false
	}
}

func validWasmSelection(profile WasmProfile, provider WasmProvider) bool {
	if !profile.valid() || !provider.valid() {
		return false
	}
	switch profile {
	case WasmProfileNone:
		return provider == WasmProviderNone
	case WasmProfileJ32:
		return provider == WasmProviderGoJS || provider == WasmProviderEmscripten
	case WasmProfileJ64:
		return provider == WasmProviderEmscripten
	case WasmProfileW32:
		return provider == WasmProviderWASI
	default:
		return false
	}
}

type PlatformABI string

const (
	PlatformABIUnknown PlatformABI = ""
	PlatformABIGNU     PlatformABI = "gnu"
	PlatformABIDarwin  PlatformABI = "darwin"
	PlatformABIMsvc    PlatformABI = "msvc"
)

type ObjectFormat string

const (
	ObjectFormatUnknown ObjectFormat = ""
	ObjectFormatELF     ObjectFormat = "elf"
	ObjectFormatMachO   ObjectFormat = "macho"
	ObjectFormatCOFF    ObjectFormat = "coff"
)

type DriverFlavor string

const (
	DriverFlavorUnknown  DriverFlavor = ""
	DriverFlavorClangGNU DriverFlavor = "clang"
)

type LinkerFlavor string

const (
	LinkerFlavorUnknown  LinkerFlavor = ""
	LinkerFlavorELFLLD   LinkerFlavor = "ld.lld"
	LinkerFlavorMachO    LinkerFlavor = "ld64.lld"
	LinkerFlavorCOFFLLD  LinkerFlavor = "lld-link"
	LinkerFlavorMinGWLLD LinkerFlavor = "mingw-lld"
)

type CRTFlavor string

const (
	CRTFlavorUnknown CRTFlavor = ""
	CRTFlavorUCRT    CRTFlavor = "ucrt"
)

type CXXRuntimeFlavor string

const (
	CXXRuntimeUnknown CXXRuntimeFlavor = ""
	CXXRuntimeMSVC    CXXRuntimeFlavor = "msvc"
)

// WasmPostLink describes transformations required after the core module is
// linked. Build orchestration owns tool discovery and atomic output handling.
type WasmPostLink struct {
	Asyncify bool
}

// DebugInfoCapability describes whether the selected linker and its linked
// output format can retain DWARF.
type DebugInfoCapability uint8

const (
	DebugInfoRetainable DebugInfoCapability = iota
	DebugInfoUnavailable
)

// DebugInfoPolicy describes how a selected linker handles debug information.
type DebugInfoPolicy struct {
	Capability          DebugInfoCapability
	OmitLinkFlags       []string
	PreserveLinkFlags   []string
	PreserveDriverFlags []string
}

func (p DebugInfoPolicy) CanRetain() bool {
	return p.Capability == DebugInfoRetainable
}

func nativeToolchain(goos string) NativeToolchain {
	switch goos {
	case "darwin":
		return NativeToolchain{
			ABI:          PlatformABIDarwin,
			ObjectFormat: ObjectFormatMachO,
			Driver:       DriverFlavorClangGNU,
			Linker:       LinkerFlavorMachO,
		}
	case "linux":
		return NativeToolchain{
			ABI:          PlatformABIGNU,
			ObjectFormat: ObjectFormatELF,
			Driver:       DriverFlavorClangGNU,
			Linker:       LinkerFlavorELFLLD,
		}
	case "windows":
		return NativeToolchain{
			ABI:          PlatformABIMsvc,
			ObjectFormat: ObjectFormatCOFF,
			Driver:       DriverFlavorClangGNU,
			Linker:       LinkerFlavorCOFFLLD,
		}
	default:
		return NativeToolchain{}
	}
}

func driverDebugInfoPolicy() DebugInfoPolicy {
	return DebugInfoPolicy{
		OmitLinkFlags:       []string{"-Wl,-S"},
		PreserveDriverFlags: []string{"-gdwarf-4"},
	}
}

func nativeDebugInfoPolicy(toolchain NativeToolchain) DebugInfoPolicy {
	policy := driverDebugInfoPolicy()
	switch toolchain.Linker {
	case LinkerFlavorMachO, LinkerFlavorELFLLD, LinkerFlavorMinGWLLD:
	case LinkerFlavorCOFFLLD:
		policy.OmitLinkFlags = []string{"-Wl,/debug:none"}
		policy.PreserveLinkFlags = []string{"-Wl,/debug:dwarf"}
	default:
		policy.OmitLinkFlags = nil
	}
	return policy
}

func targetDebugInfoPolicy(linker, llvmTarget string) DebugInfoPolicy {
	switch linker {
	case "ld.lld":
		if !strings.HasPrefix(llvmTarget, "wasm") {
			return DebugInfoPolicy{OmitLinkFlags: []string{"-S"}}
		}
	case "wasm-ld":
		if strings.HasPrefix(llvmTarget, "wasm") {
			return DebugInfoPolicy{OmitLinkFlags: []string{"-S"}}
		}
	}
	return DebugInfoPolicy{Capability: DebugInfoUnavailable}
}

func ltoLinkerOptFlag(level OptLevel) string {
	switch level {
	case OptO0, OptO1, OptO2, OptO3:
		return "--lto-" + level.Name()
	case OptOs, OptOz:
		return "--lto-O2"
	default:
		return ""
	}
}

func coffLTOLevel(level OptLevel) string {
	switch level {
	case OptO0:
		return "0"
	case OptO1:
		return "1"
	case OptO3:
		return "3"
	default:
		return "2"
	}
}

func nativeLLDFlags(toolchain NativeToolchain, level OptLevel, ltoMode LTOMode) []string {
	flags := []string{"-fuse-ld=lld"}
	if toolchain.Linker == LinkerFlavorCOFFLLD {
		flags = append(flags,
			"-Wl,/errorlimit:0",
			"-Wl,/opt:noicf",
		)
	} else {
		flags = append(flags,
			"-Wl,--error-limit=0",
			"-Wl,--icf=none",
		)
	}
	if !ltoMode.Enabled() {
		return flags
	}
	flags = append(flags, ltoMode.ClangFlag())
	if toolchain.Linker == LinkerFlavorCOFFLLD {
		flags = append(flags, "-Wl,/opt:lldlto="+coffLTOLevel(level))
	} else if optFlag := ltoLinkerOptFlag(level); optFlag != "" {
		flags = append(flags, "-Wl,"+optFlag)
	}
	return flags
}

func nativeSectionFlags(toolchain NativeToolchain) (ccflags, ldflags []string) {
	switch toolchain.ObjectFormat {
	case ObjectFormatMachO:
		return nil, []string{"-Xlinker", "-dead_strip"}
	case ObjectFormatCOFF:
		if toolchain.ABI == PlatformABIGNU {
			return []string{"-fdata-sections", "-ffunction-sections"}, []string{
				"-fdata-sections",
				"-ffunction-sections",
				"-Wl,--gc-sections",
			}
		}
		return []string{"-fdata-sections", "-ffunction-sections"}, []string{
			"-fdata-sections",
			"-ffunction-sections",
			"--rtlib=compiler-rt",
			"-Wl,/opt:ref",
			"-llegacy_stdio_definitions",
		}
	default:
		return []string{"-fdata-sections", "-ffunction-sections"}, []string{
			"-fdata-sections",
			"-ffunction-sections",
			"-Xlinker",
			"--gc-sections",
			"-latomic",
			"-lpthread",
			"-ldl",
		}
	}
}

// EnableWasmReflectLibffi keeps the JS closure replay entries outside Asyncify.
func EnableWasmReflectLibffi(export *Export) error {
	for i, flag := range export.LDFLAGS {
		if flag == emscriptenAsyncifyRemove {
			export.LDFLAGS[i] = strings.TrimSuffix(flag, "]") +
				`,"llgo_reflect_bind0_js","llgo_reflect_bind1_js","llgo_reflect_bindn_js"]`
			return nil
		}
	}
	return errors.New("JavaScript libffi reflection requires Emscripten Asyncify")
}
