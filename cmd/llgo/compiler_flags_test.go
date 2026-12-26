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
	for _, cmd := range [][]string{{"build"}, {"run"}, {"ir"}, {"test"}, {"tool", "compile"}} {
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
	if err != nil || extras.compilerMode != modeExec || !slices.Equal(patterns, []string{"./p"}) {
		t.Fatalf("test mode %q, patterns %v, err %v", extras.compilerMode, patterns, err)
	}
	client, err := extras.compilerMode.client()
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
		if code := runToolCompile(tc.args, io.Discard, &stderr); code != 2 || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("compile %v returned %d, stderr %q", tc.args, code, stderr.String())
		}
	}
}
