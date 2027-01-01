package main

import (
	"context"
	"debug/macho"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/internal/objpcln"
	"github.com/xgo-dev/llgo/internal/sizereport"
	"github.com/xgo-dev/llgo/internal/wasmdebug"
)

type sizeCLIFlags struct {
	cliFlags
	why     bool
	top     int
	pkgPat  string
	symPat  string
	format  string
	jsonOut bool
	level   string
}

func (f *sizeCLIFlags) bind(fs *flag.FlagSet) {
	f.cliFlags.bindWithOutput(fs, false)
	fs.BoolVar(&f.why, "why", false, "explain why packages and symbols are retained and large (reachability, coroutine split, generics, metadata)")
	fs.IntVar(&f.top, "top", 15, "maximum rows per section/package/symbol table (0 for all)")
	fs.StringVar(&f.pkgPat, "pkg", "", "filter packages and symbols by package or module substring/glob")
	fs.StringVar(&f.symPat, "sym", "", "filter symbols by symbol name substring/glob")
	fs.StringVar(&f.format, "format", "", "output format: text or json (default: text)")
	fs.BoolVar(&f.jsonOut, "json", false, "shorthand for -format=json")
	fs.StringVar(&f.level, "level", "", "aggregation granularity: full, package, or module (default: package)")
}

func sizeCommand() cliCommand {
	return cliCommand{
		name:    "size",
		usage:   "llgo size [-why] [-top N] [-pkg pattern] [-sym pattern] [-format text|json] [-json] [-level full|package|module] [build flags] [packages|binary]",
		summary: "inspect binary size breakdown and causal attribution",
		long:    "Build a Go package (or inspect an existing binary) and report binary size breakdown by section, package/module, and symbol. Pass -why for causal attribution: reachability chains from program roots, coroutine split overhead linked to IPA MaySuspend chains, generic monomorphization groups, and RTTI/PCLN/DWARF metadata retention.",
		run: func(workDir string, args []string, _ io.Reader, stdout, stderr io.Writer) int {
			return runSize(workDir, args, stdout, stderr)
		},
		bindFlags: func(fs *flag.FlagSet) {
			var fl sizeCLIFlags
			fl.bind(fs)
		},
	}
}

func resolveDiagFormat(format string, jsonFlag bool) (string, error) {
	trimmed := strings.TrimSpace(format)
	if jsonFlag {
		if trimmed != "" && !strings.EqualFold(trimmed, sizereport.FormatJSON) {
			return "", fmt.Errorf("cannot combine -json with -format=%s", trimmed)
		}
		return sizereport.FormatJSON, nil
	}
	return sizereport.ValidateFormat(trimmed)
}

func resolveSizeLevel(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return sizereport.LevelPackage, nil
	}
	return sizereport.ValidateLevel(raw)
}

func isExistingBinaryFile(wd, arg string) (string, bool) {
	if arg == "" || strings.HasSuffix(arg, ".go") || arg == "." || arg == "./..." {
		return "", false
	}
	p := resolvePathFromDir(wd, arg)
	info, err := os.Stat(p)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 4 {
		return "", false
	}
	f, err := os.Open(p)
	if err != nil {
		return "", false
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return "", false
	}
	le := binary.LittleEndian.Uint32(magic[:])
	be := binary.BigEndian.Uint32(magic[:])
	switch {
	case string(magic[:]) == "\x7fELF",
		string(magic[:]) == "\x00asm",
		string(magic[:2]) == "MZ",
		le == macho.Magic32 || le == macho.Magic64 || be == macho.Magic32 || be == macho.Magic64 || be == macho.MagicFat:
		return p, true
	default:
		return "", false
	}
}

func runSize(preWorkDir string, args []string, stdout, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo size: %v\n", err)
		return code
	}
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo size: read LLGOENV: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("size", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl sizeCLIFlags
	fl.bind(fs)
	if err := applyGOFLAGS(fs, fileEnv); err != nil {
		fmt.Fprintf(stderr, "llgo size: %v\n", err)
		return 2
	}
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fl.top < 0 {
		fmt.Fprintf(stderr, "llgo size: -top must be >= 0 (got %d)\n", fl.top)
		return 2
	}
	normFmt, err := resolveDiagFormat(fl.format, fl.jsonOut)
	if err != nil {
		fmt.Fprintf(stderr, "llgo size: %v\n", err)
		return 2
	}
	normLevel, err := resolveSizeLevel(fl.level)
	if err != nil {
		fmt.Fprintf(stderr, "llgo size: %v\n", err)
		return 2
	}

	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"."}
	}

	// Direct binary inspection mode when user passes a linked executable.
	if len(patterns) == 1 {
		if binPath, ok := isExistingBinaryFile(wd, patterns[0]); ok {
			if fl.why {
				fmt.Fprintf(stderr, "llgo size: -why requires Go source packages (cannot compute causal IPA attribution from pre-built binary %q)\n", patterns[0])
				return 2
			}
			rep, aerr := sizereport.Analyze(binPath, sizereport.Options{
				Level:          normLevel,
				IncludeDetails: true,
			})
			if aerr != nil {
				fmt.Fprintf(stderr, "llgo size: %v\n", aerr)
				return 1
			}
			pclnTab, _ := objpcln.LoadSymbolTable(binPath, "")
			view := buildSizeDiagView(rep, binPath, "", normLevel, nil, &fl, nil, pclnTab)
			if err := renderSizeOutput(stdout, view, normFmt); err != nil {
				fmt.Fprintf(stderr, "llgo size: %v\n", err)
				return 1
			}
			return 0
		}
	}

	cfg, err := fl.toBuildConfigWithEnv(wd, false, fileEnv)
	if err != nil {
		fmt.Fprintf(stderr, "llgo size: %v\n", err)
		return 1
	}
	tmpDir, err := os.MkdirTemp("", "llgo-size-*")
	if err != nil {
		fmt.Fprintf(stderr, "llgo size: %v\n", err)
		return 1
	}
	defer os.RemoveAll(tmpDir)
	cfg.OutputPath = filepath.Join(tmpDir, runBinaryFileName(cfg.Target))

	drv, err := newDriverForBuildConfig(&cfg, fileEnv, wd)
	if err != nil {
		fmt.Fprintf(stderr, "llgo size: %v\n", err)
		return 1
	}
	defer drv.Close()

	diagRes, metrics, err := drv.BuildWithDiag(context.Background(), cfg, fl.why, patterns...)
	if err != nil {
		fmt.Fprintf(stderr, "llgo size: %v\n", err)
		return 1
	}
	if fl.verbose {
		printMetrics(stderr, metrics)
	}

	outPath := diagRes.Result.OutputPath
	targetBin := debugWasmModulePath(cfg.Target, outPath)
	var wasmNames map[uint32]string
	if cfg.Target != nil && cfg.Target.IsWasm() {
		if raw, rerr := os.ReadFile(targetBin); rerr == nil {
			if names, nerr := wasmdebug.FunctionNames(raw); nerr == nil {
				wasmNames = names
			}
		}
	}

	srPkgs := make([]sizereport.Package, 0, len(diagRes.Packages))
	for _, p := range diagRes.Packages {
		srPkgs = append(srPkgs, sizereport.Package{Path: p.Path, Module: p.Module})
	}
	var artifacts []sizereport.Artifact
	if targetBin != "" {
		pclnPath := targetBin + ".pclntab"
		if info, serr := os.Stat(pclnPath); serr == nil && info.Mode().IsRegular() {
			artifacts = append(artifacts, sizereport.Artifact{
				Path:   pclnPath,
				Format: "pclntab",
				Role:   "runtime-symbols",
				Size:   info.Size(),
			})
		}
	}
	rep, err := sizereport.Analyze(targetBin, sizereport.Options{
		Level:          normLevel,
		Packages:       srPkgs,
		WasmNames:      wasmNames,
		Artifacts:      artifacts,
		IncludeDetails: true,
	})
	if err != nil {
		fmt.Fprintf(stderr, "llgo size: %v\n", err)
		return 1
	}
	pclnTab, _ := objpcln.LoadSymbolTable(targetBin, "")
	displayName := diagRes.EntryPkgPath
	if displayName == "" {
		displayName = filepath.Base(targetBin)
	}
	view := buildSizeDiagView(rep, displayName, diagRes.EntryPkgPath, normLevel, srPkgs, &fl, diagRes.Diag, pclnTab)
	if err := renderSizeOutput(stdout, view, normFmt); err != nil {
		fmt.Fprintf(stderr, "llgo size: %v\n", err)
		return 1
	}
	return 0
}
