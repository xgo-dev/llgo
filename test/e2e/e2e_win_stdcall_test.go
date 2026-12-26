package e2e

import (
	"bytes"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// TestE2E_Win32StdcallDirectiveEndToEndIRAndASM compiles //llgo:stdcall and
// //export for windows/386 (i686-pc-windows-msvc) via the llgo ir CLI and
// verifies x86_stdcallcc LLVM IR and Clang Win32 mangled assembly.
func TestE2E_Win32StdcallDirectiveEndToEndIRAndASM(t *testing.T) {
	clangPath := requireClangAnyHost(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/win32std\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import "structs"

type S8 struct { _ structs.HostLayout; A, B int32 }
type S24 struct { _ structs.HostLayout; A, B, C int64 }

//llgo:stdcall
//export WinAdd
func WinAdd(a, b int32) int32 { return a + b }

//llgo:stdcall
//export WinEchoS8
func WinEchoS8(k int32, v S8) S8 { return S8{A: v.A + k, B: v.B + k} }

//llgo:stdcall
//export WinEchoS24
func WinEchoS24(v S24) S24 { return v }

func main() {}
`)

	irDump := llgoIR(t, buildOpts{
		Dir:    modDir,
		Opt:    "-O0",
		GC:     "precise",
		Coro:   "stackless",
		Triple: "i686-pc-windows-msvc",
		Env:    []string{"GOOS=windows", "GOARCH=386"},
	})
	ir := extractPackageIR(irDump, "main")
	if ir == "" {
		t.Fatalf("failed to extract main package IR from llgo ir output:\n%s", irDump)
	}

	wantPatterns := []*regexp.Regexp{
		regexp.MustCompile(`define x86_stdcallcc i32 @WinAdd\(i32 %[^,]+, i32 %[^)]+\)`),
		regexp.MustCompile(`define x86_stdcallcc i64 @WinEchoS8\(i32 %[^,]+, ptr byval\(\[8 x i8\]\) align 4 %[^)]+\)`),
		regexp.MustCompile(`define x86_stdcallcc void @WinEchoS24\(ptr sret\(\[24 x i8\]\) align 8 %[^,]+, ptr byval\(\[24 x i8\]\) align 4 %[^)]+\)`),
	}
	for _, re := range wantPatterns {
		if !re.MatchString(ir) {
			t.Fatalf("Win32 stdcall IR missing pattern %q:\n%s", re.String(), ir)
		}
	}

	cmd := exec.Command(clangPath, "--target=i686-pc-windows-msvc", "-O2", "-x", "ir", "-", "-S", "-o", "-")
	cmd.Stdin = strings.NewReader(ir)
	var asmBuf, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &asmBuf, &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("clang i686-pc-windows-msvc -S failed: %v\n%s", err, errBuf.String())
	}
	for _, want := range []string{`_WinAdd@8:`, `_WinEchoS8@12:`, `_WinEchoS24@24:`} {
		if !strings.Contains(asmBuf.String(), want) {
			t.Fatalf("Win32 stdcall ASM missing %q:\n%s", want, asmBuf.String())
		}
	}
}
