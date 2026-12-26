package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCompilerReplayWithoutSource(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native CLI link test requires a Unix host")
	}
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skip("clang not available on PATH")
	}
	dir := t.TempDir()
	llgo := filepath.Join(dir, "llgo")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", llgo, ".").CombinedOutput(); err != nil {
		t.Fatalf("build llgo: %v\n%s", err, out)
	}
	src := filepath.Join(dir, "src")
	cache := filepath.Join(dir, "cache")
	if err := os.MkdirAll(filepath.Join(src, "lib"), 0755); err != nil {
		t.Fatal(err)
	}
	write := func(t *testing.T, path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(t *testing.T, path string) []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	write(t, filepath.Join(src, "go.mod"), []byte("module example.com/capture\n\ngo 1.24\n"))
	write(t, filepath.Join(src, "lib", "lib.go"), []byte("package lib\nfunc Double(x int) int { return x+x }\n"))
	write(t, filepath.Join(src, "main.go"), []byte("package main\nimport \"example.com/capture/lib\"\nfunc main(){println(lib.Double(21))}\n"))
	run := func(t *testing.T, cwd, wantErr string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), llgo, args...)
		cmd.Dir = cwd
		cmd.Env = append(os.Environ(), "GOWORK=off", "LLGO_CACHE="+cache, "TMPDIR="+dir)
		out, err := cmd.CombinedOutput()
		if (err != nil) != (wantErr != "") || !strings.Contains(string(out), wantErr) {
			t.Fatalf("llgo %v: %v\n%s", args, err, out)
		}
		return string(out)
	}

	log := run(t, src, "", "build", "-compiler-mode=exec", "-O2", "-x", "-work", "-o", filepath.Join(dir, "app"), ".")
	if !strings.Contains(log, "llgo tool compile -replay") {
		t.Fatalf("missing replay command in %q", log)
	}
	var work string
	for line := range strings.Lines(log) {
		if suffix, ok := strings.CutPrefix(line, "WORK="); ok {
			work = strings.TrimSpace(suffix)
		}
	}
	if work == "" {
		t.Fatal("missing WORK directory")
	}
	original := run(t, src, "", "ir", "-O2", ".")
	// The captures must remain self-contained even across directory moves.
	for _, path := range []string{src, cache} {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(dir, "moved work")
	if err := os.Rename(work, root); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(root, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	actions := make(map[string]string)
	var facts string
	for _, name := range files {
		var m struct {
			Package, Action, Facts string
			Bodies                 map[string]string
		}
		if err := json.Unmarshal(read(t, name), &m); err != nil {
			t.Fatal(err)
		}
		if m.Package == "main" {
			actions[m.Action] = name
			if m.Action == "llvm" {
				facts = m.Facts
				if facts == "" || m.Bodies["example.com/capture/lib"] == "" {
					t.Fatal("incomplete codegen inputs")
				}
			}
		}
	}
	for _, action := range []string{"package", "plan", "llvm"} {
		t.Run(action, func(t *testing.T) {
			path := actions[action]
			if path == "" {
				t.Fatalf("missing %s capture", action)
			}
			if action != "llvm" {
				t.Setenv("LLGO_CLANG", filepath.Join(dir, "missing-clang"))
			}
			dst := filepath.Join(dir, action+".out")
			replay := func(mode, wantErr string) {
				t.Helper()
				run(t, dir, wantErr, "tool", "compile", "-compiler-mode="+mode, "-replay", path, "-emit="+action, "-o", dst)
			}
			replay("inprocess", "")
			want := read(t, dst)
			if err := os.Remove(dst); err != nil {
				t.Fatal(err)
			}
			replay("exec", "")
			if len(want) == 0 || !bytes.Equal(want, read(t, dst)) {
				t.Fatalf("empty or differing %s output", action)
			}
			if action == "llvm" {
				if !strings.Contains(original, strings.TrimSpace(string(want))) {
					t.Fatal("LLVM replay differs from llgo ir")
				}
				write(t, filepath.Join(root, facts), []byte("corrupt"))
				replay("exec", "checksum mismatch")
			} else {
				write(t, path, bytes.Replace(read(t, path), []byte("\"main\""), []byte("\"wrong\""), 1))
				replay("inprocess", "replay:")
			}
			if !bytes.Equal(want, read(t, dst)) {
				t.Fatal("failed replay overwrote the previous output")
			}
		})
	}
}
