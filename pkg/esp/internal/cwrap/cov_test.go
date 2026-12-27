package cwrap

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

type toolchain struct {
	clang    string
	profdata string
	cov      string
}

// findToolchain locates a clang and the llvm-profdata/llvm-cov tools matching
// it. It skips the test when no usable LLVM installation is available.
func findToolchain(t *testing.T) toolchain {
	t.Helper()
	candidates := []string{os.Getenv("CC")}
	for _, name := range []string{"llvm-profdata", "clang"} {
		if p, err := exec.LookPath(name); err == nil {
			if name == "clang" {
				candidates = append(candidates, p)
			} else {
				candidates = append(candidates, filepath.Join(filepath.Dir(p), "clang"))
			}
		}
	}
	candidates = append(candidates, "clang")
	for _, c := range candidates {
		if c == "" {
			continue
		}
		clang, err := exec.LookPath(c)
		if err != nil {
			continue
		}
		dir := filepath.Dir(clang)
		pd := sibling(dir, "llvm-profdata")
		cv := sibling(dir, "llvm-cov")
		if pd != "" && cv != "" {
			return toolchain{clang: clang, profdata: pd, cov: cv}
		}
	}
	t.Skip("clang/llvm-profdata/llvm-cov not found; skipping C coverage harness")
	return toolchain{}
}

func sibling(dir, name string) string {
	p := filepath.Join(dir, name)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

type covSummary struct {
	Data []struct {
		Files []struct {
			Filename string `json:"filename"`
			Summary  struct {
				Lines struct {
					Count   int64   `json:"count"`
					Covered int64   `json:"covered"`
					Percent float64 `json:"percent"`
				} `json:"lines"`
			} `json:"summary"`
		} `json:"files"`
	} `json:"data"`
}

// runCovHarness compiles src/<name>.c with coverage instrumentation, runs it,
// and returns per-file line coverage (keyed by file basename).
func runCovHarness(t *testing.T, tc toolchain, name string) map[string]float64 {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, name)
	src := filepath.Join("src", name+".c")
	args := []string{"-O0", "-g", "-fprofile-instr-generate", "-fcoverage-mapping",
		"-Wno-unused-function", "-Wno-unused-variable", "-Wno-unused-but-set-variable",
		src, "-o", bin}
	if out, err := exec.Command(tc.clang, args...).CombinedOutput(); err != nil {
		t.Fatalf("compile %s: %v\n%s", src, err, out)
	}
	profraw := filepath.Join(dir, name+".profraw")
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "LLVM_PROFILE_FILE="+profraw)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run %s: %v\n%s", name, err, out)
	}
	profdata := filepath.Join(dir, name+".profdata")
	if out, err := exec.Command(tc.profdata, "merge", "-sparse", profraw, "-o", profdata).CombinedOutput(); err != nil {
		t.Fatalf("llvm-profdata merge: %v\n%s", err, out)
	}
	out, err := exec.Command(tc.cov, "export", bin, "-instr-profile="+profdata).Output()
	if err != nil {
		t.Fatalf("llvm-cov export: %v", err)
	}
	var rep covSummary
	if err := json.Unmarshal(out, &rep); err != nil {
		t.Fatalf("parse llvm-cov export: %v", err)
	}
	res := map[string]float64{}
	for _, d := range rep.Data {
		for _, f := range d.Files {
			res[filepath.Base(f.Filename)] = f.Summary.Lines.Percent
			t.Logf("%s: %d/%d lines (%.1f%%)", filepath.Base(f.Filename),
				f.Summary.Lines.Covered, f.Summary.Lines.Count, f.Summary.Lines.Percent)
		}
	}
	return res
}

// checkCov runs a harness and asserts that every target file reaches the
// required line coverage percentage.
func checkCov(t *testing.T, name string, min float64, targets ...string) {
	t.Helper()
	tc := findToolchain(t)
	res := runCovHarness(t, tc, name)
	for _, target := range targets {
		pct, ok := res[target]
		if !ok {
			t.Errorf("%s: no coverage data for %s", name, target)
			continue
		}
		if pct < min {
			t.Errorf("%s: %s line coverage %.1f%% < %.0f%%", name, target, pct, min)
		}
	}
}

func TestCCoverage(t *testing.T) {
	harnesses := []struct {
		name    string
		min     float64
		targets []string
	}{
		{"arena_test", 90, []string{"arena.c"}},
		{"osal_pure_test", 90, []string{"osal_pure.c"}},
		{"osi_pure_test", 90, []string{"osi_pure.c"}},
		{"netif_pure_test", 90, []string{"netif_pure.c"}},
		{"s31_pure_test", 90, []string{"s31_pure.c"}},
	}
	for _, h := range harnesses {
		if _, err := os.Stat(filepath.Join("src", h.name+".c")); err != nil {
			continue
		}
		t.Run(h.name, func(t *testing.T) {
			checkCov(t, h.name, h.min, h.targets...)
		})
	}
}
