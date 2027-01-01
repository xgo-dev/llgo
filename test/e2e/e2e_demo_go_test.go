package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestE2E_DemoGo_RunnableMatrix builds and executes all pure-Go runnable
// packages in _demo/go using the llgo CLI and compares stdout, stderr, and
// exit status byte-for-byte against stock `go run`.
func TestE2E_DemoGo_RunnableMatrix(t *testing.T) {
	t.Parallel()
	requireClang(t)
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go binary not found on PATH; skipping stock go run comparison")
	}

	demoGoDir := filepath.Join(resolvedRepoRoot, "_demo", "go")
	cases := []string{
		"./abimethod",
		"./cabi",
		"./createtemp-1654",
		"./gobuild",
		"./issue1538",
		"./linkname",
		"./osfile",
		"./stdlib",
		"./sync",
		"./sysopen-1654",
		"./timer",
	}

	for _, pkg := range cases {
		name := strings.TrimPrefix(pkg, "./")
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			goCmd := exec.Command(goBin, "run", pkg)
			goCmd.Dir = demoGoDir
			goCmd.Env = append(os.Environ(), "GOWORK=off")
			var goOut, goErr bytes.Buffer
			goCmd.Stdout = &goOut
			goCmd.Stderr = &goErr
			if err := goCmd.Run(); err != nil {
				t.Fatalf("stock go run %s failed: %v\nstdout:\n%s\nstderr:\n%s", pkg, err, goOut.String(), goErr.String())
			}

			bin := filepath.Join(t.TempDir(), name+".bin")
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:      demoGoDir,
				Output:   bin,
				Opt:      "-O2",
				Patterns: []string{pkg},
			})

			var llgoOut, llgoErr bytes.Buffer
			err := runWithETXTBSYRetry(context.Background(), func() error {
				llgoOut.Reset()
				llgoErr.Reset()
				llgoCmd := exec.Command(binPath)
				llgoCmd.Dir = demoGoDir
				llgoCmd.Stdout = &llgoOut
				llgoCmd.Stderr = &llgoErr
				return llgoCmd.Run()
			})
			if err != nil {
				t.Fatalf("llgo run %s failed: %v\nstdout:\n%s\nstderr:\n%s", pkg, err, llgoOut.String(), llgoErr.String())
			}

			if llgoOut.String() != goOut.String() {
				t.Fatalf("%s stdout mismatch:\ngot:\n%s\nwant:\n%s", pkg, llgoOut.String(), goOut.String())
			}
			if llgoErr.String() != goErr.String() {
				t.Fatalf("%s stderr mismatch:\ngot:\n%s\nwant:\n%s", pkg, llgoErr.String(), goErr.String())
			}
		})
	}
}

// TestE2E_DemoGo_ExportGoTypeRejectionAndCHeader verifies both halves of
// _demo/go/export compatibility on dev:
//  1. _demo/go/export's non-cgo //export functions with Go-only types (string,
//     slice, map, Go structs containing string) are cleanly rejected with
//     LLGO0165 in both -buildmode=c-shared and -buildmode=c-archive, while
//     stock `go run export.go` succeeds.
//  2. Valid C-ABI //export packages emit a companion `<stem>.h` C header in
//     both -buildmode=c-shared and -buildmode=c-archive that a C consumer can
//     #include, link against, and execute.
func TestE2E_DemoGo_ExportGoTypeRejectionAndCHeader(t *testing.T) {
	t.Parallel()
	clangBin := requireClang(t)

	t.Run("DemoGoExportRejectsGoOnlyTypes", func(t *testing.T) {
		t.Parallel()
		exportDir := filepath.Join(resolvedRepoRoot, "_demo", "go", "export")
		tmpDir := t.TempDir()

		sharedExt := ".so"
		switch runtime.GOOS {
		case "darwin":
			sharedExt = ".dylib"
		case "windows":
			sharedExt = ".dll"
		}
		for _, tc := range []struct {
			mode string
			out  string
		}{
			{"c-shared", filepath.Join(tmpDir, "libexport"+sharedExt)},
			{"c-archive", filepath.Join(tmpDir, "libexport.a")},
		} {
			stdout, stderr, err := runLLGOCommand(t, exportDir, nil,
				"build", "-buildmode="+tc.mode, "-o", tc.out, ".")
			combined := stdout + stderr
			if err == nil {
				t.Fatalf("_demo/go/export (-buildmode=%s) unexpectedly compiled without LLGO0165:\n%s", tc.mode, combined)
			}
			if !strings.Contains(combined, "LLGO0165") {
				t.Fatalf("_demo/go/export (-buildmode=%s) error missing LLGO0165:\n%s", tc.mode, combined)
			}
		}

		if goBin, err := exec.LookPath("go"); err == nil {
			goCmd := exec.Command(goBin, "run", "export.go")
			goCmd.Dir = exportDir
			goCmd.Env = append(os.Environ(), "GOWORK=off")
			out, err := goCmd.CombinedOutput()
			if err != nil {
				t.Fatalf("stock go run _demo/go/export/export.go failed: %v\n%s", err, out)
			}
			if strings.Contains(string(out), "ASSERTION FAILED") {
				t.Fatalf("stock go run _demo/go/export/export.go reported assertion failure:\n%s", out)
			}
		}
	})

	t.Run("ValidCExportEmitsHeaderAndLinksC", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("POSIX C consumer link check runs on darwin/linux")
		}
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/cexporthdr\n\ngo 1.24\n")
		writeTestFile(t, modDir, "lib.go", `package main

import "C"

//export GoAdd32
func GoAdd32(a, b int32) int32 { return a + b }

//export GoMul64
func GoMul64(a, b int64) int64 { return a * b }

func main() {}
`)
		hostDir := t.TempDir()
		hostC := writeTestFile(t, hostDir, "host.c", `#include <stdio.h>
#include "libdemo.h"

int main(void) {
    GoInt32 sum = GoAdd32(19, 23);
    GoInt64 prod = GoMul64(6, 7);
    if (sum != 42 || prod != 42) {
        fprintf(stderr, "bad result: %d %lld\n", (int)sum, (long long)prod);
        return 1;
    }
    puts("CEXPORT_HEADER_OK");
    return 0;
}
`)

		sharedExt := ".so"
		if runtime.GOOS == "darwin" {
			sharedExt = ".dylib"
		}
		for _, tc := range []struct {
			mode   string
			lib    string
			shared bool
		}{
			{"c-shared", "libdemo" + sharedExt, true},
			{"c-archive", "libdemo.a", false},
		} {
			outDir := t.TempDir()
			libPath := filepath.Join(outDir, tc.lib)
			hdrPath := filepath.Join(outDir, "libdemo.h")
			stdout, stderr, err := runLLGOCommand(t, modDir, nil,
				"build", "-buildmode="+tc.mode, "-o", libPath, ".")
			if err != nil {
				t.Fatalf("llgo build -buildmode=%s failed: %v\n%s\n%s", tc.mode, err, stdout, stderr)
			}
			hdrBytes, err := os.ReadFile(hdrPath)
			if err != nil {
				t.Fatalf("expected generated header %s for -buildmode=%s: %v", hdrPath, tc.mode, err)
			}
			hdr := string(hdrBytes)
			for _, want := range []string{
				"extern GoInt32 GoAdd32(GoInt32 a, GoInt32 b);",
				"extern GoInt64 GoMul64(GoInt64 a, GoInt64 b);",
			} {
				if !strings.Contains(hdr, want) {
					t.Fatalf("%s header missing %q:\n%s", tc.mode, want, hdr)
				}
			}

			hostBin := filepath.Join(outDir, "host")
			clangArgs := []string{"-Wall", "-Wextra", "-I" + outDir, hostC, "-o", hostBin}
			if tc.shared {
				clangArgs = append(clangArgs, "-L"+outDir, "-ldemo", "-Wl,-rpath,"+outDir)
			} else {
				clangArgs = append(clangArgs, libPath, "-lpthread", "-lm")
				if runtime.GOOS == "linux" {
					clangArgs = append(clangArgs, "-ldl")
				}
			}
			if out, err := exec.Command(clangBin, clangArgs...).CombinedOutput(); err != nil {
				t.Fatalf("clang link (%s) failed: %v\n%s", tc.mode, err, out)
			}
			var runOut bytes.Buffer
			err = runWithETXTBSYRetry(context.Background(), func() error {
				runOut.Reset()
				cmd := exec.Command(hostBin)
				cmd.Stdout = &runOut
				cmd.Stderr = &runOut
				return cmd.Run()
			})
			if err != nil || strings.TrimSpace(runOut.String()) != "CEXPORT_HEADER_OK" {
				t.Fatalf("run C consumer (%s) failed: %v\n%s", tc.mode, err, runOut.String())
			}
		}
	})
}

// TestE2E_DemoGo_FailedStacktrace verifies _demo/go/failed/stacktrace panics
// with non-zero exit status and prints the expected generic call stack frames.
func TestE2E_DemoGo_FailedStacktrace(t *testing.T) {
	t.Parallel()
	requireClang(t)

	failedDir := filepath.Join(resolvedRepoRoot, "_demo", "go", "failed", "stacktrace")
	binName := "stacktrace.bin"
	if runtime.GOOS == "windows" {
		binName = "stacktrace.exe"
	}
	binPath, _ := llgoBuild(t, buildOpts{
		Dir:    failedDir,
		Output: filepath.Join(t.TempDir(), binName),
		Opt:    "-O2",
	})

	var stdout, stderr bytes.Buffer
	err := runWithETXTBSYRetry(context.Background(), func() error {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.Command(binPath)
		cmd.Dir = failedDir
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return cmd.Run()
	})
	if err == nil {
		t.Fatalf("_demo/go/failed/stacktrace unexpectedly exited 0\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	}
	wantStdout := "In generic method\nIn generic function\nIn normal function\n"
	if strings.ReplaceAll(stdout.String(), "\r\n", "\n") != wantStdout {
		t.Fatalf("_demo/go/failed/stacktrace stdout = %q, want %q", stdout.String(), wantStdout)
	}
	errText := stderr.String()
	for _, want := range []string{
		"panic: panic occurs here",
		"main.normalFunc(",
		"main.genericFunc[string](",
		"main.(*MyStruct[string]).Method(",
		"main.main(",
	} {
		if !strings.Contains(errText, want) {
			t.Fatalf("_demo/go/failed/stacktrace stderr missing %q:\n%s", want, errText)
		}
	}
}
