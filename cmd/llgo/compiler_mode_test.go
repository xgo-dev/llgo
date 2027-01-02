package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func compilerTestBinary(t *testing.T) string {
	t.Helper()
	switch runtime.GOOS {
	case "darwin", "linux", "windows":
	default:
		t.Skipf("native compiler tests require macOS, Linux or Windows, got %s", runtime.GOOS)
	}
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skip("clang not available on PATH")
	}
	llgo := sharedLLGOBinary(t)
	// Every cold build must execute its own compiler actions, even if the
	// developer has additional cache layers configured.
	t.Setenv("LLGOENV", "off")
	t.Setenv("LLGO_REMOTE_CACHE", "")
	t.Setenv("LLGO_SYSROOT_CACHE", "off")
	t.Setenv("GOWORK", "off")
	return llgo
}

// TestCompilerModeCacheParity exercises the program-dependent object in
// #3420. A1 changes only the call argument. B makes an additional, potentially
// suspending implementation reachable without changing the library source.
func TestCompilerModeCacheParity(t *testing.T) {
	llgo := compilerTestBinary(t)

	const lib = `package lib
type Op interface { Apply(int) int }

//go:noinline
func Run(o Op, x int) int { return o.Apply(x) + 1 }
`
	const common = `package main
import "example.com/split/lib"
type Fast struct{ n int }
func (f *Fast) Apply(x int) int { return x + f.n }
`
	const a = common + "func main() { println(lib.Run(&Fast{2}, 10)) }\n"
	a1 := strings.Replace(a, "10", "11", 1)
	const b = common + `type Wait struct{ ch chan int }
func (w *Wait) Apply(x int) int { return x + <-w.ch }
func main() {
	println(lib.Run(&Fast{2}, 10))
	ch := make(chan int, 1)
	ch <- 20
	println(lib.Run(&Wait{ch}, 10))
}
`

	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(t *testing.T, name, contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(t, "go.mod", "module example.com/split\n\ngo 1.24\n")
	write(t, "lib/run.go", lib)

	// Keep the source paths identical but start each direction with an
	// independent cache so that a cache hit cannot hide a broken adapter.
	for _, pair := range [][2]string{{"inprocess", "exec"}, {"exec", "inprocess"}} {
		first, other := pair[0], pair[1]
		t.Run(first+"-cold", func(t *testing.T) {
			cache := filepath.Join(t.TempDir(), "cache")
			bin := filepath.Join(t.TempDir(), hostExecutableName("app"))
			run := func(mode, action string, flags ...string) string {
				t.Helper()
				args := []string{action, "-compiler-mode=" + mode, "-O2", "-cache-dir=" + cache}
				args = append(args, flags...)
				cmd := exec.CommandContext(t.Context(), llgo, append(args, ".")...)
				cmd.Dir = dir
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("llgo %v: %v\n%s", args, err, out)
				}
				return string(out)
			}
			var previous string
			for _, step := range []struct {
				name, mode, src, want string
				planHit               bool
				packages, rebuilt     int
			}{
				{"A", first, a, "13", false, 2, 2},
				{"A-warm", other, a, "13", true, 0, 0},
				{"A1", other, a1, "14", true, 1, 1},
				{"A1-warm", first, a1, "14", true, 0, 0},
				{"B", first, b, "13\n31", false, 1, 2},
				{"A-restored", other, a, "13", true, 0, 0},
			} {
				if step.src != previous {
					write(t, "main.go", step.src)
					previous = step.src
				}
				log := run(step.mode, "build", "-v", "-o", bin)
				metrics := make(map[string]string)
				for _, field := range strings.Fields(log) {
					if k, v, ok := strings.Cut(field, "="); ok {
						metrics[k] = v
					}
				}
				if metrics["plan_cache_hit"] != strconv.FormatBool(step.planHit) ||
					metrics["pkgs_stage2"] != strconv.Itoa(step.packages) ||
					metrics["cgus_rebuilt"] != strconv.Itoa(step.rebuilt) ||
					metrics["cgus_cache_hit"] != strconv.Itoa(2-step.rebuilt) {
					t.Fatalf("%s (%s): unexpected invalidation\n%s", step.name, step.mode, log)
				}
				if step.name == "A" {
					calls, err := strconv.Atoi(metrics["compiler_execs"])
					if (step.mode == "inprocess" && metrics["compiler_execs"] != "") || (step.mode == "exec" && (err != nil || calls <= 0 || metrics["compiler_spawn"] == "")) {
						t.Fatalf("unexpected cold %s child count\n%s", step.mode, log)
					}
				}
				out, err := exec.CommandContext(t.Context(), bin).CombinedOutput()
				if err != nil || strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n")) != step.want {
					t.Fatalf("%s (%s): got %q, %v, want %q", step.name, step.mode, out, err, step.want)
				}
				if step.name == "A" || step.name == "B" {
					ir := run(step.mode, "ir")
					if !strings.Contains(ir, "example.com/split/lib.Run") ||
						strings.Contains(ir, "example.com/split/lib.Run$resume") != (step.name == "B") {
						t.Fatalf("%s (%s): unexpected lib.Run coroutine lowering", step.name, step.mode)
					}
				}
			}
		})
	}

	t.Run("install", func(t *testing.T) {
		write(t, "main.go", a)
		binDir := t.TempDir()
		cache := filepath.Join(t.TempDir(), "cache")
		cmd := exec.CommandContext(t.Context(), llgo, "install", "-j=2", "-v", "-cache-dir="+cache, ".")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOBIN="+binDir, "GOFLAGS=-compiler-mode=exec")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "compiler_execs=") {
			t.Fatalf("install with exec compiler: %v\n%s", err, out)
		}
		out, err = exec.CommandContext(t.Context(), filepath.Join(binDir, hostExecutableName("split"))).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "13" {
			t.Fatalf("installed executable: %v, output %q", err, out)
		}
	})

	// Exercise the real run/test entry points. Warm the standard library
	// locally, then edit the test so exec must compile the changed package.
	t.Run("run-and-test", func(t *testing.T) {
		write(t, "main.go", a)
		cache := filepath.Join(t.TempDir(), "cache")
		check := func(action, mode string, flags ...string) {
			t.Helper()
			args := []string{action, "-compiler-mode=" + mode, "-cache-dir=" + cache, "-j=2"}
			args = append(args, flags...)
			cmd := exec.CommandContext(t.Context(), llgo, append(args, ".")...)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("llgo %v: %v\n%s", args, err, out)
			}
			if mode == "exec" {
				for _, field := range strings.Fields(string(out)) {
					if v, ok := strings.CutPrefix(field, "compiler_execs="); ok {
						if n, err := strconv.Atoi(v); err == nil && n > 0 {
							return
						}
					}
				}
				t.Fatalf("no compiler child for %s:\n%s", action, out)
			}
		}
		check("run", "exec", "-v")
		write(t, "main_test.go", "package main\nimport \"testing\"\nfunc TestA(t *testing.T){}\n")
		check("test", "inprocess", "-count=1")
		write(t, "main_test.go", "package main\nimport \"testing\"\nfunc TestB(t *testing.T){ t.Log(42) }\n")
		check("test", "exec", "-count=1", "-metrics")
	})
}

func TestOverlaySingleFileIncrementalBuild(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native CLI link and run test requires a Unix host")
	}
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skip("clang not available on PATH")
	}
	llgo := filepath.Join(t.TempDir(), "llgo")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", llgo, ".").CombinedOutput(); err != nil {
		t.Fatalf("build llgo: %v\n%s", err, out)
	}

	dir := t.TempDir()
	cache := filepath.Join(t.TempDir(), "cache")
	bin := filepath.Join(t.TempDir(), "app")
	if err := os.MkdirAll(filepath.Join(dir, "dep"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mainSrc := "package main\nimport \"example.com/ovcli/dep\"\nfunc main() { println(dep.Val()) }\n"
	write("go.mod", "module example.com/ovcli\n\ngo 1.24\n")
	write("dep/dep.go", "package dep\nfunc Val() string { return \"v1\" }\n")
	write("main.go", mainSrc)

	run := func(extra ...string) string {
		t.Helper()
		args := append([]string{"build", "-v", "-O2", "-cache-dir=" + cache, "-o", bin}, extra...)
		args = append(args, ".")
		cmd := exec.CommandContext(t.Context(), llgo, args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("llgo %v: %v\n%s", args, err, out)
		}
		return string(out)
	}

	_ = run()

	touched := filepath.Join(t.TempDir(), "main_touched.go")
	if err := os.WriteFile(touched, []byte(mainSrc+"// 1-line comment\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ovPath := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(ovPath, []byte(fmt.Sprintf(`{"Replace": {"main.go": %q}}`, touched)), 0o644); err != nil {
		t.Fatal(err)
	}
	log := run("-overlay=" + ovPath)
	if !strings.Contains(log, "pkgs_stage2=1 ") {
		t.Fatalf("expected 1-comment -overlay edit to rebuild strictly 1 package, got:\n%s", log)
	}
}
