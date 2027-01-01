package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type sizeSpec struct {
	name       string
	category   string
	goSrc      string // empty when building repo package directly (self-host)
	repoPkg    string // e.g. "./cmd/llgo" when building directly from repoRoot
	cSrc       string // optional Clang -O3 reference
	smokeArgs  []string
	wantOutput string // exact expected stdout if non-empty
}

func sizeSpecs(layout RepoLayout, includeSelfHost bool) []sizeSpec {
	specs := []sizeSpec{
		{
			name:       "hello",
			category:   "minimal",
			goSrc:      layout.HelloGo(),
			cSrc:       layout.CFile("hello.c"),
			wantOutput: "Hello, world\n",
		},
		{
			name:       "fmt_const",
			category:   "minimal",
			goSrc:      layout.FmtConstGo(),
			cSrc:       layout.CFile("fmt_const.c"),
			wantOutput: "Hello, world\n",
		},
		{
			name:       "net_http_client",
			category:   "medium",
			goSrc:      layout.NetHTTPClientGo(),
			wantOutput: "usage: net_http_client <url>\n",
		},
	}
	if includeSelfHost {
		specs = append(specs, sizeSpec{
			name:      "cmd/llgo",
			category:  "large (self-host)",
			repoPkg:   "./cmd/llgo",
			smokeArgs: []string{"version"},
		})
	}
	return specs
}

func runDimSize(ctx context.Context, cfg runConfig, layout RepoLayout, workDir string) ([]SizeCaseResult, error) {
	specs := sizeSpecs(layout, cfg.includeSelfHost)
	goCache := filepath.Join(workDir, "size_gocache")
	llgoCache := filepath.Join(workDir, "size_llgocache")
	goEnv := BuildEnv(map[string]string{"GOCACHE": goCache, "GOMEMLIMIT": "2GiB", "GOGC": "50"})
	llgoEnv := BuildEnv(map[string]string{"GOCACHE": goCache, "LLGO_CACHE": llgoCache, "GOMEMLIMIT": "2GiB", "GOGC": "50"})

	results := make([]SizeCaseResult, 0, len(specs))
	for _, sp := range specs {
		safeName := strings.ReplaceAll(sp.name, "/", "_")
		caseDir := filepath.Join(workDir, "size_"+safeName)
		buildDir := layout.Root
		pkgArg := sp.repoPkg
		if sp.goSrc != "" {
			buildDir = filepath.Join(caseDir, "gomod")
			pkgArg = "."
			if err := PrepareGoModule(buildDir, "example.com/rwsize_"+safeName, map[string]string{
				"main.go": sp.goSrc,
			}); err != nil {
				return nil, err
			}
		} else {
			if err := os.MkdirAll(caseDir, 0o755); err != nil {
				return nil, err
			}
		}

		variants := make(map[string]SizeVariant)

		// Official Go stripped.
		goBin := nativeExePath(filepath.Join(caseDir, safeName+"_go"))
		if _, err := RunCommand(ctx, buildDir, goEnv, cfg.goBin, "build", "-ldflags=-s -w", "-o", goBin, pkgArg); err != nil {
			return nil, fmt.Errorf("size build %s (go): %w", sp.name, err)
		}
		if err := smokeCheckBinary(ctx, goBin, sp.smokeArgs, sp.wantOutput); err != nil {
			return nil, fmt.Errorf("size smoke %s (go): %w", sp.name, err)
		}
		bd, err := InspectBinary(goBin)
		if err != nil {
			return nil, fmt.Errorf("size inspect %s (go): %w", sp.name, err)
		}
		variants["go"] = SizeVariant{Toolchain: "go", Flags: "go build -ldflags=\"-s -w\"", Breakdown: bd}

		// LLGo -O2 stripped.
		o2Bin := nativeExePath(filepath.Join(caseDir, safeName+"_llgo_o2"))
		if _, err := RunCommand(ctx, buildDir, llgoEnv, cfg.llgoBin, "build", "-O2", "-ldflags=-s -w", "-cache-dir="+llgoCache, "-o", o2Bin, pkgArg); err != nil {
			return nil, fmt.Errorf("size build %s (llgo -O2): %w", sp.name, err)
		}
		if err := smokeCheckBinary(ctx, o2Bin, sp.smokeArgs, sp.wantOutput); err != nil {
			return nil, fmt.Errorf("size smoke %s (llgo -O2): %w", sp.name, err)
		}
		bd, err = InspectBinary(o2Bin)
		if err != nil {
			return nil, fmt.Errorf("size inspect %s (llgo -O2): %w", sp.name, err)
		}
		variants["llgo_o2"] = SizeVariant{Toolchain: "llgo", Flags: "llgo build -O2 -ldflags=\"-s -w\"", Breakdown: bd}

		// LLGo -Oz stripped.
		ozBin := nativeExePath(filepath.Join(caseDir, safeName+"_llgo_oz"))
		if _, err := RunCommand(ctx, buildDir, llgoEnv, cfg.llgoBin, "build", "-Oz", "-ldflags=-s -w", "-cache-dir="+llgoCache, "-o", ozBin, pkgArg); err != nil {
			return nil, fmt.Errorf("size build %s (llgo -Oz): %w", sp.name, err)
		}
		if err := smokeCheckBinary(ctx, ozBin, sp.smokeArgs, sp.wantOutput); err != nil {
			return nil, fmt.Errorf("size smoke %s (llgo -Oz): %w", sp.name, err)
		}
		bd, err = InspectBinary(ozBin)
		if err != nil {
			return nil, fmt.Errorf("size inspect %s (llgo -Oz): %w", sp.name, err)
		}
		variants["llgo_oz"] = SizeVariant{Toolchain: "llgo", Flags: "llgo build -Oz -ldflags=\"-s -w\"", Breakdown: bd}

		// Clang -O3 stripped when a matching C reference exists.
		if sp.cSrc != "" {
			clBin := nativeExePath(filepath.Join(caseDir, safeName+"_clang_o3"))
			if err := CompileClangC(ctx, cfg.clangBin, filepath.Join(caseDir, "cbuild"), layout.CDir(), []string{sp.cSrc}, clBin, true); err != nil {
				return nil, fmt.Errorf("size build %s (clang -O3): %w", sp.name, err)
			}
			if err := smokeCheckBinary(ctx, clBin, sp.smokeArgs, sp.wantOutput); err != nil {
				return nil, fmt.Errorf("size smoke %s (clang -O3): %w", sp.name, err)
			}
			bd, err = InspectBinary(clBin)
			if err != nil {
				return nil, fmt.Errorf("size inspect %s (clang -O3): %w", sp.name, err)
			}
			variants["clang_o3"] = SizeVariant{Toolchain: "clang", Flags: "clang -O3 && strip", Breakdown: bd}
		}

		results = append(results, SizeCaseResult{
			Name:     sp.name,
			Category: sp.category,
			Variants: variants,
		})
	}
	return results, nil
}

func smokeCheckBinary(ctx context.Context, bin string, args []string, wantOut string) error {
	res, err := RunCommand(ctx, "", os.Environ(), bin, args...)
	if err != nil {
		return err
	}
	if wantOut != "" {
		got := strings.ReplaceAll(res.Stdout, "\r\n", "\n")
		if got == "" {
			// Go built-in println writes to stderr.
			got = strings.ReplaceAll(res.Stderr, "\r\n", "\n")
		}
		if got != wantOut {
			return fmt.Errorf("output mismatch: got %q want %q", got, wantOut)
		}
	}
	return nil
}
