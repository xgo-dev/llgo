package main

import (
	"bytes"
	"flag"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/compiler"
)

func TestCompilerModeFlags(t *testing.T) {
	for _, cmd := range [][]string{{"build"}, {"run"}, {"install"}, {"ir"}, {"test"}, {"tool", "compile"}} {
		for _, bad := range []string{"worker", ""} {
			var stderr bytes.Buffer
			args := append(cmd, "-compiler-mode="+bad)
			code := runCLI(args, nil, io.Discard, &stderr)
			if code != 2 || !strings.Contains(stderr.String(), "unsupported -compiler-mode") {
				t.Errorf("llgo %v returned %d, stderr %q", args, code, stderr.String())
			}
		}
	}

	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	var fl cliFlags
	fl.bind(fs)
	if client, err := fl.compilerMode.client(); err != nil || client != nil {
		t.Fatalf("default selected client %T, err %v", client, err)
	}
	if err := fs.Parse([]string{"-compiler-mode=exec", "-compiler-mode=inprocess"}); err != nil || fl.compilerMode != modeInProcess {
		t.Fatalf("last flag selected %q, err %v", fl.compilerMode, err)
	}
	_, patterns, extras, err := parseTestCLIArgs([]string{"./p", "-compiler-mode", "exec"}, t.TempDir(), io.Discard)
	if err != nil || extras.buildFlags.compilerMode != modeExec || !slices.Equal(patterns, []string{"./p"}) {
		t.Fatalf("test mode %q, patterns %v, err %v", extras.buildFlags.compilerMode, patterns, err)
	}
	client, err := extras.buildFlags.compilerMode.client()
	if err != nil || client == nil {
		t.Fatalf("exec client %T, err %v", client, err)
	}
	defer client.Close()
	child, ok := client.(*compiler.Exec)
	path, err := os.Executable()
	if err != nil || !ok || child.Path != path || !slices.Equal(child.Args, []string{"tool", "compile", "-action"}) {
		t.Fatalf("exec selected client %+v, executable %q, err %v", client, path, err)
	}
}

func TestCompilerModeGOFLAGS(t *testing.T) {
	t.Setenv("GOFLAGS", "-compiler-mode=exec")
	for _, name := range []string{"build", "run", "install", "ir", "test"} {
		fs := flag.NewFlagSet(name, flag.ContinueOnError)
		var fl cliFlags
		fl.bind(fs)
		if err := applyGOFLAGS(fs, nil); err != nil || fl.compilerMode != modeExec {
			t.Fatalf("%s GOFLAGS: mode %q, err %v", name, fl.compilerMode, err)
		}
		if err := fs.Parse([]string{"-compiler-mode=inprocess"}); err != nil || fl.compilerMode != modeInProcess {
			t.Fatalf("%s command line: mode %q, err %v", name, fl.compilerMode, err)
		}
	}
}

func TestToolCompileRejectsMixedModes(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-compiler-mode=exec", "-o", "dep.exp", "dep.go"}, "requires -emit=package"},
		{[]string{"-replay", "action.json"}, "usage:"},
		{[]string{"-replay", "action.json", "-o", "out", "dep.go"}, "usage:"},
		{[]string{"-replay", "action.json", "-o", "out", "-V"}, "usage:"},
		{[]string{"-replay", "action.json", "-o", "out", "-p", "pkg"}, "usage:"},
		{[]string{"-action", "dep.go"}, "flag provided but not defined"},
		{[]string{"-emit=package", "-pack", "dep.go"}, "does not support"},
	} {
		var stderr bytes.Buffer
		if code := runToolCompile("", tc.args, io.Discard, &stderr); code != 2 || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("compile %v returned %d, stderr %q", tc.args, code, stderr.String())
		}
	}
}

func TestCompilerActionStreams(t *testing.T) {
	var stdout, stderr bytes.Buffer
	in := strings.NewReader("truncated")
	code := runCLI([]string{"tool", "compile", "-action"}, in, &stdout, &stderr)
	if code != 1 || in.Len() != 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "read action") {
		t.Fatalf("private action streams: code=%d unread=%d stdout=%q stderr=%q", code, in.Len(), stdout.String(), stderr.String())
	}
}
