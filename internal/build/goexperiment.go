package build

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	llplan9asm "github.com/xgo-dev/llgo/internal/plan9asm"
)

// sourceGoConfig records the toolchain and effective feature tags used to select
// source files. Resolve through the selected Go command: experiment defaults,
// aliases, and dependencies belong to that toolchain, not the LLGo executable.
type sourceGoConfig struct {
	GOROOT       string
	GOVERSION    string
	GOEXPERIMENT string
	GOFLAGS      string
	CGO_ENABLED  string
	GOENV        string
	cgoFlags     []string
	GOPATH       string
	GOMODCACHE   string
	GOCACHE      string
	// Preserve the actual SDK setting separately from its canonical cache key.
	originalExperiment string
	// True when `go env GOVERSION` reported a non-standard distro/experiment/devel
	// build (for example Fedora's "go1.26.11 X:strictfipsruntime"). In that case
	// setting GOTOOLCHAIN from GOROOT/VERSION ("go1.26.11") would make cmd/go
	// download a different upstream toolchain whose GOROOT does not match
	// sourcePatchGOROOT.
	nonStandardLauncher bool
	toolTags            []string
}

func resolveSourceGoConfig(commands commandEnv, experiment string, flagsParsed bool, buildFlags ...string) (sourceGoConfig, error) {
	if experiment != "" {
		commands.environ = withEnv(commands.environ, "GOEXPERIMENT="+experiment)
	}
	var cfg sourceGoConfig
	cmd := commands.configure(exec.Command("go", "env", "-json",
		"GOROOT", "GOVERSION", "GOEXPERIMENT", "GOFLAGS",
		"CGO_ENABLED", "GOENV",
		"GOPATH", "GOMODCACHE", "GOCACHE"))
	output, err := cmd.Output()
	if err != nil {
		return cfg, sourceGoConfigError("resolve Go source configuration", err)
	}
	if err := json.Unmarshal(output, &cfg); err != nil {
		return cfg, fmt.Errorf("decode Go source configuration: %w", err)
	}
	if cfg.GOROOT == "" || cfg.GOVERSION == "" {
		return cfg, fmt.Errorf("Go source configuration is missing GOROOT or GOVERSION")
	}
	cfg.nonStandardLauncher = !standardToolchainVersion(cfg.GOVERSION)
	cfg.GOVERSION, err = llplan9asm.AssemblySDKVersion(cfg.GOROOT)
	if err != nil {
		return cfg, fmt.Errorf("read selected SDK version: %w", err)
	}
	cfg.originalExperiment = cfg.GOEXPERIMENT
	cfg.cgoFlags = resolveCgoFlagOverrides(commands, cfg.GOENV)
	// An empty environment value makes cmd/go consult GOENV again. A comma
	// means the same default experiment set but pins that choice even if GOENV
	// changes before the next subprocess starts.
	resolvedExperiment := cfg.GOEXPERIMENT
	if resolvedExperiment == "" {
		resolvedExperiment = ","
	}
	commands.environ = withResolvedGoToolchain(commands.environ, cfg.resolvedToolchainVersion())
	commands.environ = withEnv(commands.environ, "GOROOT="+cfg.GOROOT, "GOEXPERIMENT="+resolvedExperiment)
	// Query the resolved compiler while preserving the invocation's module,
	// workspace, and GOFLAGS settings. The launcher on PATH may be a different
	// Go version, especially when module mode disables toolchain switching.
	if flagsParsed {
		// Native defaults have already been applied by the LLGo command. Keep
		// the original GOFLAGS for cmptest, and exclude them from Go probes.
		commands.environ = withEnv(commands.environ, "GOFLAGS= ")
	}
	goExe := "go"
	if runtime.GOOS == "windows" {
		goExe += ".exe"
	}
	args := append([]string{"list", "-f", "{{join context.ToolTags \",\"}}"}, buildFlags...)
	args = append(args, "unsafe")
	cmd = commands.configure(exec.Command(filepath.Join(cfg.GOROOT, "bin", goExe), args...))
	output, err = cmd.Output()
	if err != nil {
		return cfg, sourceGoConfigError("resolve Go tool tags", err)
	}
	// Start with a non-nil slice so an explicitly empty snapshot stays
	// distinct from an unspecified context, which inherits host tool tags.
	cfg.toolTags = append([]string{}, strings.FieldsFunc(strings.TrimSpace(string(output)), func(r rune) bool { return r == ',' })...)
	slices.Sort(cfg.toolTags)
	cfg.toolTags = slices.Compact(cfg.toolTags)
	// Serialize the effective state rather than the user's spelling, so
	// simd,nosimd and nosimd share a cache entry. Starting with none also freezes
	// defaults for later subprocesses using this same resolved toolchain.
	experiments := []string{"none"}
	for _, tag := range cfg.toolTags {
		if name, ok := strings.CutPrefix(tag, "goexperiment."); ok {
			experiments = append(experiments, name)
		}
	}
	cfg.GOEXPERIMENT = strings.Join(experiments, ",")
	return cfg, nil
}

func sourceGoConfigError(action string, err error) error {
	if exit, ok := err.(*exec.ExitError); ok && len(exit.Stderr) != 0 {
		return fmt.Errorf("%s: %s: %w", action, strings.TrimSpace(string(exit.Stderr)), err)
	}
	return fmt.Errorf("%s: %w", action, err)
}

func (cfg sourceGoConfig) releaseVersion() string { return llplan9asm.SDKReleaseVersion(cfg.GOVERSION) }

func (cfg sourceGoConfig) resolvedToolchainVersion() string {
	if cfg.nonStandardLauncher {
		return ""
	}
	return cfg.GOVERSION
}

var cgoFlagNames = []string{"CGO_CPPFLAGS", "CGO_CFLAGS", "CGO_CXXFLAGS", "CGO_LDFLAGS"}

func resolveCgoFlagOverrides(commands commandEnv, goenv string) []string {
	// cmd/go fills in -O2 -g even with no user configuration. Apply only
	// explicit flags so LLGo's compile profiles supply the default settings.
	saved := make(map[string]string, len(cgoFlagNames))
	if goenv != "" && goenv != "off" {
		// cmd/go ignores missing or unreadable GOENV files. Use the same
		// line format and precedence, including the last duplicate key.
		if content, err := os.ReadFile(resolvePath(commands.dir, goenv)); err == nil {
			for line := range strings.SplitSeq(string(content), "\n") {
				if key, value, ok := strings.Cut(line, "="); ok && slices.Contains(cgoFlagNames, key) {
					saved[key] = value
				}
			}
		}
	}
	var flags []string
	for _, key := range cgoFlagNames {
		value := commands.lookup(key)
		if value == "" {
			value = saved[key]
		}
		if value != "" {
			flags = append(flags, key+"="+value)
		}
	}
	return flags
}

func (cfg sourceGoConfig) apply(environ []string) []string {
	environ = withEnv(withResolvedGoToolchain(environ, cfg.resolvedToolchainVersion()),
		"GOROOT="+cfg.GOROOT,
		"GOEXPERIMENT="+cfg.GOEXPERIMENT,
		"CGO_ENABLED="+cfg.CGO_ENABLED,
	)
	for _, setting := range []struct{ key, value string }{
		{"GOPATH", cfg.GOPATH}, {"GOMODCACHE", cfg.GOMODCACHE}, {"GOCACHE", cfg.GOCACHE},
	} {
		if setting.value != "" {
			environ = withEnv(environ, setting.key+"="+setting.value)
		}
	}
	return withEnv(environ, cfg.cgoFlags...)
}
