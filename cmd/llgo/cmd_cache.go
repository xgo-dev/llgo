package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/toolchain"
)

var defaultSysrootSeedPkgs = []string{
	"bufio",
	"bytes",
	"encoding/json",
	"errors",
	"fmt",
	"io",
	"math",
	"os",
	"path/filepath",
	"sort",
	"strconv",
	"strings",
	"sync",
	"time",
}

func cacheCommand() cliCommand {
	return cliCommand{
		name:    "cache",
		usage:   "llgo cache <stats|export-sysroot> [flags]",
		summary: "inspect build caches or export a precompiled sysroot cache",
		long: strings.Join([]string{
			"Inspect local, read-only sysroot, and remote CAS cache configuration, or",
			"export a portable read-only sysroot cache directory.",
			"",
			"Subcommands:",
			"  stats           inspect local cache, sysroot layers, and remote CAS settings",
			"  export-sysroot  build or copy verified artifacts into a portable sysroot cache",
		}, "\n"),
		run: func(workDir string, args []string, _ io.Reader, stdout, stderr io.Writer) int {
			return runCache(workDir, args, stdout, stderr)
		},
	}
}

func runCache(preWorkDir string, args []string, stdout, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo cache: %v\n", err)
		return code
	}
	if len(rest) == 0 {
		fmt.Fprintln(stderr, "usage: llgo cache <stats|export-sysroot> [flags]")
		return 2
	}
	switch rest[0] {
	case "-h", "-help", "--help":
		fmt.Fprintln(stdout, "usage: llgo cache <stats|export-sysroot> [flags]")
		return 0
	case "stats":
		return runCacheStats(wd, rest[1:], stdout, stderr)
	case "export-sysroot":
		return runCacheExportSysroot(wd, rest[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "llgo cache: unknown subcommand %q (expected stats or export-sysroot)\n", rest[0])
		return 2
	}
}

type cacheStatsReport struct {
	Local          dag.CacheDirStats   `json:"local"`
	ReadOnlyLayers []dag.CacheDirStats `json:"read_only_layers,omitempty"`
	RemoteURL      string              `json:"remote_url,omitempty"`
	RemoteReadOnly bool                `json:"remote_read_only,omitempty"`
	RemoteTokenSet bool                `json:"remote_token_set,omitempty"`
}

func runCacheStats(wd string, args []string, stdout, stderr io.Writer) int {
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo cache stats: read LLGOENV: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("cache stats", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		cacheDir string
		jsonOut  bool
	)
	fs.StringVar(&cacheDir, "cache-dir", "", "on-disk artifact cache directory to inspect")
	fs.BoolVar(&jsonOut, "json", false, "print cache statistics in JSON format")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "llgo cache stats: unexpected positional arguments")
		return 2
	}
	dir := strings.TrimSpace(cacheDir)
	if dir != "" {
		dir = resolvePathFromDir(wd, dir)
	} else {
		dir = pickEnvValue("LLGO_CACHE", fileEnv, "")
	}
	if dir == "" {
		dir, err = dag.DefaultCacheDir()
		if err != nil {
			fmt.Fprintf(stderr, "llgo cache stats: resolve default cache dir: %v\n", err)
			return 1
		}
	}
	localStats, err := dag.InspectCacheDir(dir)
	if err != nil {
		fmt.Fprintf(stderr, "llgo cache stats: %v\n", err)
		return 1
	}

	exePath := ""
	if executablePath != nil {
		exePath, _ = executablePath()
	}
	layers := dag.ResolveReadOnlyLayers(pickEnvValue("LLGO_SYSROOT_CACHE", fileEnv, ""), exePath)
	layerStats := make([]dag.CacheDirStats, 0, len(layers))
	for _, layer := range layers {
		st, lerr := dag.InspectCacheDir(layer)
		if lerr != nil {
			st = dag.CacheDirStats{Dir: layer}
		}
		layerStats = append(layerStats, st)
	}

	remoteURL := pickEnvValue("LLGO_REMOTE_CACHE", fileEnv, "")
	if strings.EqualFold(remoteURL, "off") || strings.EqualFold(remoteURL, "none") {
		remoteURL = ""
	}
	remoteURL = dag.RedactRemoteURL(remoteURL)
	remoteRO := false
	switch strings.ToLower(pickEnvValue("LLGO_REMOTE_CACHE_READONLY", fileEnv, "")) {
	case "1", "true", "yes", "on":
		remoteRO = true
	}
	tokenSet := strings.TrimSpace(os.Getenv("LLGO_REMOTE_CACHE_TOKEN")) != ""

	report := cacheStatsReport{
		Local:          localStats,
		ReadOnlyLayers: layerStats,
		RemoteURL:      remoteURL,
		RemoteReadOnly: remoteRO,
		RemoteTokenSet: tokenSet,
	}
	if jsonOut {
		enc, merr := json.MarshalIndent(report, "", "  ")
		if merr != nil {
			fmt.Fprintf(stderr, "llgo cache stats: marshal json: %v\n", merr)
			return 1
		}
		fmt.Fprintln(stdout, string(enc))
		return 0
	}

	fmt.Fprintf(stdout, "local_cache: %s (exists=%v valid=%v actions=%d blobs=%d bytes=%d)\n",
		report.Local.Dir, report.Local.Exists, report.Local.ValidMarker,
		report.Local.ActionCount, report.Local.BlobCount, report.Local.TotalBytes)
	for i, ls := range report.ReadOnlyLayers {
		fmt.Fprintf(stdout, "sysroot_layer[%d]: %s (exists=%v valid=%v actions=%d blobs=%d bytes=%d)\n",
			i, ls.Dir, ls.Exists, ls.ValidMarker, ls.ActionCount, ls.BlobCount, ls.TotalBytes)
	}
	if report.RemoteURL != "" {
		fmt.Fprintf(stdout, "remote_cache: %s (readonly=%v token_set=%v)\n",
			report.RemoteURL, report.RemoteReadOnly, report.RemoteTokenSet)
	}
	return 0
}

type exportSysrootResult struct {
	OutputDir string                 `json:"output_dir"`
	Stats     dag.ExportSysrootStats `json:"stats"`
}

func runCacheExportSysroot(wd string, args []string, stdout, stderr io.Writer) int {
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo cache export-sysroot: read LLGOENV: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("cache export-sysroot", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		fl        cliFlags
		fromCache string
		readOnly  bool
		jsonOut   bool
	)
	fl.bind(fs)
	fs.StringVar(&fromCache, "from-cache", "", "export directly from an existing LLGo DiskCache directory without building")
	fs.BoolVar(&readOnly, "readonly", false, "mark exported sysroot files 0444 and directories 0555 on Unix")
	fs.BoolVar(&jsonOut, "json", false, "print export summary in JSON format")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	outDir := strings.TrimSpace(fl.output)
	if outDir == "" {
		fmt.Fprintln(stderr, "llgo cache export-sysroot: -o <dir> is required")
		return 2
	}
	outDir = resolvePathFromDir(wd, outDir)

	var stats dag.ExportSysrootStats
	if src := strings.TrimSpace(fromCache); src != "" {
		srcDir := resolvePathFromDir(wd, src)
		if !dag.IsDiskCacheDir(srcDir) {
			fmt.Fprintf(stderr, "llgo cache export-sysroot: %q is not a valid LLGo cache directory\n", srcDir)
			return 1
		}
		stats, err = dag.ExportSysrootDir(srcDir, outDir, dag.ExportSysrootOptions{ReadOnly: readOnly})
		if err != nil {
			fmt.Fprintf(stderr, "llgo cache export-sysroot: %v\n", err)
			return 1
		}
	} else {
		stats, err = buildAndExportSysroot(wd, &fl, fs.Args(), fileEnv, outDir, readOnly)
		if err != nil {
			fmt.Fprintf(stderr, "llgo cache export-sysroot: %v\n", err)
			return 1
		}
	}

	if jsonOut {
		enc, merr := json.MarshalIndent(exportSysrootResult{OutputDir: outDir, Stats: stats}, "", "  ")
		if merr != nil {
			fmt.Fprintf(stderr, "llgo cache export-sysroot: marshal json: %v\n", merr)
			return 1
		}
		fmt.Fprintln(stdout, string(enc))
		return 0
	}
	fmt.Fprintf(stdout, "exported sysroot cache to %s (actions=%d blobs=%d bytes=%d skipped_corrupt=%d)\n",
		outDir, stats.ActionsExported, stats.BlobsExported, stats.BytesExported, stats.SkippedCorrupt)
	return 0
}

func isStdlibSeedArgs(wd string, args []string) bool {
	if len(args) == 0 {
		return true
	}
	for _, arg := range args {
		if arg == "" || arg == "." || arg == ".." ||
			strings.HasPrefix(arg, "./") || strings.HasPrefix(arg, "../") ||
			strings.HasPrefix(arg, `.`+string(filepath.Separator)) ||
			strings.HasPrefix(arg, `..`+string(filepath.Separator)) ||
			strings.HasSuffix(arg, ".go") || strings.Contains(arg, "...") ||
			filepath.IsAbs(arg) {
			return false
		}
		if _, err := os.Stat(resolvePathFromDir(wd, arg)); err == nil {
			return false
		}
	}
	return true
}

func writeSysrootSeedModule(dir string, pkgs []string) error {
	if len(pkgs) == 0 {
		pkgs = defaultSysrootSeedPkgs
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module llgo.sysroot.seed\n\ngo 1.24\n"), 0o644); err != nil {
		return err
	}
	var sb strings.Builder
	sb.WriteString("package main\n\nimport (\n")
	hasFmt := false
	hasJSON := false
	hasOS := false
	for _, p := range pkgs {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		switch p {
		case "fmt":
			if !hasFmt {
				sb.WriteString("\t\"fmt\"\n")
				hasFmt = true
			}
		case "encoding/json":
			if !hasJSON {
				sb.WriteString("\t\"encoding/json\"\n")
				hasJSON = true
			}
		case "os":
			if !hasOS {
				sb.WriteString("\t\"os\"\n")
				hasOS = true
			}
		default:
			fmt.Fprintf(&sb, "\t_ %q\n", p)
		}
	}
	if (hasFmt || hasJSON) && !hasOS {
		sb.WriteString("\t\"os\"\n")
		hasOS = true
	}
	sb.WriteString(")\n\nfunc main() {\n")
	if hasOS {
		sb.WriteString("\tn := len(os.Args)\n")
	}
	if hasFmt {
		sb.WriteString("\t_ = fmt.Sprintf(\"%d\", n)\n")
	}
	if hasJSON {
		sb.WriteString("\t_, _ = json.Marshal(struct{ N int }{N: n})\n")
	}
	if hasOS && !hasFmt && !hasJSON {
		sb.WriteString("\t_ = n\n")
	}
	sb.WriteString("}\n")
	return os.WriteFile(filepath.Join(dir, "main.go"), []byte(sb.String()), 0o644)
}

func buildAndExportSysroot(
	wd string,
	fl *cliFlags,
	posArgs []string,
	fileEnv map[string]string,
	outDir string,
	readOnly bool,
) (dag.ExportSysrootStats, error) {
	tmpRoot, err := os.MkdirTemp("", "llgo-sysroot-export-*")
	if err != nil {
		return dag.ExportSysrootStats{}, err
	}
	defer os.RemoveAll(tmpRoot)

	tmpCache := filepath.Join(tmpRoot, "cache")
	buildWD := wd
	patterns := posArgs
	if isStdlibSeedArgs(wd, posArgs) {
		seedDir := filepath.Join(tmpRoot, "seed")
		if err := os.MkdirAll(seedDir, 0o755); err != nil {
			return dag.ExportSysrootStats{}, err
		}
		if err := writeSysrootSeedModule(seedDir, posArgs); err != nil {
			return dag.ExportSysrootStats{}, err
		}
		buildWD = seedDir
		patterns = []string{"."}
	}

	buildFlags := *fl
	buildFlags.output = filepath.Join(tmpRoot, "seed-out")
	buildFlags.cacheDir = tmpCache

	cfg, err := buildFlags.toBuildConfigWithEnv(buildWD, false, fileEnv)
	if err != nil {
		return dag.ExportSysrootStats{}, err
	}
	cfg.CacheDir = tmpCache
	cfg.OutputPath = filepath.Join(tmpRoot, runBinaryFileName(cfg.Target))

	clangOverride, err := configureCrossCompileToolchain(&cfg, fileEnv, buildWD)
	if err != nil {
		return dag.ExportSysrootStats{}, err
	}
	clangPath := clangOverride
	if clangPath == "" {
		clangPath = pickEnvValue("LLGO_CLANG", fileEnv, "")
	}
	be, err := llvm.New(llvm.Config{ClangPath: clangPath, CacheDir: tmpCache})
	if err != nil {
		return dag.ExportSysrootStats{}, err
	}
	var goTC *toolchain.GoToolchain
	if goroot := pickEnvValue("GOROOT", fileEnv, ""); goroot != "" {
		goTC, err = toolchain.ResolveGo(toolchain.GoOptions{GOROOT: goroot})
		if err != nil {
			_ = be.Close()
			return dag.ExportSysrootStats{}, err
		}
	}
	client, err := fl.compilerMode.client()
	if err != nil {
		_ = be.Close()
		return dag.ExportSysrootStats{}, err
	}
	// Intentionally open with nil ReadOnlyLayers and nil RemoteCache so the
	// exported sysroot cache is completely self-contained.
	drv, err := dag.NewDriver(dag.DriverConfig{
		Compiler:    client,
		Backend:     be,
		CacheDir:    tmpCache,
		GoToolchain: goTC,
		ClangPath:   be.ClangPath(),
	})
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		_ = be.Close()
		return dag.ExportSysrootStats{}, err
	}
	cfg.Driver = drv
	sess, err := build.NewSession(cfg)
	if err != nil {
		_ = drv.Close()
		return dag.ExportSysrootStats{}, err
	}
	_, buildErr := sess.Build(context.Background(), patterns...)
	if buildErr == nil && isStdlibSeedArgs(wd, posArgs) {
		// Also warm the synthetic pure-Go runtime unit so small or fully
		// specialized programs (whose package graph prunes "runtime") also hit
		// the exported sysroot cache.
		rtSeedDir := filepath.Join(tmpRoot, "rtseed")
		if mkErr := os.MkdirAll(rtSeedDir, 0o755); mkErr == nil {
			_ = os.WriteFile(filepath.Join(rtSeedDir, "go.mod"), []byte("module llgo.sysroot.rtseed\n\ngo 1.24\n"), 0o644)
			_ = os.WriteFile(filepath.Join(rtSeedDir, "main.go"), []byte("package main\n\nfunc main() { println(0) }\n"), 0o644)
			rtCfg := cfg
			rtCfg.Dir = rtSeedDir
			rtCfg.OutputPath = filepath.Join(tmpRoot, "rtseed-out")
			if rtSess, serr := build.NewSession(rtCfg); serr == nil {
				_, _ = rtSess.Build(context.Background(), ".")
			}
		}
	}
	closeErr := sess.Close()
	if buildErr != nil {
		return dag.ExportSysrootStats{}, buildErr
	}
	if closeErr != nil {
		return dag.ExportSysrootStats{}, closeErr
	}
	return dag.ExportSysrootDir(tmpCache, outDir, dag.ExportSysrootOptions{ReadOnly: readOnly})
}
