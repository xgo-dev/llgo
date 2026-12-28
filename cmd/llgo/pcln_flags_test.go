package main

import (
	"bytes"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

func TestCLIPCLNAndDWARFFlags(t *testing.T) {
	// Invalid -pclntab and -pclntab-load values are rejected cleanly.
	for _, args := range [][]string{
		{"build", "-pclntab=bogus", "."},
		{"build", "-pclntab-load=eager", "."},
		{"build", "-pclntab=embedded", "-pclntab-load=required", "."},
		{"build", "-pclntab=embedded", "-pclntab-load=background", "."},
		{"build", "-pclntab=none", "-pclntab-load=none", "."},
		{"build", "-pclntab=external", "-lto=thin", "."},
		{"build", "-pclntab=external", "-lto=full", "."},
		{"build", "-target=wasi", "-pclntab=external", "-lto=thin", "."},
		{"build", "-buildmode=c-archive", "-pclntab=external", "."},
		{"build", "-buildmode=c-shared", "-pclntab=external", "."},
		{"build", "-asan", "-race", "."},
		{"build", "-asan", "-msan", "."},
		{"build", "-race", "-msan", "."},
		{"ir", "-pclntab=external", "."},
	} {
		var out, errBuf bytes.Buffer
		if code := runCLI(args, nil, &out, &errBuf); code == 0 {
			t.Errorf("runCLI(%q) unexpectedly succeeded", args)
		}
	}

	// `llgo ir` omits DWARF by default and emits DWARF with -ldflags=-w=false or -g.
	if runtime.GOARCH == "wasm" {
		t.Skip("skipped under wasm")
	}
	modDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/irflags\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte("package main\nfunc main() { println(1) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(modDir)

	var irDef, irErr bytes.Buffer
	if code := runCLI([]string{"ir", "-cache-dir=" + cacheDir, "."}, nil, &irDef, &irErr); code != 0 {
		t.Fatalf("llgo ir default failed (%d): %s", code, irErr.String())
	}
	if strings.Contains(irDef.String(), "!DICompileUnit(") {
		t.Fatalf("llgo ir default unexpectedly emitted DWARF metadata")
	}

	var irDbg, irDbgErr bytes.Buffer
	if code := runCLI([]string{"ir", "-cache-dir=" + cacheDir, "-ldflags=-s -w=false", "."}, nil, &irDbg, &irDbgErr); code != 0 {
		t.Fatalf("llgo ir -ldflags='-s -w=false' failed (%d): %s", code, irDbgErr.String())
	}
	if !strings.Contains(irDbg.String(), "!DICompileUnit(") {
		t.Fatalf("llgo ir -ldflags='-s -w=false' did not emit DWARF metadata")
	}

	// Real CLI build with -pclntab=external and -ldflags="-s -w".
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return
	}
	if _, err := exec.LookPath("clang"); err != nil {
		return
	}
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(`package main
import (
	"fmt"
	"runtime"
	"strings"
)
func main() {
	_, f, l, ok := runtime.Caller(0)
	fmt.Printf("cli:%v:%v:%d\n", ok, strings.HasSuffix(f, "main.go"), l)
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	outBin := filepath.Join(t.TempDir(), "cliext")
	var bOut, bErr bytes.Buffer
	if code := runCLI([]string{
		"build", "-O2", "-cache-dir=" + cacheDir,
		"-ldflags=-s -w", "-pclntab=external", "-o", outBin, ".",
	}, nil, &bOut, &bErr); code != 0 {
		t.Fatalf("llgo build -pclntab=external failed (%d): %s", code, bErr.String())
	}
	if _, err := os.Stat(outBin + ".pclntab"); err != nil {
		t.Fatalf("expected sidecar %s.pclntab: %v", outBin, err)
	}
	runOut, err := exec.Command(outBin).CombinedOutput()
	if err != nil {
		t.Fatalf("exec %s failed: %v\n%s", outBin, err, runOut)
	}
	if got := strings.TrimSpace(string(runOut)); got != "cli:true:true:8" {
		t.Fatalf("cli external output = %q, want %q", got, "cli:true:true:8")
	}
}

func TestCLITrimPathFlagWiring(t *testing.T) {
	var fl cliFlags
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	fl.bind(fs)
	if err := fs.Parse([]string{"-trimpath", "-O2"}); err != nil {
		t.Fatalf("parse -trimpath: %v", err)
	}
	cfg, err := fl.toBuildConfig(t.TempDir())
	if err != nil {
		t.Fatalf("toBuildConfig: %v", err)
	}
	if !cfg.TrimPath || cfg.OptLevel != build.OptO2 {
		t.Fatalf("unexpected build config: TrimPath=%v OptLevel=%v", cfg.TrimPath, cfg.OptLevel)
	}
}
