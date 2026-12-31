package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

func TestNoCmpTestSubcommand(t *testing.T) {
	for _, c := range cliCommands {
		if c.name == "cmptest" {
			t.Fatal("cmptest must NOT be registered in cliCommands")
		}
	}
	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"cmptest"}, nil, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), `unknown subcommand "cmptest"`) {
		t.Fatalf("llgo cmptest = (code=%d, stderr=%q), want exit 2 unknown subcommand", code, errBuf.String())
	}
}

func TestGoCommandLookupAndBuildTagInjection(t *testing.T) {
	t.Run("recursion_guard", func(t *testing.T) {
		t.Setenv(goToolChildGuard, "1")
		if _, err := findRealGoTool("", os.Getenv("PATH"), ""); err == nil || !strings.Contains(err.Error(), "recursive") {
			t.Fatalf("expected recursion guard error, got %v", err)
		}
	})

	t.Run("skips_self_symlink_in_path", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix symlink test")
		}
		t.Setenv(goToolChildGuard, "")
		tmp := t.TempDir()
		dir1 := filepath.Join(tmp, "bin1")
		dir2 := filepath.Join(tmp, "bin2")
		if err := os.MkdirAll(dir1, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dir2, 0o755); err != nil {
			t.Fatal(err)
		}
		fakeLLGo := filepath.Join(dir1, "llgo")
		if err := os.WriteFile(fakeLLGo, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(fakeLLGo, filepath.Join(dir1, "go")); err != nil {
			t.Fatal(err)
		}
		realGo := filepath.Join(dir2, "go")
		if err := os.WriteFile(realGo, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		// With only symlink-to-self in PATH, lookup fails.
		if _, err := findRealGoTool(fakeLLGo, dir1, ""); err == nil {
			t.Fatal("expected findRealGoTool to skip go symlink pointing to self")
		}
		// With realGo later in PATH, lookup finds realGo.
		got, err := findRealGoTool(fakeLLGo, dir1+string(os.PathListSeparator)+dir2, "")
		if err != nil {
			t.Fatalf("findRealGoTool: %v", err)
		}
		if got != realGo {
			t.Fatalf("findRealGoTool = %q, want %q", got, realGo)
		}
	})

	t.Run("prepare_list_target_C_and_module_mode", func(t *testing.T) {
		t.Setenv("LLGOENV", "off")
		t.Setenv("LLGO_TARGET", "")
		t.Setenv("GOOS", "")
		t.Setenv("GOARCH", "")
		baseEnv := []string{"PATH=" + os.Getenv("PATH")}

		// list with leading -C and -target=wasi merges llgo + target + user tags AFTER -C dir.
		inv, err := prepareGoCommand("list", true, "", []string{"-C", "/tmp/proj", "-target=wasi", "-tags", "extra", "."}, baseEnv, nil)
		if err != nil {
			t.Fatalf("prepareGoCommand(list): %v", err)
		}
		if len(inv.args) < 4 || inv.args[0] != "-C" || inv.args[1] != "/tmp/proj" || !strings.HasPrefix(inv.args[2], "-tags=") || inv.args[3] != "." {
			t.Fatalf("unexpected list args: %q", inv.args)
		}
		if !strings.Contains(inv.args[2], "llgo") || !strings.Contains(inv.args[2], "extra") {
			t.Fatalf("expected llgo and extra tags in %q", inv.args[2])
		}
		if envLookup(inv.env, "GOOS") != "wasip1" || envLookup(inv.env, "GOARCH") != "wasm" {
			t.Fatalf("expected GOOS=wasip1 GOARCH=wasm, got %s/%s", envLookup(inv.env, "GOOS"), envLookup(inv.env, "GOARCH"))
		}

		// list -m skips default llgo build tag.
		invMod, err := prepareGoCommand("list", true, "", []string{"-m", "all"}, baseEnv, nil)
		if err != nil {
			t.Fatalf("prepareGoCommand(list -m): %v", err)
		}
		if !slices.Equal(invMod.args, []string{"-m", "all"}) {
			t.Fatalf("list -m args = %q, want [-m all] (no default tags)", invMod.args)
		}

		// Non-build commands (mod, work, fmt, doc) do not inject tags.
		invDirect, err := prepareGoCommand("mod", false, "/tmp/proj", []string{"tidy"}, baseEnv, nil)
		if err != nil {
			t.Fatalf("prepareGoCommand(mod): %v", err)
		}
		if invDirect.dir != "/tmp/proj" || !slices.Equal(invDirect.args, []string{"tidy"}) {
			t.Fatalf("unexpected direct mod inv: %+v", invDirect)
		}
	})
}

func TestGOFLAGSQuotingPrecedenceAndValidation(t *testing.T) {
	t.Run("quoted_split_rules", func(t *testing.T) {
		got, err := splitGOFLAGS(`-v '-ldflags=-X main.msg=hello world' "-tags=a,b" -p=3`)
		if err != nil {
			t.Fatalf("splitGOFLAGS: %v", err)
		}
		want := []string{"-v", "-ldflags=-X main.msg=hello world", "-tags=a,b", "-p=3"}
		if !slices.Equal(got, want) {
			t.Fatalf("splitGOFLAGS = %q, want %q", got, want)
		}
		if _, err := splitGOFLAGS(`'-unterminated`); err == nil {
			t.Fatal("expected unterminated quote error")
		}
	})

	t.Run("cli_overrides_goflags_and_persisted_env", func(t *testing.T) {
		envFile := isolateEnvTest(t)
		t.Setenv("GOFLAGS", "")

		// Persist GOFLAGS in LLGOENV via `llgo env -w GOFLAGS=...`.
		if code, _, errOut := runEnvTest(t, "-w", "GOFLAGS=-O2 -p=2 -tags=fromenv -mod=readonly -count=3"); code != 0 || errOut != "" {
			t.Fatalf("llgo env -w GOFLAGS exited %d stderr=%q", code, errOut)
		}
		// Unset process GOFLAGS so persisted LLGOENV takes effect.
		os.Unsetenv("GOFLAGS")
		t.Cleanup(func() { _ = os.Unsetenv("GOFLAGS") })

		fileEnv, err := readEnvFile(envFile)
		if err != nil {
			t.Fatal(err)
		}
		fs := flag.NewFlagSet("build", flag.ContinueOnError)
		var fl cliFlags
		fl.bind(fs)
		// -count=3 is a test-only flag and must be ignored cleanly by build.
		if err := applyGOFLAGS(fs, fileEnv); err != nil {
			t.Fatalf("applyGOFLAGS: %v", err)
		}
		// Explicit CLI overrides -O2 -> -O0, -p=2 -> -p=4, -tags=fromenv -> -tags=fromcli.
		if err := fs.Parse([]string{"-O0", "-p=4", "-tags=fromcli"}); err != nil {
			t.Fatalf("fs.Parse: %v", err)
		}
		cfg, err := fl.toBuildConfigWithEnv(t.TempDir(), false, fileEnv)
		if err != nil {
			t.Fatalf("toBuildConfigWithEnv: %v", err)
		}
		if cfg.OptLevel != build.OptO0 || cfg.Jobs != 4 || !slices.Equal(cfg.BuildTags, []string{"fromcli"}) || cfg.ModMode != "readonly" {
			t.Fatalf("unexpected merged cfg: opt=%v jobs=%d tags=%v mod=%q", cfg.OptLevel, cfg.Jobs, cfg.BuildTags, cfg.ModMode)
		}
	})

	t.Run("goflags_test_cpu_ignored_by_build", func(t *testing.T) {
		t.Setenv("LLGOENV", "off")
		t.Setenv("GOFLAGS", "-cpu=1,4 -test.cpu=2")
		fs := flag.NewFlagSet("build", flag.ContinueOnError)
		var fl cliFlags
		fl.bind(fs)
		if err := applyGOFLAGS(fs, map[string]string{}); err != nil {
			t.Fatalf("applyGOFLAGS(build, -cpu=1,4): %v", err)
		}
		cfg, err := fl.toBuildConfigWithEnv(t.TempDir(), false, map[string]string{})
		if err != nil {
			t.Fatalf("toBuildConfigWithEnv: %v", err)
		}
		if cfg.Target.CPU != "" {
			t.Fatalf("build unexpectedly treated test GOFLAGS=-cpu=1,4 as Target.CPU=%q", cfg.Target.CPU)
		}

		// Target CPU names in GOFLAGS=-cpu=<name> still apply to llgo build.
		t.Setenv("GOFLAGS", "-cpu=cortex-m4")
		fs2 := flag.NewFlagSet("build", flag.ContinueOnError)
		var fl2 cliFlags
		fl2.bind(fs2)
		if err := applyGOFLAGS(fs2, map[string]string{}); err != nil {
			t.Fatalf("applyGOFLAGS(build, -cpu=cortex-m4): %v", err)
		}
		cfg2, err := fl2.toBuildConfigWithEnv(t.TempDir(), false, map[string]string{})
		if err != nil {
			t.Fatalf("toBuildConfigWithEnv(cortex-m4): %v", err)
		}
		if cfg2.Target.CPU != "cortex-m4" {
			t.Fatalf("build Target.CPU = %q, want cortex-m4", cfg2.Target.CPU)
		}
	})

	t.Run("rejects_invalid_goflags", func(t *testing.T) {
		badCases := []string{
			"-C=/tmp",
			"positional",
			"-no-such-flag=1",
			"-tags",
			"-v=notabool",
		}
		for _, raw := range badCases {
			t.Setenv("GOFLAGS", raw)
			fs := flag.NewFlagSet("build", flag.ContinueOnError)
			var fl cliFlags
			fl.bind(fs)
			if err := applyGOFLAGS(fs, nil); err == nil {
				t.Errorf("applyGOFLAGS(%q) unexpectedly succeeded", raw)
			}
		}
	})
}

func TestBugCommand(t *testing.T) {
	t.Setenv("LLGOENV", "off")
	dir := t.TempDir()

	// -n prints report without invoking browser.
	origOpen := openBrowserFunc
	opened := ""
	openBrowserFunc = func(link string) error {
		opened = link
		return nil
	}
	t.Cleanup(func() { openBrowserFunc = origOpen })

	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"bug", "-C", dir, "-n"}, nil, &out, &errBuf); code != 0 || errBuf.Len() != 0 {
		t.Fatalf("llgo bug -C -n exited %d stderr=%q", code, errBuf.String())
	}
	if opened != "" {
		t.Fatalf("llgo bug -n unexpectedly opened browser: %q", opened)
	}
	for _, want := range []string{"### What did you do?", "### Toolchain", "llgo version", "clang ", "go ", "GOOS="} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("bug report missing %q:\n%s", want, out.String())
		}
	}

	// Browser open failure prints report and exits 1.
	openBrowserFunc = func(link string) error {
		opened = link
		return errors.New("headless env")
	}
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"-C", dir, "bug"}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("llgo bug with browser failure exited %d, want 1", code)
	}
	if !strings.HasPrefix(opened, "https://github.com/xgo-dev/llgo/issues/new?") || !strings.Contains(out.String(), "### Toolchain") {
		t.Fatalf("unexpected fallback output: opened=%q stdout=%q", opened, out.String())
	}

	// Extra arguments fail with exit 2.
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"bug", "-n", "extra"}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("llgo bug extra exited %d, want 2", code)
	}
}

func TestLeadingDirFlagOnEnvAndErrorCases(t *testing.T) {
	t.Setenv("LLGOENV", "off")
	dir := t.TempDir()
	customJSON := filepath.Join(dir, "board.json")
	if err := os.WriteFile(customJSON, []byte(`{"goos":"linux","goarch":"amd64","llvm-target":"x86_64-unknown-linux-gnu"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"env", "-C", dir, "-json", "-target=board.json", "GOOS", "GOARCH"},
		{"-C", dir, "env", "-json", "-target=board.json", "GOOS", "GOARCH"},
	} {
		var out, errBuf bytes.Buffer
		if code := runCLI(args, nil, &out, &errBuf); code != 0 || errBuf.Len() != 0 {
			t.Fatalf("runCLI(%v) exited %d stderr=%q", args, code, errBuf.String())
		}
		var m map[string]string
		if err := json.Unmarshal(out.Bytes(), &m); err != nil {
			t.Fatalf("unmarshal %v: %v", args, err)
		}
		if m["GOOS"] != "linux" || m["GOARCH"] != "amd64" {
			t.Fatalf("runCLI(%v) = %v, want linux/amd64", args, m)
		}
	}

	// Duplicate -C and non-leading -C must fail cleanly.
	for _, bad := range [][]string{
		{"-C", dir, "build", "-C", dir, "."},
		{"build", "-v", "-C", dir, "."},
		{"build", "-C"},
		{"-C", filepath.Join(dir, "missing"), "env"},
	} {
		var out, errBuf bytes.Buffer
		if code := runCLI(bad, nil, &out, &errBuf); code == 0 {
			t.Errorf("runCLI(%v) unexpectedly succeeded", bad)
		}
	}
}
