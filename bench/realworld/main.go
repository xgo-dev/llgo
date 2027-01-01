package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

type runConfig struct {
	dims            []string
	rounds          int
	llgoBin         string
	goBin           string
	clangBin        string
	jsonOut         string
	mdOut           string
	repoRoot        string
	includeSelfHost bool
}

var validDims = []string{"web", "compute", "size", "build"}

func parseDimsFlag(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(strings.ToLower(raw))
	if trimmed == "" || trimmed == "all" {
		return slices.Clone(validDims), nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, tok := range strings.Split(trimmed, ",") {
		d := strings.TrimSpace(tok)
		if d == "" {
			continue
		}
		if d == "all" {
			return slices.Clone(validDims), nil
		}
		if !slices.Contains(validDims, d) {
			return nil, fmt.Errorf("unknown dimension %q (valid: all, web, compute, size, build)", d)
		}
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("at least one dimension must be selected")
	}
	return out, nil
}

func parseCLI(args []string) (runConfig, error) {
	fs := flag.NewFlagSet("realworld", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	dimsRaw := fs.String("dims", "all", "comma-separated dimensions: all or subset of web,compute,size,build")
	rounds := fs.Int("rounds", 3, "number of paired ABBA rounds (2*rounds samples per target)")
	llgoBin := fs.String("llgo", "", "path to llgo binary (defaults to auto-building ./cmd/llgo in temp dir)")
	goBin := fs.String("go", "go", "path to official go binary")
	clangBin := fs.String("clang", "clang", "path to clang binary")
	jsonOut := fs.String("json-out", "", "optional file path to write JSON report")
	mdOut := fs.String("md-out", "", "optional file path to write Markdown report")
	repoRoot := fs.String("root", "", "LLGo repository root (auto-detected if empty)")
	includeSelfHost := fs.Bool("include-selfhost", false, "include cmd/llgo self-host binary size in Dim 3")

	if err := fs.Parse(args); err != nil {
		return runConfig{}, err
	}
	if *rounds <= 0 {
		return runConfig{}, fmt.Errorf("--rounds must be positive (got %d)", *rounds)
	}
	dims, err := parseDimsFlag(*dimsRaw)
	if err != nil {
		return runConfig{}, err
	}
	return runConfig{
		dims:            dims,
		rounds:          *rounds,
		llgoBin:         *llgoBin,
		goBin:           *goBin,
		clangBin:        *clangBin,
		jsonOut:         *jsonOut,
		mdOut:           *mdOut,
		repoRoot:        *repoRoot,
		includeSelfHost: *includeSelfHost,
	}, nil
}

func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	cfg, err := parseCLI(args)
	if err != nil {
		return err
	}

	root := cfg.repoRoot
	if strings.TrimSpace(root) == "" {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		root, err = FindRepoRoot(wd)
		if err != nil {
			return err
		}
	} else {
		root, err = filepath.Abs(root)
		if err != nil {
			return err
		}
	}
	layout := RepoLayout{Root: root}

	goPath, err := exec.LookPath(cfg.goBin)
	if err != nil {
		return fmt.Errorf("lookup go %q: %w", cfg.goBin, err)
	}
	cfg.goBin = goPath

	needsClang := slices.Contains(cfg.dims, "compute") || slices.Contains(cfg.dims, "size")
	if needsClang {
		clangPath, err := exec.LookPath(cfg.clangBin)
		if err != nil {
			return fmt.Errorf("lookup clang %q: %w", cfg.clangBin, err)
		}
		cfg.clangBin = clangPath
	} else if p, err := exec.LookPath(cfg.clangBin); err == nil {
		cfg.clangBin = p
	}

	tmpDir, err := os.MkdirTemp("", "llgo-realworld-bench-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	llgoPath, err := ResolveOrBuildLLGo(ctx, cfg.llgoBin, cfg.goBin, root, tmpDir)
	if err != nil {
		return err
	}
	cfg.llgoBin = llgoPath

	envInfo := detectEnvInfo(ctx, root, cfg.goBin, cfg.llgoBin, cfg.clangBin)
	report := &Report{
		Environment: envInfo,
		Methodology: Methodology{
			Rounds:          cfg.rounds,
			SamplesPerCase:  cfg.rounds * 2,
			Order:           "paired ABBA (2-way [A,B,B,A], 3-way [A,B,C,C,B,A])",
			IsolatedCaches:  true,
			IncludeSelfHost: cfg.includeSelfHost,
			PinnedFlags: map[string]string{
				"web_go":        "go build -ldflags=\"-s -w\"",
				"web_llgo":      "llgo build -O2 -ldflags=\"-s -w\"",
				"compute_go":    "go build",
				"compute_llgo":  "llgo build -O3",
				"compute_clang": "clang -O3 (separate TUs without LTO for FFI/callback)",
				"size_go":       "go build -ldflags=\"-s -w\"",
				"size_llgo_o2":  "llgo build -O2 -ldflags=\"-s -w\"",
				"size_llgo_oz":  "llgo build -Oz -ldflags=\"-s -w\"",
				"size_clang":    "clang -O3 && strip",
				"build_go":      "go build (isolated GOCACHE)",
				"build_llgo":    "llgo build -O2 (isolated LLGO_CACHE)",
			},
		},
		Dimensions: slices.Clone(cfg.dims),
	}

	for _, dim := range cfg.dims {
		fmt.Fprintf(stderr, "[realworld] running dimension: %s (rounds=%d)...\n", dim, cfg.rounds)
		dimDir := filepath.Join(tmpDir, "dim_"+dim)
		if err := os.MkdirAll(dimDir, 0o755); err != nil {
			return err
		}
		switch dim {
		case "web":
			res, err := runDimWeb(ctx, cfg, layout, dimDir)
			if err != nil {
				return err
			}
			report.Web = res
		case "compute":
			res, err := runDimCompute(ctx, cfg, layout, dimDir)
			if err != nil {
				return err
			}
			report.Compute = res
		case "size":
			res, err := runDimSize(ctx, cfg, layout, dimDir)
			if err != nil {
				return err
			}
			report.Size = res
		case "build":
			res, err := runDimBuild(ctx, cfg, layout, dimDir)
			if err != nil {
				return err
			}
			report.Build = res
		}
	}

	md := RenderMarkdown(report)
	if cfg.jsonOut != "" {
		raw, err := MarshalJSONReport(report)
		if err != nil {
			return err
		}
		if err := writeReportFile(cfg.jsonOut, raw); err != nil {
			return err
		}
	}
	if cfg.mdOut != "" {
		if err := writeReportFile(cfg.mdOut, []byte(md)); err != nil {
			return err
		}
	}
	_, err = io.WriteString(stdout, md)
	return err
}

func writeReportFile(path string, data []byte) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, data, 0o644)
}

func main() {
	if err := runCLI(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "realworld:", err)
		os.Exit(1)
	}
}
