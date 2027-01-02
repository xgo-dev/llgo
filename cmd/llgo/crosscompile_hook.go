package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"

	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func crosscompileEnvConfig(cfg build.Config, fileEnv map[string]string, wd string) crosscompile.EnvConfig {
	cacheDir := strings.TrimSpace(cfg.CacheDir)
	if cacheDir == "" {
		cacheDir = pickEnvValue("LLGO_CACHE", fileEnv, "")
	}
	llgoRoot := resolveEffectiveLLGORootInDirWithCache(fileEnv, wd, cacheDir)
	return crosscompile.EnvConfig{
		CacheDir: cacheDir,
		LLGORoot: llgoRoot,
		Getenv: func(k string) string {
			return pickEnvValue(k, fileEnv, "")
		},
	}
}

func findClangInESPDir(root string) string {
	if root == "" {
		return ""
	}
	names := []string{"clang"}
	if runtime.GOOS == "windows" {
		names = []string{"clang.exe", "clang"}
	}
	for _, name := range names {
		cand := filepath.Join(root, "bin", name)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	return ""
}

func findLocalESPClangRoot(envCfg crosscompile.EnvConfig) string {
	if root := envCfg.ResolveLLGORoot(); root != "" {
		cand := filepath.Join(root, filepath.FromSlash(crosscompile.CrosscompileClangRelPath))
		if findClangInESPDir(cand) != "" {
			return cand
		}
	}
	if plat := crosscompile.GetESPClangPlatform(runtime.GOOS, runtime.GOARCH); plat != "" {
		cand := crosscompile.ESPClangCacheDir(envCfg.ResolveCacheDir(), plat)
		if findClangInESPDir(cand) != "" {
			return cand
		}
	}
	return ""
}

// configureCrossCompileToolchain resolves optional cross-compilation toolchain
// overrides (ESP Clang via -force-esp-clang or Xtensa/local bundle, and Linux
// cross-compilation sysroot via crosscompile.ResolveLinuxSysroot) without
// breaking native host clang discovery or triggering offline CI downloads.
func configureCrossCompileToolchain(cfg *build.Config, fileEnv map[string]string, wd string) (clangOverride string, err error) {
	if cfg == nil || cfg.Target == nil {
		return "", nil
	}
	spec := cfg.Target
	envCfg := crosscompileEnvConfig(*cfg, fileEnv, wd)
	ensureNative := func() *toolchain.NativeToolchain {
		if cfg.Toolchain == nil {
			cfg.Toolchain = &toolchain.Set{}
		}
		if cfg.Toolchain.Native == nil {
			cfg.Toolchain.Native = &toolchain.NativeToolchain{}
		}
		return cfg.Toolchain.Native
	}

	isNamed := spec.Name != "" && spec.Name != spec.GOOS+"/"+spec.GOARCH
	policy := crosscompile.ESPClangPolicy{
		ForceEspClang: cfg.ForceEspClang,
		NamedTarget:   isNamed && !spec.IsWasm(),
	}

	if cfg.ForceEspClang || (!spec.IsWasm() && spec.Caps().Has(target.CapXtensa)) {
		espRoot, rerr := crosscompile.ResolveESPClang(envCfg, spec, policy)
		if rerr != nil {
			return "", fmt.Errorf("resolve esp-clang: %w", rerr)
		}
		if clangBin := findClangInESPDir(espRoot); clangBin != "" {
			nt := ensureNative()
			nt.EspClang = clangBin
			if cfg.ForceEspClang || spec.Caps().Has(target.CapXtensa) {
				clangOverride = clangBin
			}
		} else if cfg.ForceEspClang {
			return "", fmt.Errorf("esp-clang directory %q does not contain bin/clang", espRoot)
		}
	} else if !spec.IsWasm() && spec.IsBareMetal() && crosscompile.ShouldUseESPClang(spec, policy) {
		if localRoot := findLocalESPClangRoot(envCfg); localRoot != "" {
			if clangBin := findClangInESPDir(localRoot); clangBin != "" {
				nt := ensureNative()
				nt.EspClang = clangBin
			}
		}
	}

	if spec.IsLinux() && !spec.IsBareMetal() && (spec.GOOS != runtime.GOOS || spec.GOARCH != runtime.GOARCH) {
		sysroot, serr := crosscompile.ResolveLinuxSysroot(envCfg, spec, "")
		if serr != nil {
			return "", fmt.Errorf("resolve linux sysroot: %w", serr)
		}
		if sysroot.Path != "" {
			nt := ensureNative()
			if nt.SDKPath == "" {
				nt.SDKPath = sysroot.Path
			}
		}
	}

	return clangOverride, nil
}

func configureBareMetalLibs(cfg *build.Config, fileEnv map[string]string, wd, clangPath string) error {
	if cfg == nil || cfg.Target == nil || !cfg.Target.IsBareMetal() {
		return nil
	}
	envCfg := crosscompileEnvConfig(*cfg, fileEnv, wd)
	libs, err := crosscompile.ResolveBareMetalLibs(envCfg, cfg.Target, crosscompile.BareMetalLibOptions{
		ClangPath: clangPath,
		OptLevel:  crosscompile.OptOz,
	})
	if err != nil {
		return fmt.Errorf("resolve bare-metal libraries: %w", err)
	}
	if len(libs.CFlags) == 0 && len(libs.LDFlags) == 0 {
		return nil
	}
	cloned := *cfg.Target
	cloned.CFlags = append(slices.Clone(cfg.Target.CFlags), libs.CFlags...)
	cloned.LDFlags = append(slices.Clone(cfg.Target.LDFlags), libs.LDFlags...)
	cfg.Target = &cloned
	return nil
}

func newDriverForBuildConfig(cfg *build.Config, fileEnv map[string]string, wd string) (*dag.Driver, error) {
	return newDriverForCompilerMode(cfg, fileEnv, wd, modeInProcess, nil)
}

func newDriverForIRConfig(cfg *build.Config, fileEnv map[string]string, wd string, mode compilerMode) (*dag.Driver, error) {
	return newDriverForCompilerModeOpts(cfg, fileEnv, wd, mode, nil, false)
}

func newDriverForCompilerMode(cfg *build.Config, fileEnv map[string]string, wd string, mode compilerMode, trace *dag.ActionTrace) (*dag.Driver, error) {
	return newDriverForCompilerModeOpts(cfg, fileEnv, wd, mode, trace, true)
}

func newDriverForCompilerModeOpts(cfg *build.Config, fileEnv map[string]string, wd string, mode compilerMode, trace *dag.ActionTrace, resolveBareMetalLibs bool) (*dag.Driver, error) {
	clangOverride, err := configureCrossCompileToolchain(cfg, fileEnv, wd)
	if err != nil {
		return nil, err
	}
	effCacheDir := ""
	if cfg != nil {
		effCacheDir = strings.TrimSpace(cfg.CacheDir)
	}
	if effCacheDir == "" {
		effCacheDir = pickEnvValue("LLGO_CACHE", fileEnv, "")
	}
	if effCacheDir == "" {
		dir, err := dag.DefaultCacheDir()
		if err != nil {
			return nil, err
		}
		effCacheDir = dir
	}
	clangPath := clangOverride
	if clangPath == "" {
		clangPath = pickEnvValue("LLGO_CLANG", fileEnv, "")
	}
	be, err := llvm.New(llvm.Config{ClangPath: clangPath, CacheDir: effCacheDir})
	if err != nil {
		return nil, err
	}
	if resolveBareMetalLibs {
		if err := configureBareMetalLibs(cfg, fileEnv, wd, be.ClangPath()); err != nil {
			_ = be.Close()
			return nil, err
		}
	}
	var goTC *toolchain.GoToolchain
	if goroot := pickEnvValue("GOROOT", fileEnv, ""); goroot != "" {
		goTC, err = toolchain.ResolveGo(toolchain.GoOptions{GOROOT: goroot})
		if err != nil {
			_ = be.Close()
			return nil, err
		}
	}
	client, err := mode.client()
	if err != nil {
		_ = be.Close()
		return nil, err
	}
	exePath := ""
	if executablePath != nil {
		exePath, _ = executablePath()
	}
	readOnlyLayers := dag.ResolveReadOnlyLayers(pickEnvValue("LLGO_SYSROOT_CACHE", fileEnv, ""), exePath)
	remoteBackend, remoteReadOnly, err := dag.ResolveRemoteFromEnv(func(k string) string {
		// Keep bearer tokens process-env only so secrets are never read from LLGOENV.
		if k == "LLGO_REMOTE_CACHE_TOKEN" {
			return os.Getenv(k)
		}
		return pickEnvValue(k, fileEnv, "")
	})
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		_ = be.Close()
		return nil, fmt.Errorf("configure remote cache: %w", err)
	}
	drv, err := dag.NewDriver(dag.DriverConfig{
		ActionTrace:    trace,
		Compiler:       client,
		Backend:        be,
		CacheDir:       effCacheDir,
		GoToolchain:    goTC,
		ClangPath:      be.ClangPath(),
		ReadOnlyLayers: readOnlyLayers,
		RemoteCache:    remoteBackend,
		RemoteReadOnly: remoteReadOnly,
	})
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		_ = be.Close()
		return nil, err
	}
	return drv, nil
}
