package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func runDimBuild(ctx context.Context, cfg runConfig, layout RepoLayout, workDir string) ([]BuildCaseResult, error) {
	var results []BuildCaseResult

	// 1. Empty-cache cold build: hello (reuses benchmark/binary_size/println/main.go).
	coldHello, err := measureColdBuild(ctx, cfg, filepath.Join(workDir, "build_cold_hello"), "cold_hello",
		"Empty-cache cold build (hello / println)", layout.HelloGo())
	if err != nil {
		return nil, err
	}
	results = append(results, coldHello)

	// 2. Empty-cache cold build: json+fmt.
	coldJSON, err := measureColdBuild(ctx, cfg, filepath.Join(workDir, "build_cold_jsonfmt"), "cold_json_fmt",
		"Empty-cache cold build (json+fmt)", layout.JsonFmtGo())
	if err != nil {
		return nil, err
	}
	results = append(results, coldJSON)

	// 3. Warm incremental -O2 rebuild after 1-line edit: json+fmt.
	warmIncr, err := measureWarmIncrementalBuild(ctx, cfg, filepath.Join(workDir, "build_warm_incr"), layout.JsonFmtGo())
	if err != nil {
		return nil, err
	}
	results = append(results, warmIncr)

	// 4. Warm cache relink: json+fmt (output binary removed, source unchanged).
	warmRelink, err := measureWarmRelinkBuild(ctx, cfg, filepath.Join(workDir, "build_warm_relink"), layout.JsonFmtGo())
	if err != nil {
		return nil, err
	}
	results = append(results, warmRelink)

	return results, nil
}

func measureColdBuild(ctx context.Context, cfg runConfig, dir, name, desc, srcPath string) (BuildCaseResult, error) {
	srcDir := filepath.Join(dir, "src")
	if err := PrepareGoModule(srcDir, "example.com/rwbuild_"+name, map[string]string{
		"main.go": srcPath,
	}); err != nil {
		return BuildCaseResult{}, err
	}

	var samples [2][]float64
	order := ABBAOrder(2, cfg.rounds)
	for seq, idx := range order {
		sampleDir := filepath.Join(dir, fmt.Sprintf("sample_%d", seq))
		cacheDir := filepath.Join(sampleDir, "cache")
		goCache := filepath.Join(sampleDir, "gocache")
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			return BuildCaseResult{}, err
		}
		if err := os.MkdirAll(goCache, 0o755); err != nil {
			return BuildCaseResult{}, err
		}
		outBin := nativeExePath(filepath.Join(sampleDir, "out"))

		var res CmdResult
		var err error
		if idx == 0 {
			env := BuildEnv(map[string]string{"GOCACHE": goCache})
			res, err = RunCommand(ctx, srcDir, env, cfg.goBin, "build", "-o", outBin, ".")
		} else {
			env := BuildEnv(map[string]string{"GOCACHE": goCache, "LLGO_CACHE": cacheDir})
			res, err = RunCommand(ctx, srcDir, env, cfg.llgoBin, "build", "-O2", "-cache-dir="+cacheDir, "-o", outBin, ".")
		}
		_ = os.RemoveAll(sampleDir)
		if err != nil {
			return BuildCaseResult{}, fmt.Errorf("build %s (target=%d): %w", name, idx, err)
		}
		samples[idx] = append(samples[idx], float64(res.Duration.Nanoseconds())/1e6)
	}

	goSum := Summarize(samples[0])
	llgoSum := Summarize(samples[1])
	return BuildCaseResult{
		Name:        name,
		Description: desc,
		GoMS:        goSum,
		LLGoMS:      llgoSum,
		LLGoToGo:    safeRatio(llgoSum.Median, goSum.Median),
	}, nil
}

func measureWarmIncrementalBuild(ctx context.Context, cfg runConfig, dir, srcPath string) (BuildCaseResult, error) {
	baseSrc, err := os.ReadFile(srcPath)
	if err != nil {
		return BuildCaseResult{}, err
	}
	templateSrc := string(baseSrc)
	if !strings.Contains(templateSrc, "const editMarker = 1") {
		return BuildCaseResult{}, fmt.Errorf("jsonfmt fixture missing editMarker line")
	}

	// Separate module dirs and warm caches for Go and LLGo so each compiler
	// observes an identical 1-line source edit against its own warm cache.
	goDir := filepath.Join(dir, "go_mod")
	llgoDir := filepath.Join(dir, "llgo_mod")
	for _, modDir := range []string{goDir, llgoDir} {
		if err := PrepareGoModule(modDir, "example.com/rwbuild_incr", map[string]string{
			"main.go": srcPath,
		}); err != nil {
			return BuildCaseResult{}, err
		}
	}

	goCache := filepath.Join(dir, "gocache")
	llgoCache := filepath.Join(dir, "llgocache")
	llgoGoCache := filepath.Join(dir, "llgo_gocache")
	goOut := nativeExePath(filepath.Join(dir, "bin_go"))
	llgoOut := nativeExePath(filepath.Join(dir, "bin_llgo"))
	goEnv := BuildEnv(map[string]string{"GOCACHE": goCache})
	llgoEnv := BuildEnv(map[string]string{"GOCACHE": llgoGoCache, "LLGO_CACHE": llgoCache})

	// Unmeasured warmup builds to populate caches.
	if _, err := RunCommand(ctx, goDir, goEnv, cfg.goBin, "build", "-o", goOut, "."); err != nil {
		return BuildCaseResult{}, fmt.Errorf("warmup incremental (go): %w", err)
	}
	if _, err := RunCommand(ctx, llgoDir, llgoEnv, cfg.llgoBin, "build", "-O2", "-cache-dir="+llgoCache, "-o", llgoOut, "."); err != nil {
		return BuildCaseResult{}, fmt.Errorf("warmup incremental (llgo): %w", err)
	}

	var samples [2][]float64
	var editCount [2]int
	order := ABBAOrder(2, cfg.rounds)
	for _, idx := range order {
		editCount[idx]++
		marker := 100 + editCount[idx]
		updated := strings.Replace(templateSrc, "const editMarker = 1", fmt.Sprintf("const editMarker = %d", marker), 1)

		var res CmdResult
		var builtBin string
		if idx == 0 {
			if err := os.WriteFile(filepath.Join(goDir, "main.go"), []byte(updated), 0o644); err != nil {
				return BuildCaseResult{}, err
			}
			res, err = RunCommand(ctx, goDir, goEnv, cfg.goBin, "build", "-o", goOut, ".")
			builtBin = goOut
		} else {
			if err := os.WriteFile(filepath.Join(llgoDir, "main.go"), []byte(updated), 0o644); err != nil {
				return BuildCaseResult{}, err
			}
			res, err = RunCommand(ctx, llgoDir, llgoEnv, cfg.llgoBin, "build", "-O2", "-cache-dir="+llgoCache, "-o", llgoOut, ".")
			builtBin = llgoOut
		}
		if err != nil {
			return BuildCaseResult{}, fmt.Errorf("warm incremental build (target=%d): %w", idx, err)
		}
		wantOut := fmt.Sprintf("ok:%d:telemetry:3\n", marker)
		if err := smokeCheckBinary(ctx, builtBin, nil, wantOut); err != nil {
			return BuildCaseResult{}, fmt.Errorf("warm incremental smoke (target=%d): %w", idx, err)
		}
		samples[idx] = append(samples[idx], float64(res.Duration.Nanoseconds())/1e6)
	}

	goSum := Summarize(samples[0])
	llgoSum := Summarize(samples[1])
	return BuildCaseResult{
		Name:        "warm_incr_json_fmt",
		Description: "Warm incremental rebuild after 1-line edit (json+fmt)",
		GoMS:        goSum,
		LLGoMS:      llgoSum,
		LLGoToGo:    safeRatio(llgoSum.Median, goSum.Median),
	}, nil
}

func measureWarmRelinkBuild(ctx context.Context, cfg runConfig, dir, srcPath string) (BuildCaseResult, error) {
	srcDir := filepath.Join(dir, "src")
	if err := PrepareGoModule(srcDir, "example.com/rwbuild_relink", map[string]string{
		"main.go": srcPath,
	}); err != nil {
		return BuildCaseResult{}, err
	}

	goCache := filepath.Join(dir, "gocache")
	llgoCache := filepath.Join(dir, "llgocache")
	llgoGoCache := filepath.Join(dir, "llgo_gocache")
	goOut := nativeExePath(filepath.Join(dir, "bin_go"))
	llgoOut := nativeExePath(filepath.Join(dir, "bin_llgo"))
	goEnv := BuildEnv(map[string]string{"GOCACHE": goCache})
	llgoEnv := BuildEnv(map[string]string{"GOCACHE": llgoGoCache, "LLGO_CACHE": llgoCache})

	// Unmeasured warmup builds to populate caches.
	if _, err := RunCommand(ctx, srcDir, goEnv, cfg.goBin, "build", "-o", goOut, "."); err != nil {
		return BuildCaseResult{}, fmt.Errorf("warmup relink (go): %w", err)
	}
	if _, err := RunCommand(ctx, srcDir, llgoEnv, cfg.llgoBin, "build", "-O2", "-cache-dir="+llgoCache, "-o", llgoOut, "."); err != nil {
		return BuildCaseResult{}, fmt.Errorf("warmup relink (llgo): %w", err)
	}

	var samples [2][]float64
	order := ABBAOrder(2, cfg.rounds)
	for _, idx := range order {
		var res CmdResult
		var err error
		if idx == 0 {
			_ = os.Remove(goOut)
			res, err = RunCommand(ctx, srcDir, goEnv, cfg.goBin, "build", "-o", goOut, ".")
		} else {
			_ = os.Remove(llgoOut)
			res, err = RunCommand(ctx, srcDir, llgoEnv, cfg.llgoBin, "build", "-O2", "-cache-dir="+llgoCache, "-o", llgoOut, ".")
		}
		if err != nil {
			return BuildCaseResult{}, fmt.Errorf("warm relink build (target=%d): %w", idx, err)
		}
		samples[idx] = append(samples[idx], float64(res.Duration.Nanoseconds())/1e6)
	}

	goSum := Summarize(samples[0])
	llgoSum := Summarize(samples[1])
	return BuildCaseResult{
		Name:        "warm_relink_json_fmt",
		Description: "Warm cache relink (output binary removed, json+fmt)",
		GoMS:        goSum,
		LLGoMS:      llgoSum,
		LLGoToGo:    safeRatio(llgoSum.Median, goSum.Median),
	}, nil
}
