package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
)

func resolveInstallBinDir(spec *target.Spec) (string, error) {
	if gobin := strings.TrimSpace(os.Getenv("GOBIN")); gobin != "" {
		if !filepath.IsAbs(gobin) {
			return "", fmt.Errorf("GOBIN must be an absolute path (got %q)", gobin)
		}
		return filepath.Clean(gobin), nil
	}
	var gopath string
	if raw := strings.TrimSpace(os.Getenv("GOPATH")); raw != "" {
		parts := filepath.SplitList(raw)
		if len(parts) > 0 && strings.TrimSpace(parts[0]) != "" {
			gopath = filepath.Clean(parts[0])
		}
	}
	if gopath == "" {
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return "", errors.New("cannot determine GOPATH/bin (set GOBIN or GOPATH)")
		}
		gopath = filepath.Join(home, "go")
	}
	binDir := filepath.Join(gopath, "bin")
	if spec != nil && (spec.GOOS != "" && spec.GOOS != runtime.GOOS || spec.GOARCH != "" && spec.GOARCH != runtime.GOARCH) {
		goos := spec.GOOS
		if goos == "" {
			goos = runtime.GOOS
		}
		goarch := spec.GOARCH
		if goarch == "" {
			goarch = runtime.GOARCH
		}
		binDir = filepath.Join(binDir, goos+"_"+goarch)
	}
	return binDir, nil
}

func installBinaryName(root *packages.GraphNode, spec *target.Spec, patterns []string) string {
	var name string
	if root != nil {
		if root.ID == "command-line-arguments" && len(patterns) > 0 && strings.HasSuffix(patterns[0], ".go") {
			name = strings.TrimSuffix(filepath.Base(patterns[0]), ".go")
		} else if base := path.Base(root.PkgPath); base != "" && base != "." && base != "/" && base != "command-line-arguments" {
			name = base
		} else if base := filepath.Base(root.Dir); base != "" && base != "." && base != string(filepath.Separator) {
			name = base
		}
	}
	if name == "" {
		name = "a.out"
	}
	if spec != nil && spec.IsWindows() && !strings.HasSuffix(strings.ToLower(name), ".exe") {
		name += ".exe"
	}
	return name
}

func runInstall(preWorkDir string, args []string, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo install: %v\n", err)
		return code
	}
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo install: read LLGOENV: %v\n", err)
		return 1
	}

	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl cliFlags
	fl.bindWithOutput(fs, false)
	if err := applyGOFLAGS(fs, fileEnv); err != nil {
		fmt.Fprintf(stderr, "llgo install: %v\n", err)
		return 2
	}
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	patterns := fs.Args()
	for _, operand := range patterns {
		if strings.Contains(operand, "@") && !strings.HasSuffix(operand, ".go") {
			fmt.Fprintln(stderr, "llgo install: versioned install operands are unsupported: LLGo does not yet provide an isolated versioned-install module graph")
			return 1
		}
	}
	if len(patterns) == 0 {
		patterns = []string{"."}
	}

	cfg, err := fl.toBuildConfigWithEnv(wd, false, fileEnv)
	if err != nil {
		fmt.Fprintf(stderr, "llgo install: %v\n", err)
		return 1
	}
	drv, err := newDriverForCompilerMode(&cfg, fileEnv, wd, fl.compilerMode, nil)
	if err != nil {
		fmt.Fprintf(stderr, "llgo install: %v\n", err)
		return 1
	}
	defer drv.Close()

	graph, err := drv.LoadPackageGraph(cfg, patterns...)
	if err != nil {
		fmt.Fprintf(stderr, "llgo install: %v\n", err)
		return 1
	}
	if len(graph.Roots) == 0 {
		fmt.Fprintln(stderr, "llgo install: pattern matched zero packages")
		return 1
	}

	var installable, nonMain []*packages.GraphNode
	for _, root := range graph.Roots {
		if root == nil {
			continue
		}
		if root.Name == "main" || cfg.Mode != build.ModeExe {
			installable = append(installable, root)
		} else {
			nonMain = append(nonMain, root)
		}
	}
	if len(installable) == 0 && len(nonMain) == 0 {
		fmt.Fprintln(stderr, "llgo install: pattern matched zero packages")
		return 1
	}

	var binDir string
	if len(installable) > 0 {
		binDir, err = resolveInstallBinDir(cfg.Target)
		if err != nil {
			fmt.Fprintf(stderr, "llgo install: %v\n", err)
			return 1
		}
	}

	ctx, stop := fl.compilerMode.buildContext()
	defer stop()
	if len(nonMain) > 0 {
		nonMainGraph := &packages.Graph{
			Roots: nonMain,
			Nodes: graph.Nodes,
		}
		nonMainCfg := cfg
		nonMainCfg.OutputPath = ""
		metrics, err := drv.BuildNonMainPackages(ctx, nonMainCfg, nonMainGraph, patterns...)
		if err != nil {
			fmt.Fprintf(stderr, "llgo install: %v\n", err)
			return 1
		}
		if fl.verbose {
			printMetrics(stderr, metrics)
		}
	}

	if len(installable) > 0 {
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			fmt.Fprintf(stderr, "llgo install: create %s: %v\n", binDir, err)
			return 1
		}
		for _, root := range installable {
			pkgPatterns := []string{root.Dir}
			if root.ID == "command-line-arguments" {
				pkgPatterns = patterns
			}
			pkgCfg := cfg
			pkgCfg.OutputPath = filepath.Join(binDir, installBinaryName(root, cfg.Target, patterns))
			if _, err := drv.Build(ctx, pkgCfg, pkgPatterns...); err != nil {
				fmt.Fprintf(stderr, "llgo install: %v\n", err)
				return 1
			}
			if fl.verbose {
				printMetrics(stderr, drv.LastMetrics())
			}
		}
	}
	return 0
}
