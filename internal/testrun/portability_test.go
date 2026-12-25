package testrun

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/target"
)

func TestResolveTestOutputPathWindowsExe(t *testing.T) {
	workDir := t.TempDir()
	tgt := &testTarget{pkgPath: "example.com/sub/foo", dir: t.TempDir()}
	winSpec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(windows/amd64): %v", err)
	}

	p, tmp, keep, err := resolveTestOutputPath(build.Config{
		Dir:  workDir,
		Test: build.TestOptions{CompileOnly: true},
	}, tgt, winSpec, false)
	if err != nil || tmp != "" || !keep || p != filepath.Join(workDir, "foo.test.exe") {
		t.Fatalf("windows -c output = (%q, %q, %v, %v), want foo.test.exe", p, tmp, keep, err)
	}

	outDir := filepath.Join(workDir, "bins")
	p, tmp, keep, err = resolveTestOutputPath(build.Config{
		Dir:        workDir,
		OutputPath: outDir + string(filepath.Separator),
	}, tgt, winSpec, true)
	if err != nil || tmp != "" || !keep || p != filepath.Join(outDir, "foo.test.exe") {
		t.Fatalf("windows -o dir output = (%q, %q, %v, %v), want foo.test.exe", p, tmp, keep, err)
	}

	// Non-compile-only temp path also carries .exe suffix for Windows execution.
	p, tmp, keep, err = resolveTestOutputPath(build.Config{Dir: workDir}, tgt, winSpec, false)
	if tmp != "" {
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	}
	if err != nil || tmp == "" || keep || !strings.HasSuffix(p, "foo.test.exe") {
		t.Fatalf("windows temp test output = (%q, %q, %v, %v), want *foo.test.exe", p, tmp, keep, err)
	}
}
