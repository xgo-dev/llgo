package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestToolCompileEmitChecks(t *testing.T) {
	dir := t.TempDir()
	llgo := filepath.Join(dir, "llgo.exe")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", llgo, ".").CombinedOutput(); err != nil {
		t.Fatalf("build llgo: %v: %s", err, out)
	}
	src := filepath.Join(dir, "p.go")
	dst := filepath.Join(dir, "out")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(src, []byte("package p\n"+content+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, emit := range []string{"package", "export"} {
		run := func(mode string) ([]byte, error) {
			return exec.CommandContext(t.Context(), llgo, "tool", "compile", "-compiler-mode="+mode, "-emit="+emit, "-p", "p", "-o", dst, "-nolocalimports", src).CombinedOutput()
		}
		write("const Good = 1")
		if out, err := run("inprocess"); err != nil {
			t.Fatalf("%s: valid input: %v: %s", emit, err, out)
		}
		good, err := os.ReadFile(dst)
		if err != nil || len(good) == 0 {
			t.Fatalf("%s: missing artifact: %v", emit, err)
		}
		for _, tc := range []struct{ src, want string }{
			{"//go:noescape\nfunc Bad(x *int) {}", "can only use //go:noescape with external func implementations"},
			{`import _ "./local"`, `local import "./local" in non-local package`},
			{"var Huge chan [65536]byte", "channel element type too large"},
		} {
			write(tc.src)
			var local []byte
			for _, mode := range []string{"inprocess", "exec"} {
				out, err := run(mode)
				if err == nil || !strings.Contains(string(out), tc.want) || !bytes.Contains(out, []byte("p.go:")) {
					t.Fatalf("%s/%s: expected positioned %q, got %v: %s", emit, mode, tc.want, err, out)
				}
				if mode == "inprocess" {
					local = out
				} else if !bytes.Equal(local, out) {
					t.Fatalf("%s: inconsistent diagnostics: %q vs %q", emit, local, out)
				}
				if after, err := os.ReadFile(dst); err != nil || !bytes.Equal(good, after) {
					t.Fatalf("%s/%s: replaced valid artifact on error: %v", emit, mode, err)
				}
			}
		}
	}

	t.Run("all syntax errors", func(t *testing.T) {
		// Go's parser normally stops after ten errors per file. Check both
		// the last error in the first file and a syntax error in a later file.
		one := filepath.Join(dir, "one.go")
		two := filepath.Join(dir, "two.go")
		if err := os.WriteFile(one, []byte("package p\n"+strings.Repeat("var _ = @\n", 15)), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(two, []byte("package p\nfunc two() { var x = }\n"), 0600); err != nil {
			t.Fatal(err)
		}
		output := filepath.Join(dir, "failed.out")
		run := func(flags ...string) []byte {
			t.Helper()
			args := []string{"tool", "compile", "-e", "-p", "p", "-o", output}
			args = append(args, flags...)
			cmd := exec.CommandContext(t.Context(), llgo, append(args, "one.go", "two.go")...)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if err == nil || !bytes.Contains(out, []byte("one.go:16:")) || !bytes.Contains(out, []byte("two.go:2:")) {
				t.Fatalf("%v: missing syntax diagnostics: %v: %s", flags, err, out)
			}
			if _, err := os.Stat(output); !os.IsNotExist(err) {
				t.Fatalf("%v: expected no artifact on failure: %v", flags, err)
			}
			return out
		}
		want := run()
		for _, emit := range []string{"export", "package"} {
			for _, mode := range []string{"inprocess", "exec"} {
				if got := run("-emit="+emit, "-compiler-mode="+mode); !bytes.Equal(got, want) {
					t.Fatalf("%s/%s: diagnostics differ from plain compile -e:\n%s\nwant:\n%s", emit, mode, got, want)
				}
			}
		}
	})
}
