package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type computeRunOutput struct {
	ElapsedNS int64 `json:"elapsed_ns"`
	Ops       int64 `json:"ops"`
	Checksum  int64 `json:"checksum"`
}

type computeSpec struct {
	name     string
	category string
	unit     string
	scale    float64 // converts ns/op to target display unit (1.0 for ns/op, 1e-6 for ms/call)
	nArg     int64
	goFiles  map[string]string
	cFiles   []string
}

func computeSpecs(layout RepoLayout) []computeSpec {
	return []computeSpec{
		{
			name:     "nbody",
			category: "compute",
			unit:     "ns/step",
			scale:    1.0,
			nArg:     5000000,
			goFiles:  map[string]string{"main.go": filepath.Join(layout.ComputeDir("nbody"), "main.go")},
			cFiles:   []string{layout.CFile("nbody.c")},
		},
		{
			name:     "bsearch_1m",
			category: "compute",
			unit:     "ns/lookup",
			scale:    1.0,
			nArg:     5000000,
			goFiles:  map[string]string{"main.go": filepath.Join(layout.ComputeDir("bsearch_1m"), "main.go")},
			cFiles:   []string{layout.CFile("bsearch_1m.c")},
		},
		{
			name:     "fib",
			category: "compute",
			unit:     "ms/call",
			scale:    1e-6,
			nArg:     40,
			goFiles:  map[string]string{"main.go": filepath.Join(layout.ComputeDir("fib"), "main.go")},
			cFiles:   []string{layout.CFile("fib.c")},
		},
		{
			name:     "ffi_call_nonblocking",
			category: "ffi",
			unit:     "ns/call",
			scale:    1.0,
			nArg:     5000000,
			goFiles: map[string]string{
				"main.go":  filepath.Join(layout.ComputeDir("ffi_call_nonblocking"), "main.go"),
				"helper.c": filepath.Join(layout.ComputeDir("ffi_call_nonblocking"), "helper.c"),
			},
			cFiles: []string{
				layout.CFile("ffi_main.c"),
				filepath.Join(layout.ComputeDir("ffi_call_nonblocking"), "helper.c"),
			},
		},
		{
			name:     "export_callback",
			category: "ffi",
			unit:     "ns/call",
			scale:    1.0,
			nArg:     2000000,
			goFiles: map[string]string{
				"main.go":  filepath.Join(layout.ComputeDir("export_callback"), "main.go"),
				"helper.c": filepath.Join(layout.ComputeDir("export_callback"), "helper.c"),
			},
			cFiles: []string{
				layout.CFile("cb_main.c"),
				filepath.Join(layout.ComputeDir("export_callback"), "helper.c"),
				layout.CFile("cb_callee.c"),
			},
		},
	}
}

func runDimCompute(ctx context.Context, cfg runConfig, layout RepoLayout, workDir string) ([]ComputeCaseResult, error) {
	specs := computeSpecs(layout)
	goCache := filepath.Join(workDir, "compute_gocache")
	llgoCache := filepath.Join(workDir, "compute_llgocache")
	goEnv := BuildEnv(map[string]string{"GOCACHE": goCache})
	llgoEnv := BuildEnv(map[string]string{"GOCACHE": goCache, "LLGO_CACHE": llgoCache})

	results := make([]ComputeCaseResult, 0, len(specs))
	for _, sp := range specs {
		caseDir := filepath.Join(workDir, "compute_"+sp.name)
		goModDir := filepath.Join(caseDir, "gomod")
		if err := PrepareGoModule(goModDir, "example.com/rw_"+sp.name, sp.goFiles); err != nil {
			return nil, err
		}

		goBin := nativeExePath(filepath.Join(caseDir, sp.name+"_go"))
		llgoBin := nativeExePath(filepath.Join(caseDir, sp.name+"_llgo"))
		clangBin := nativeExePath(filepath.Join(caseDir, sp.name+"_clang"))

		if _, err := RunCommand(ctx, goModDir, goEnv, cfg.goBin, "build", "-o", goBin, "."); err != nil {
			return nil, fmt.Errorf("build compute %s (go): %w", sp.name, err)
		}
		if _, err := RunCommand(ctx, goModDir, llgoEnv, cfg.llgoBin, "build", "-O3", "-cache-dir="+llgoCache, "-o", llgoBin, "."); err != nil {
			return nil, fmt.Errorf("build compute %s (llgo -O3): %w", sp.name, err)
		}
		if err := CompileClangC(ctx, cfg.clangBin, filepath.Join(caseDir, "cbuild"), layout.CDir(), sp.cFiles, clangBin, false); err != nil {
			return nil, fmt.Errorf("build compute %s (clang -O3): %w", sp.name, err)
		}

		bins := [3]string{goBin, llgoBin, clangBin}
		labels := [3]string{"go", "llgo", "clang"}
		var samples [3][]float64
		var checksums [3]int64
		var hasChk [3]bool
		var ops int64

		argN := "-n=" + strconv.FormatInt(sp.nArg, 10)
		order := ABBAOrder(3, cfg.rounds)
		for _, idx := range order {
			res, err := RunCommand(ctx, caseDir, os.Environ(), bins[idx], argN)
			if err != nil {
				return nil, fmt.Errorf("run compute %s (%s): %w", sp.name, labels[idx], err)
			}
			var out computeRunOutput
			if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &out); err != nil {
				return nil, fmt.Errorf("parse compute %s (%s) output %q: %w", sp.name, labels[idx], res.Stdout, err)
			}
			if out.Ops <= 0 {
				return nil, fmt.Errorf("compute %s (%s) reported invalid ops=%d", sp.name, labels[idx], out.Ops)
			}
			if hasChk[idx] && checksums[idx] != out.Checksum {
				return nil, fmt.Errorf("compute %s (%s) checksum drift: got %d want %d", sp.name, labels[idx], out.Checksum, checksums[idx])
			}
			checksums[idx] = out.Checksum
			hasChk[idx] = true
			ops = out.Ops
			perOp := (float64(out.ElapsedNS) / float64(out.Ops)) * sp.scale
			samples[idx] = append(samples[idx], perOp)
		}

		if checksums[0] != checksums[1] || checksums[0] != checksums[2] {
			return nil, fmt.Errorf("compute %s checksum mismatch: go=%d llgo=%d clang=%d",
				sp.name, checksums[0], checksums[1], checksums[2])
		}

		goSum := Summarize(samples[0])
		llgoSum := Summarize(samples[1])
		clangSum := Summarize(samples[2])
		results = append(results, ComputeCaseResult{
			Name:        sp.name,
			Category:    sp.category,
			Unit:        sp.unit,
			Ops:         ops,
			Checksum:    checksums[0],
			Go:          goSum,
			LLGo:        llgoSum,
			Clang:       clangSum,
			LLGoToGo:    safeRatio(llgoSum.Median, goSum.Median),
			LLGoToClang: safeRatio(llgoSum.Median, clangSum.Median),
		})
	}
	return results, nil
}
