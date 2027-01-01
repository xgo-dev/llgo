package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func runIsolatedInstallLLGO(t *testing.T, llgoBin, dir string, extraEnv []string, args ...string) (int, string, string) {
	t.Helper()
	base := cleanCacheEnv(os.Environ())
	drop := map[string]bool{
		"GOFLAGS": true,
		"GOBIN":   true,
	}
	env := make([]string, 0, len(base)+len(extraEnv)+1)
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if drop[k] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "LLGO_SYSROOT_CACHE=off")
	env = append(env, extraEnv...)

	cmd := exec.CommandContext(t.Context(), llgoBin, args...)
	cmd.Dir = dir
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		} else {
			t.Fatalf("exec %s %v failed: %v", llgoBin, args, err)
		}
	}
	return code, stdout.String(), stderr.String()
}

func writeTestModuleFile(t *testing.T, root, rel, body string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func parseLLGOMetricLines(stderr string) []map[string]string {
	var out []map[string]string
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "llgo: ") || !strings.Contains(line, "plan_cache_hit=") {
			continue
		}
		m := make(map[string]string)
		for _, field := range strings.Fields(strings.TrimPrefix(line, "llgo: ")) {
			if k, v, ok := strings.Cut(field, "="); ok {
				m[k] = v
			}
		}
		out = append(out, m)
	}
	return out
}

func TestInstallNonMainBuildParity(t *testing.T) {
	t.Parallel()
	llgoBin := buildFreshLLGOBinary(t)

	t.Run("BrokenNonMainCGoHelper", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestModuleFile(t, modDir, "go.mod", "module example.com/brokencgo\n\ngo 1.24\n")
		writeTestModuleFile(t, modDir, "helper.c", "#error \"install_nonmain_cgo_helper_boom\"\n")
		writeTestModuleFile(t, modDir, "lib.go", `package brokencgo

/*
extern int broken_helper(void);
*/
import "C"

func Call() int {
	return int(C.broken_helper())
}
`)

		buildCache := filepath.Join(t.TempDir(), "build-cache")
		buildCode, _, buildStderr := runIsolatedInstallLLGO(t, llgoBin, modDir, nil,
			"build", "-O0", "-cache-dir="+buildCache, ".")
		if buildCode == 0 {
			t.Fatalf("expected llgo build . to fail on broken helper.c, exited 0\nstderr:\n%s", buildStderr)
		}
		if !strings.Contains(buildStderr, "install_nonmain_cgo_helper_boom") {
			t.Fatalf("llgo build . missing expected C compiler error\nstderr:\n%s", buildStderr)
		}

		installCache := filepath.Join(t.TempDir(), "install-cache")
		gobin := filepath.Join(t.TempDir(), "gobin")
		instCode, _, instStderr := runIsolatedInstallLLGO(t, llgoBin, modDir, []string{"GOBIN=" + gobin},
			"install", "-O0", "-cache-dir="+installCache, ".")
		if instCode == 0 {
			t.Fatalf("expected llgo install . to fail on broken helper.c, exited 0\nstderr:\n%s", instStderr)
		}
		if !strings.Contains(instStderr, "install_nonmain_cgo_helper_boom") {
			t.Fatalf("llgo install . missing expected C compiler error\nstderr:\n%s", instStderr)
		}
		if entries, err := os.ReadDir(gobin); err == nil && len(entries) != 0 {
			t.Fatalf("unexpected files installed into GOBIN on failed non-main install: %v", entries)
		}
	})

	t.Run("ValidNonMainWarmCacheHit", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestModuleFile(t, modDir, "go.mod", "module example.com/warmnonmain\n\ngo 1.24\n")
		writeTestModuleFile(t, modDir, "helper.c", "int warm_mul(int x) { return x * 3; }\n")
		writeTestModuleFile(t, modDir, "lib.go", `package warmnonmain

/*
extern int warm_mul(int x);
int warm_inc(int x) { return x + 1; }
*/
import "C"

func Compute(x int) int {
	return int(C.warm_mul(C.warm_inc(C.int(x))))
}
`)

		cacheDir := filepath.Join(t.TempDir(), "cache")
		gobin := filepath.Join(t.TempDir(), "gobin")

		// Cold install populates L1/L2/Plan/L3 cache (including CGo preamble & helper.c).
		code, _, coldStderr := runIsolatedInstallLLGO(t, llgoBin, modDir, []string{"GOBIN=" + gobin},
			"install", "-v", "-O0", "-cache-dir="+cacheDir, ".")
		if code != 0 {
			t.Fatalf("cold llgo install . failed (code=%d)\nstderr:\n%s", code, coldStderr)
		}
		coldLines := parseLLGOMetricLines(coldStderr)
		if len(coldLines) != 1 {
			t.Fatalf("expected 1 metric line from cold llgo install -v, got %d\nstderr:\n%s", len(coldLines), coldStderr)
		}
		coldRebuilt, err := strconv.Atoi(coldLines[0]["cgus_rebuilt"])
		if err != nil || coldRebuilt <= 0 || coldLines[0]["plan_cache_hit"] != "false" {
			t.Fatalf("unexpected cold install metrics: %v\nstderr:\n%s", coldLines[0], coldStderr)
		}
		if _, err := os.Stat(gobin); err == nil {
			t.Fatalf("non-main llgo install unexpectedly created GOBIN directory %s", gobin)
		}

		// Second install hits warm cache with zero recompilation.
		code, _, warmStderr := runIsolatedInstallLLGO(t, llgoBin, modDir, []string{"GOBIN=" + gobin},
			"install", "-v", "-O0", "-cache-dir="+cacheDir, ".")
		if code != 0 {
			t.Fatalf("warm llgo install . failed (code=%d)\nstderr:\n%s", code, warmStderr)
		}
		warmLines := parseLLGOMetricLines(warmStderr)
		if len(warmLines) != 1 {
			t.Fatalf("expected 1 metric line from warm llgo install -v, got %d\nstderr:\n%s", len(warmLines), warmStderr)
		}
		warmHits, err := strconv.Atoi(warmLines[0]["cgus_cache_hit"])
		if err != nil || warmHits <= 0 ||
			warmLines[0]["plan_cache_hit"] != "true" ||
			warmLines[0]["pkgs_stage2"] != "0" ||
			warmLines[0]["cgus_rebuilt"] != "0" ||
			warmLines[0]["relinked"] != "false" {
			t.Fatalf("warm llgo install missed cache: %v\nstderr:\n%s", warmLines[0], warmStderr)
		}

		// Subsequent `llgo build .` reuses the exact same cached artifacts populated by `llgo install .`.
		code, _, buildStderr := runIsolatedInstallLLGO(t, llgoBin, modDir, nil,
			"build", "-v", "-O0", "-cache-dir="+cacheDir, ".")
		if code != 0 {
			t.Fatalf("post-install llgo build . failed (code=%d)\nstderr:\n%s", code, buildStderr)
		}
		buildLines := parseLLGOMetricLines(buildStderr)
		if len(buildLines) != 1 ||
			buildLines[0]["plan_cache_hit"] != "true" ||
			buildLines[0]["cgus_rebuilt"] != "0" {
			t.Fatalf("llgo build . did not share cache with llgo install .: %v\nstderr:\n%s", buildLines, buildStderr)
		}
	})

	t.Run("MixedMainAndNonMainInstall", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestModuleFile(t, modDir, "go.mod", "module example.com/mixedinstall\n\ngo 1.24\n")
		writeTestModuleFile(t, modDir, "shared/shared.go", `package shared

func Greeting() string { return "mixed-ok" }
`)
		writeTestModuleFile(t, modDir, "cmd/greeter/main.go", `package main

import (
	"fmt"

	"example.com/mixedinstall/shared"
)

func main() {
	fmt.Println(shared.Greeting())
}
`)
		writeTestModuleFile(t, modDir, "standalone/helper.c", "int standalone_val(void) { return 7; }\n")
		writeTestModuleFile(t, modDir, "standalone/lib.go", `package standalone

/*
extern int standalone_val(void);
*/
import "C"

func Val() int {
	return int(C.standalone_val())
}
`)

		cacheDir := filepath.Join(t.TempDir(), "cache")
		gobin := filepath.Join(t.TempDir(), "gobin")

		// Cold mixed install builds & validates non-main libraries AND installs cmd/greeter.
		code, _, stderr := runIsolatedInstallLLGO(t, llgoBin, modDir, []string{"GOBIN=" + gobin},
			"install", "-v", "-O0", "-cache-dir="+cacheDir, "./...")
		if code != 0 {
			t.Fatalf("cold mixed llgo install ./... failed (code=%d)\nstderr:\n%s", code, stderr)
		}
		installedBin := filepath.Join(gobin, "greeter")
		out, err := exec.CommandContext(t.Context(), installedBin).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "mixed-ok" {
			t.Fatalf("installed greeter output = (%q, %v), want %q", string(out), err, "mixed-ok")
		}
		entries, err := os.ReadDir(gobin)
		if err != nil || len(entries) != 1 || entries[0].Name() != "greeter" {
			t.Fatalf("unexpected GOBIN contents after mixed install: %v, err=%v", entries, err)
		}

		// Warm mixed install hits cache for both non-main libraries and main binary.
		code, _, warmStderr := runIsolatedInstallLLGO(t, llgoBin, modDir, []string{"GOBIN=" + gobin},
			"install", "-v", "-O0", "-cache-dir="+cacheDir, "./...")
		if code != 0 {
			t.Fatalf("warm mixed llgo install ./... failed (code=%d)\nstderr:\n%s", code, warmStderr)
		}
		warmLines := parseLLGOMetricLines(warmStderr)
		if len(warmLines) != 2 {
			t.Fatalf("expected 2 metric lines (non-main + main) on warm mixed install, got %d\nstderr:\n%s", len(warmLines), warmStderr)
		}
		for i, m := range warmLines {
			if m["plan_cache_hit"] != "true" || m["cgus_rebuilt"] != "0" || m["relinked"] != "false" {
				t.Fatalf("warm mixed install line %d missed cache: %v\nstderr:\n%s", i, m, warmStderr)
			}
		}

		// Breaking the standalone non-main CGo library (not imported by cmd/greeter)
		// must fail `llgo install ./...` and surface the C error.
		writeTestModuleFile(t, modDir, "standalone/helper.c", "#error \"mixed_standalone_cgo_boom\"\n")
		gobinBroken := filepath.Join(t.TempDir(), "gobin-broken")
		code, _, brokenStderr := runIsolatedInstallLLGO(t, llgoBin, modDir, []string{"GOBIN=" + gobinBroken},
			"install", "-O0", "-cache-dir="+cacheDir, "./...")
		if code == 0 {
			t.Fatalf("expected mixed llgo install ./... to fail when standalone helper.c has #error\nstderr:\n%s", brokenStderr)
		}
		if !strings.Contains(brokenStderr, "mixed_standalone_cgo_boom") {
			t.Fatalf("mixed llgo install ./... missing C compiler error\nstderr:\n%s", brokenStderr)
		}
		if _, err := os.Stat(filepath.Join(gobinBroken, "greeter")); err == nil {
			t.Fatalf("mixed llgo install ./... installed greeter despite broken library package")
		}
	})

	t.Run("NonMainExecCompilerMode", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestModuleFile(t, modDir, "go.mod", "module example.com/execnonmain\n\ngo 1.24\n")
		writeTestModuleFile(t, modDir, "lib.go", `package execnonmain

func Double(x int) int { return x * 2 }
`)

		cacheDir := filepath.Join(t.TempDir(), "cache")
		code, _, coldStderr := runIsolatedInstallLLGO(t, llgoBin, modDir, nil,
			"install", "-compiler-mode=exec", "-v", "-O0", "-cache-dir="+cacheDir, ".")
		if code != 0 || !strings.Contains(coldStderr, "compiler_execs=") {
			t.Fatalf("cold non-main install -compiler-mode=exec failed (code=%d)\nstderr:\n%s", code, coldStderr)
		}

		code, _, warmStderr := runIsolatedInstallLLGO(t, llgoBin, modDir, nil,
			"install", "-compiler-mode=exec", "-v", "-O0", "-cache-dir="+cacheDir, ".")
		if code != 0 {
			t.Fatalf("warm non-main install -compiler-mode=exec failed (code=%d)\nstderr:\n%s", code, warmStderr)
		}
		warmLines := parseLLGOMetricLines(warmStderr)
		if len(warmLines) != 1 || warmLines[0]["plan_cache_hit"] != "true" || warmLines[0]["cgus_rebuilt"] != "0" {
			t.Fatalf("warm non-main install -compiler-mode=exec missed cache: %v\nstderr:\n%s", warmLines, warmStderr)
		}
	})
}
