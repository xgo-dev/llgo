package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// TestCompilerModeCacheParity exercises the program-dependent object in
// #3420. A1 changes only the call argument. B makes an additional, potentially
// suspending implementation reachable without changing the library source.
func TestCompilerModeCacheParity(t *testing.T) {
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
			bin := filepath.Join(t.TempDir(), "app")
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
					if err != nil || calls < 0 || (calls > 0) != (step.mode == "exec") {
						t.Fatalf("unexpected cold %s child count\n%s", step.mode, log)
					}
				}
				out, err := exec.CommandContext(t.Context(), bin).CombinedOutput()
				if err != nil || strings.TrimSpace(string(out)) != step.want {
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
}
