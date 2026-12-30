package cwrap

import (
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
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
	if os.Getenv("ESP_REQUIRE_C_COV") == "1" {
		// CI sets ESP_REQUIRE_C_COV=1 so a missing LLVM toolchain fails the
		// gate instead of reporting a green run that never measured anything.
		t.Fatal("clang/llvm-profdata/llvm-cov not found; ESP_REQUIRE_C_COV=1 requires the C coverage harness")
	}
	t.Skip("clang/llvm-profdata/llvm-cov not found; skipping C coverage harness")
	return toolchain{}
}

func sibling(dir, name string) string {
	p := filepath.Join(dir, name)
	if _, err := os.Stat(p); err == nil {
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

type covResult struct {
	covered int64
	count   int64
	percent float64
}

// runCovHarness compiles src/<name>.c with coverage instrumentation, runs it,
// and returns line coverage keyed by the repo-relative target path.
func runCovHarness(t *testing.T, tc toolchain, h cHarness) map[string]covResult {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, h.name)
	src := filepath.Join("src", h.name+".c")
	args := []string{"-O0", "-g", "-fprofile-instr-generate", "-fcoverage-mapping",
		"-Wno-unused-function", "-Wno-unused-variable", "-Wno-unused-but-set-variable",
		"-Wno-unused-parameter", "-Wno-deprecated-declarations"}
	args = append(args, h.flags...)
	args = append(args, src, "-o", bin)
	if out, err := exec.Command(tc.clang, args...).CombinedOutput(); err != nil {
		t.Fatalf("compile %s: %v\n%s", src, err, out)
	}
	profraw := filepath.Join(dir, h.name+".profraw")
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "LLVM_PROFILE_FILE="+profraw)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run %s: %v\n%s", h.name, err, out)
	}
	profdata := filepath.Join(dir, h.name+".profdata")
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
	res := map[string]covResult{}
	for _, d := range rep.Data {
		for _, f := range d.Files {
			name := filepath.ToSlash(filepath.Clean(f.Filename))
			for _, target := range h.targets {
				if name == target || strings.HasSuffix(name, "/"+target) {
					res[target] = covResult{
						covered: f.Summary.Lines.Covered,
						count:   f.Summary.Lines.Count,
						percent: f.Summary.Lines.Percent,
					}
				}
			}
		}
	}
	return res
}

// checkCov runs a harness and asserts that every target file reaches the
// required line coverage percentage.
func checkCov(t *testing.T, tc toolchain, h cHarness) {
	t.Helper()
	res := runCovHarness(t, tc, h)
	for _, target := range h.targets {
		r, ok := res[target]
		if !ok {
			t.Errorf("%s: no coverage data for %s", h.name, target)
			continue
		}
		t.Logf("%-58s %6d/%-6d %6.1f%%", target, r.covered, r.count, r.percent)
		if r.percent < h.min {
			t.Errorf("%s: %s line coverage %.1f%% < %.0f%%", h.name, target, r.percent, h.min)
		}
	}
}

// ownedCFiles enumerates the C sources that belong to pkg/esp's own glue:
// everything under a _wrap, _wrap_s31 or glue directory, the ESP-SR build
// shims, the cwrap harness sources and the device target C files. Vendored
// library trees (_src, _inc, blobs, third-party csrc) are not included.
func ownedCFiles(t *testing.T) []string {
	t.Helper()
	root := filepath.Join("..", "..", "..", "..")
	var files []string
	collect := func(dir string, keep func(rel string) bool) {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".c") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if keep(rel) {
				files = append(files, rel)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	collect(filepath.Join(root, "pkg", "esp"), func(rel string) bool {
		// Harness sources under cwrap/src are tests, not product glue.
		if strings.Contains(rel, "/cwrap/src/") {
			return false
		}
		return strings.Contains(rel, "/_wrap/") ||
			strings.Contains(rel, "/_wrap_s31/") ||
			strings.Contains(rel, "/glue/") ||
			strings.Contains(rel, "/espsr/scripts/")
	})
	collect(filepath.Join(root, "targets", "device", "esp"), func(rel string) bool {
		return true
	})
	sort.Strings(files)
	return files
}

func skipC(t *testing.T) bool {
	if os.Getenv("ESP_SKIP_C_COV") == "1" {
		t.Skip("ESP_SKIP_C_COV=1: check.sh runs the C coverage step explicitly")
		return true
	}
	return false
}

// TestCScope enforces the coverage scope contract: every owned glue C file is
// either a target of a host harness or listed in cExcluded with a reason.
func TestCScope(t *testing.T) {
	if skipC(t) {
		return
	}
	tested := map[string]string{}
	for _, h := range cHarnesses {
		for _, target := range h.targets {
			if prev, ok := tested[target]; ok {
				t.Errorf("%s is targeted by both %s and %s", target, prev, h.name)
			}
			tested[target] = h.name
			if _, err := os.Stat(filepath.Join("..", "..", "..", "..", target)); err != nil {
				t.Errorf("%s: target %s does not exist: %v", h.name, target, err)
			}
		}
	}
	excluded := map[string]string{}
	for _, ex := range cExcluded {
		if ex.reason == "" {
			t.Errorf("exclusion %s has no reason", ex.path)
		}
		if _, err := os.Stat(filepath.Join("..", "..", "..", "..", ex.path)); err != nil {
			t.Errorf("exclusion %s does not exist: %v", ex.path, err)
		}
		if prev, ok := excluded[ex.path]; ok {
			t.Errorf("exclusion %s is duplicated (reasons %q and %q)", ex.path, prev, ex.reason)
		}
		if h, ok := tested[ex.path]; ok {
			t.Errorf("%s is both a target of %s and excluded", ex.path, h)
		}
		excluded[ex.path] = ex.reason
	}
	var missing []string
	for _, f := range ownedCFiles(t) {
		if _, ok := tested[f]; ok {
			continue
		}
		if _, ok := excluded[f]; ok {
			continue
		}
		missing = append(missing, f)
	}
	if len(missing) > 0 {
		t.Errorf("%d owned C file(s) are neither host-tested nor documented as excluded:\n  %s",
			len(missing), strings.Join(missing, "\n  "))
	}
}

func TestCCoverage(t *testing.T) {
	if skipC(t) {
		return
	}
	tc := findToolchain(t)
	for _, h := range cHarnesses {
		h := h
		t.Run(h.name, func(t *testing.T) {
			checkCov(t, tc, h)
		})
	}
}
