package crosscompile

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/xgo-dev/llgo/target"
)

// URLs and configuration that can be overridden for testing.
var (
	wasiSdkUrl      = "https://github.com/WebAssembly/wasi-sdk/releases/download/wasi-sdk-25/wasi-sdk-25.0-x86_64-macos.tar.gz"
	wasiMacosSubdir = "wasi-sdk-25.0-x86_64-macos"
	espClangBaseUrl = "https://github.com/" + espPins.Repository + "/releases/download"
	espClangVersion = espPins.Release
	espClangSHA256  = espClangChecksums()
)

// UseOptions configures explicit crosscompile resolution without relying on
// process-wide global cache or root state.
type UseOptions struct {
	GOOS          string
	GOARCH        string
	GOARM         string
	TargetName    string
	Spec          *target.Spec // Optional pre-resolved target.Spec
	ForceEspClang bool
	OptLevel      OptLevel
	LTO           LTOMode
	GoGlobalDCE   bool
	NativeInput   NativeToolchainInput
	Sysroot       string            // Optional explicit Linux cross-compile sysroot path
	LinuxSysroot  *LinuxSysrootSpec // Optional downloadable Linux cross-compile sysroot spec
	Env           EnvConfig
}

func appendEmscriptenLibffiSearchPath(export *Export, llgoRoot string, wasmProfile WasmProfile) {
	if llgoRoot == "" {
		return
	}
	dir := wasm32LibffiRelDir
	if wasmProfile == WasmProfileJ64 {
		dir = wasm64LibffiRelDir
	}
	export.LDFLAGS = append(export.LDFLAGS, "-L"+filepath.Join(llgoRoot, dir))
}

func appendUniqueStrings(dst []string, values ...string) []string {
	for _, value := range values {
		if value != "" && !slices.Contains(dst, value) {
			dst = append(dst, value)
		}
	}
	return dst
}

func usesNativePlatformToolchain(hostGOOS, hostGOARCH, targetGOOS, targetGOARCH string, resolveWindows bool) bool {
	if targetGOOS == "windows" && resolveWindows {
		return true
	}
	return hostGOOS == targetGOOS && hostGOARCH == targetGOARCH
}

func use(goos, goarch string, forceEspClang bool, level OptLevel, ltoMode LTOMode, goGlobalDCE bool) (Export, error) {
	return useWithGOARM(goos, goarch, "", forceEspClang, level, ltoMode, goGlobalDCE)
}

func useWithGOARM(goos, goarch, goarm string, forceEspClang bool, level OptLevel, ltoMode LTOMode, goGlobalDCE bool) (Export, error) {
	return useWithGOARMAndToolchain(EnvConfig{}, goos, goarch, goarm, forceEspClang, level, ltoMode, goGlobalDCE, NativeToolchainInput{}, "", nil, WasmProfileNone, WasmProviderNone)
}

func useWithGOARMAndToolchain(
	cfg EnvConfig,
	goos, goarch, goarm string,
	forceEspClang bool,
	level OptLevel,
	ltoMode LTOMode,
	goGlobalDCE bool,
	nativeInput NativeToolchainInput,
	explicitSysroot string,
	linuxSysrootSpec *LinuxSysrootSpec,
	wasmProfile WasmProfile,
	wasmProvider WasmProvider,
) (export Export, err error) {
	if !validWasmSelection(wasmProfile, wasmProvider) {
		return export, fmt.Errorf("unsupported WebAssembly profile/provider %q/%q", wasmProfile, wasmProvider)
	}
	targetTriple := TargetTripleWithGOARM(goos, goarch, goarm)
	switch wasmProfile {
	case WasmProfileJ32:
		targetTriple = "wasm32-unknown-emscripten"
	case WasmProfileJ64:
		targetTriple = "wasm64-unknown-emscripten"
	case WasmProfileW32:
		targetTriple = "wasm32-unknown-wasip1"
	}
	llgoRoot := cfg.ResolveLLGORoot()
	nativePlatformToolchain := usesNativePlatformToolchain(
		runtime.GOOS, runtime.GOARCH, goos, goarch, nativeInput.ResolveWindows,
	)

	var linuxSysroot LinuxSysroot
	if goos == "linux" {
		spec := &target.Spec{GOOS: goos, GOARCH: goarch, Triple: targetTriple}
		if linuxSysrootSpec != nil {
			dl := *linuxSysrootSpec
			if dl.Triple == "" {
				dl.Triple = targetTriple
			}
			linuxSysroot, err = EnsureLinuxSysroot(cfg, dl)
			if err != nil {
				return export, err
			}
		} else {
			linuxSysroot, err = ResolveLinuxSysroot(cfg, spec, explicitSysroot)
			if err != nil {
				return export, err
			}
		}
		if linuxSysroot.Path != "" {
			nativePlatformToolchain = true
		}
	}

	var clangRoot string
	if goarch != "wasm" && !(nativePlatformToolchain && goos == "windows") {
		clangRoot, err = ResolveESPClangRoot(cfg, forceEspClang)
		if err != nil {
			return
		}
	}

	export.ClangRoot = clangRoot
	if clangRoot != "" {
		export.ClangBinPath = filepath.Join(clangRoot, "bin")
		export.CC = filepath.Join(clangRoot, "bin", "clang++")
	} else {
		export.CC = "clang++"
	}

	if nativePlatformToolchain {
		if goos == "windows" {
			export, err = resolveWindowsToolchain(goarch, nativeInput, probeNativeTool)
			if err != nil {
				return
			}
			targetTriple = export.Toolchain.TargetTriple
			clangRoot = ""
			export.ClangRoot = ""
			export.ClangBinPath = ""
		} else {
			export.Toolchain = nativeToolchain(goos)
			export.Toolchain.TargetTriple = targetTriple
			if len(nativeInput.ExternalLinker) != 0 {
				export.Linker = nativeInput.ExternalLinker[0]
				export.LinkerArgs = slices.Clone(nativeInput.ExternalLinker[1:])
			}
			export.LDFLAGS = slices.Clone(nativeInput.ExternalFlags)
		}
		export.LLVMTarget = targetTriple
		export.DebugInfo = nativeDebugInfoPolicy(export.Toolchain)
		externalLDFlags := slices.Clone(export.LDFLAGS)
		export.LDFLAGS = []string{
			"-target", targetTriple,
			"-Qunused-arguments",
			"-Wno-unused-command-line-argument",
		}
		export.LDFLAGS = append(export.LDFLAGS, nativeLLDFlags(export.Toolchain, level, ltoMode)...)
		if clangRoot != "" {
			clangLib := filepath.Join(clangRoot, "lib")
			clangInc := filepath.Join(clangRoot, "include")
			export.CFLAGS = append(export.CFLAGS, "-I"+clangInc)
			export.LDFLAGS = append(export.LDFLAGS, "-L"+clangLib)
			switch goos {
			case "darwin", "linux":
				export.LDFLAGS = append(export.LDFLAGS, "-Wl,-rpath,"+clangLib)
			case "windows":
			default:
				export.LDFLAGS = append(export.LDFLAGS, "-Wl,-rpath,"+clangLib)
			}
		}
		export.CCFLAGS = []string{
			level.Flag(),
			"-target", targetTriple,
			"-Qunused-arguments",
			"-Wno-unused-command-line-argument",
			"-fno-omit-frame-pointer",
		}
		if ltoMode.Enabled() {
			export.CCFLAGS = append(export.CCFLAGS, ltoMode.ClangFlag())
		}
		if ltoMode == LTOFull && goGlobalDCE {
			export.CCFLAGS = append(export.CCFLAGS, "-fvirtual-function-elimination", "-fwhole-program-vtables")
		}

		if goos == "darwin" {
			sdk, sysrootErr := ResolveMacOSSDK(cfg)
			if sysrootErr != nil {
				err = fmt.Errorf("failed to get macOS SDK path: %w", sysrootErr)
				return
			}
			export.CCFLAGS = append(export.CCFLAGS, "-isysroot", sdk.Path)
			export.LDFLAGS = append(export.LDFLAGS, "-isysroot", sdk.Path, "--sysroot="+sdk.Path)
			export.Toolchain.SDKVersion = sdk.Version
			export.SDKPath = sdk.Path
		} else if goos == "linux" && linuxSysroot.Path != "" {
			ApplyLinuxSysrootFlags(&export, linuxSysroot)
		}

		ccflags, ldflags := nativeSectionFlags(export.Toolchain)
		export.CCFLAGS = append(export.CCFLAGS, ccflags...)
		export.LDFLAGS = append(export.LDFLAGS, ldflags...)
		export.LDFLAGS = append(export.LDFLAGS, externalLDFlags...)
		return
	}

	if goarch != "wasm" {
		return
	}
	if wasmProfile == WasmProfileNone {
		switch goos {
		case "js":
			wasmProfile, wasmProvider = WasmProfileJ32, WasmProviderGoJS
			targetTriple = "wasm32-unknown-emscripten"
		case "wasip1":
			wasmProfile, wasmProvider = WasmProfileW32, WasmProviderWASI
			targetTriple = "wasm32-unknown-wasip1"
		default:
			return export, fmt.Errorf("GOOS=%s GOARCH=wasm has no supported hosted profile", goos)
		}
	}
	export.WasmProfile = wasmProfile
	export.WasmProvider = wasmProvider
	export.LLVMTarget = targetTriple
	if wasmProvider == WasmProviderWASI {
		export.BuildTags = appendUniqueStrings(export.BuildTags, "llgo.wasm.wasi")
	}
	export.DebugInfo = driverDebugInfoPolicy()

	switch goos {
	case "wasip1":
		wasiSdkRoot := ""
		if llgoRoot != "" {
			wasiSdkRoot = filepath.Join(llgoRoot, "crosscompile", "wasi-libc")
		}
		if wasiSdkRoot == "" || !fileExists(wasiSdkRoot) {
			sdkDir := filepath.Join(cfg.CrosscompileCacheDir(), TargetTripleWithGOARM(goos, goarch, ""))
			if wasiSdkRoot, err = checkDownloadAndExtractWasiSDK(sdkDir); err != nil {
				return
			}
		}
		triple := "wasm32-wasip1-threads"
		clangTriple := triple

		sysrootDir := filepath.Join(wasiSdkRoot, "share", "wasi-sysroot")
		libclangDir := filepath.Join(wasiSdkRoot, "lib", "clang", "19")
		includeDir := filepath.Join(sysrootDir, "include", triple)
		libDir := filepath.Join(sysrootDir, "lib", triple)

		export.Sysroot = sysrootDir
		export.SDKPath = sysrootDir
		export.CCFLAGS = []string{
			level.Flag(),
			"-target", clangTriple,
			"--sysroot=" + sysrootDir,
			"-resource-dir=" + libclangDir,
			"-matomics",
			"-mbulk-memory",
			"-pthread",
		}
		if ltoMode.Enabled() {
			export.CCFLAGS = append(export.CCFLAGS, ltoMode.ClangFlag())
		}
		export.CFLAGS = []string{
			"-I" + includeDir,
			"-Qunused-arguments",
			"-Wno-unused-command-line-argument",
		}
		export.LDFLAGS = append(export.LDFLAGS, export.CCFLAGS...)
		export.LDFLAGS = append(export.LDFLAGS, "-fwasm-exceptions")
		if ltoMode.Enabled() {
			if optFlag := ltoLinkerOptFlag(level); optFlag != "" {
				export.LDFLAGS = append(export.LDFLAGS, "-Wl,"+optFlag)
			}
			export.LDFLAGS = append(export.LDFLAGS, "-Wl,--mllvm=-exception-model=wasm")
			export.LDFLAGS = append(export.LDFLAGS, "-Xlinker", "--mllvm=-mattr=+atomics,+bulk-memory,+exception-handling")
			export.LDFLAGS = append(export.LDFLAGS, "-Wl,--mllvm=-wasm-enable-sjlj")
			export.LDFLAGS = append(export.LDFLAGS, "-Wl,--mllvm=-wasm-use-legacy-eh=false")
		}
		export.CCFLAGS = append(
			export.CCFLAGS,
			"-fwasm-exceptions",
			"-mllvm", "-wasm-enable-sjlj",
			"-mllvm", "-wasm-use-legacy-eh=false",
		)
		export.LDFLAGS = append(export.LDFLAGS, []string{
			"-Wno-override-module",
			"-Wl,--error-limit=0",
			"-L" + libDir,
			"-Wl,--allow-undefined",
			"-Wl,--export-memory",
			"-Wl,--stack-first",
			"-mbulk-memory",
			"-mmultimemory",
			"-z", defaultWASIStackFlag,
			"-Wl,--export=malloc", "-Wl,--export=free",
			"-lc",
			"-lcrypt",
			"-lm",
			"-lrt",
			"-lutil",
			"-lsetjmp",
			"-lwasi-emulated-mman",
			"-lwasi-emulated-getpid",
			"-lwasi-emulated-process-clocks",
			"-lwasi-emulated-signal",
		}...)
		export.BuildTags = append(export.BuildTags, "llgo.wasi_threads")
		export.LDFLAGS = append(
			export.LDFLAGS,
			defaultWASIMaxMemoryFlag,
			"-Wl,--import-memory",
			"-lpthread",
		)

	case "js":
		export.CC = "emcc"
		export.CCFLAGS = []string{
			level.Flag(),
			"-target", targetTriple,
			"-Qunused-arguments",
			"-Wno-unused-command-line-argument",
		}
		export.CFLAGS = []string{}
		export.LDFLAGS = []string{
			level.Flag(),
			"-target", targetTriple,
			"-Wno-override-module",
			"-Wl,--error-limit=0",
			"-s", "ALLOW_MEMORY_GROWTH=1",
			"-Wl,--allow-undefined",
			emscriptenBrowserEnvironment,
			"-DPLATFORM_WEB",
			"-sEXPORT_KEEPALIVE=1",
			"-sEXPORT_ES6=1",
			"-sNODE_HOST_ENV=1",
			"-sALLOW_MEMORY_GROWTH=1",
			emscriptenAllowTableGrowth,
			"-sRESERVED_FUNCTION_POINTERS=1",
			"-sEXPORTED_RUNTIME_METHODS=cwrap,allocateUTF8,stringToUTF8,UTF8ToString,FS,setValue,getValue,ENV",
			"-sWASM=1",
			"-sEXPORT_ALL=1",
			"-sASYNCIFY=1",
			emscriptenAsyncifyImports,
			emscriptenAsyncifyRemove,
			"-sSTACK_SIZE=5242880",
			"-sSTACK_OVERFLOW_CHECK=2",
		}
		if ltoMode.Enabled() {
			export.CCFLAGS = append(export.CCFLAGS, ltoMode.ClangFlag())
			export.LDFLAGS = append(export.LDFLAGS, ltoMode.ClangFlag())
			if optFlag := ltoLinkerOptFlag(level); optFlag != "" {
				export.LDFLAGS = append(export.LDFLAGS, "-Wl,"+optFlag)
			}
		}
		appendEmscriptenLibffiSearchPath(&export, llgoRoot, wasmProfile)
	default:
		err = errors.New("unsupported GOOS for WebAssembly: " + goos)
		return
	}
	return
}

// Use resolves crosscompile configuration from GOOS/GOARCH or a named target.
func Use(goos, goarch, targetName string, forceEspClang bool, level OptLevel, ltoMode LTOMode, goGlobalDCE bool) (Export, error) {
	return UseWithGOARM(goos, goarch, "", targetName, forceEspClang, level, ltoMode, goGlobalDCE)
}

// UseWithGOARM is Use with an explicit Go ARM architecture setting.
func UseWithGOARM(goos, goarch, goarm, targetName string, forceEspClang bool, level OptLevel, ltoMode LTOMode, goGlobalDCE bool) (Export, error) {
	return UseWithGOARMAndToolchain(goos, goarch, goarm, targetName, forceEspClang, level, ltoMode, goGlobalDCE, NativeToolchainInput{})
}

// UseWithGOARMAndToolchain is UseWithGOARM with explicit Go-compatible native
// compiler commands.
func UseWithGOARMAndToolchain(goos, goarch, goarm, targetName string, forceEspClang bool, level OptLevel, ltoMode LTOMode, goGlobalDCE bool, nativeInput NativeToolchainInput) (Export, error) {
	return UseWithConfig(UseOptions{
		GOOS:          goos,
		GOARCH:        goarch,
		GOARM:         goarm,
		TargetName:    targetName,
		ForceEspClang: forceEspClang,
		OptLevel:      level,
		LTO:           ltoMode,
		GoGlobalDCE:   goGlobalDCE,
		NativeInput:   nativeInput,
	})
}

// UseSpec builds a crosscompile Export directly from a resolved dev *target.Spec.
func UseSpec(spec *target.Spec, opts UseOptions) (Export, error) {
	if spec == nil {
		return Export{}, errors.New("target spec cannot be nil")
	}
	opts.Spec = spec
	return UseWithConfig(opts)
}

// UseWithConfig resolves crosscompile configuration with explicit UseOptions
// and EnvConfig.
func UseWithConfig(opts UseOptions) (export Export, err error) {
	if opts.Spec == nil && opts.TargetName == "" {
		return useWithGOARMAndToolchain(
			opts.Env, opts.GOOS, opts.GOARCH, opts.GOARM,
			opts.ForceEspClang, opts.OptLevel, opts.LTO, opts.GoGlobalDCE,
			opts.NativeInput, opts.Sysroot, opts.LinuxSysroot,
			WasmProfileNone, WasmProviderNone,
		)
	}

	spec := opts.Spec
	targetName := opts.TargetName
	if spec == nil {
		spec, err = target.ResolveWithTargetsDir("", "", targetName, opts.Env.ResolveTargetsDir())
		if err != nil {
			return export, fmt.Errorf("failed to resolve target %s: %w", targetName, err)
		}
	}
	if targetName == "" {
		targetName = spec.Name
	}

	wasmProfile := WasmProfile(spec.WasmProfile)
	wasmProvider := WasmProvider(spec.WasmProvider)
	if wasmProfile == WasmProfileNone && wasmProvider == WasmProviderNone {
		if !spec.IsBareMetal() && !spec.IsWasm() && opts.TargetName == "" {
			return useWithGOARMAndToolchain(
				opts.Env, spec.GOOS, spec.GOARCH, opts.GOARM,
				ShouldUseESPClang(spec, ESPClangPolicy{ForceEspClang: opts.ForceEspClang}),
				opts.OptLevel, opts.LTO, opts.GoGlobalDCE,
				opts.NativeInput, opts.Sysroot, opts.LinuxSysroot,
				WasmProfileNone, WasmProviderNone,
			)
		}
		return useTarget(opts.Env, targetName, spec, opts.OptLevel, opts.LTO, compileWithConfig)
	}
	if !validWasmSelection(wasmProfile, wasmProvider) {
		return export, fmt.Errorf("target %q has unsupported WebAssembly profile/provider %q/%q", targetName, spec.WasmProfile, spec.WasmProvider)
	}
	export, err = useWithGOARMAndToolchain(
		opts.Env, spec.GOOS, spec.GOARCH, "",
		false, opts.OptLevel, opts.LTO, opts.GoGlobalDCE,
		opts.NativeInput, "", nil,
		wasmProfile, wasmProvider,
	)
	if err != nil {
		return export, err
	}
	if export.LLVMTarget != spec.Triple {
		return export, fmt.Errorf(
			"target %q declares LLVM target %q, but WebAssembly profile/provider %q/%q requires %q",
			targetName, spec.Triple, wasmProfile, wasmProvider, export.LLVMTarget,
		)
	}
	export.GOOS = spec.GOOS
	export.GOARCH = spec.GOARCH
	export.Emulator = ExpandTemplate(spec.Emulator, BuildEnvMap(opts.Env.ResolveLLGORoot()), "{}")
	if wasmProvider == WasmProviderWASI && (targetName == "wasi" || targetName == "wasip1") {
		export.Emulator = WASIThreadedEmulator
	}
	export.BuildTags = appendUniqueStrings(export.BuildTags, spec.BuildTags...)
	if wasmProvider == WasmProviderWASI {
		export.WASIInitialMemory = spec.WasmInitialMemory
		for i, flag := range export.LDFLAGS {
			switch {
			case flag == defaultWASIStackFlag && spec.WasmStackSize != 0:
				export.LDFLAGS[i] = fmt.Sprintf("stack-size=%d", spec.WasmStackSize)
			case flag == defaultWASIMaxMemoryFlag && spec.WasmMaxMemory != 0:
				export.LDFLAGS[i] = fmt.Sprintf("-Wl,--max-memory=%d", spec.WasmMaxMemory)
			}
		}
	}
	if wasmProvider == WasmProviderEmscripten {
		for i, flag := range export.LDFLAGS {
			if flag == emscriptenBrowserEnvironment {
				export.LDFLAGS[i] = emscriptenNamedEnvironment
			}
		}
		export.LDFLAGS = appendUniqueStrings(export.LDFLAGS, "-sEXIT_RUNTIME=1")
	}
	return export, nil
}
