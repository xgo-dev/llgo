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
	t.Parallel()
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

// TestE2E_WinStdcallDirectIndirectCallbackAndWin64Parity verifies //llgo:link
// stdcall.*, //llgo:stdcall function pointers, C-to-Go callback trampolines,
// and //llgo:stdcall //export sret functions for windows/386 and windows/amd64
// via the llgo ir CLI plus optional Clang Win32 callee-cleanup assembly checks.
func TestE2E_WinStdcallDirectIndirectCallbackAndWin64Parity(t *testing.T) {
	t.Parallel()
	clangPath, err := discoverClangPath()
	if err != nil {
		t.Fatalf("e2e: %v", err)
	}

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/winstdcallfull\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import "structs"

type Pair8 struct {
	_ structs.HostLayout
	A int32
	B int32
}

type Quad24 struct {
	_ structs.HostLayout
	A int64
	B int64
	C int64
}

//llgo:stdcall
type PairCallback func(int32, Pair8) Pair8

//llgo:link winRegisterCb stdcall.WinRegisterCb
//llgo:nonblocking
func winRegisterCb(cb PairCallback, seed int32) int32 { panic("llgo:link") }

func goPairHandler(k int32, p Pair8) Pair8 {
	return Pair8{A: p.A + k, B: p.B - k}
}

//llgo:stdcall
//export WinExportSRet
func WinExportSRet(tag int32, q Quad24) Quad24 {
	return Quad24{A: q.A + int64(tag), B: q.B, C: q.C}
}

//go:noinline
func runStdcallSuite(cb PairCallback, p Pair8) int32 {
	r := cb(7, p)
	return winRegisterCb(PairCallback(goPairHandler), r.A+r.B)
}

func main() {
	_ = runStdcallSuite(PairCallback(goPairHandler), Pair8{A: 10, B: 20})
}
`)

	ir32 := extractPackageIR(llgoIR(t, buildOpts{
		Dir:    modDir,
		Opt:    "-O0",
		GC:     "precise",
		Coro:   "stackless",
		Triple: "i386-pc-windows-msvc",
		Env:    []string{"GOOS=windows", "GOARCH=386"},
	}), "main")
	for _, want := range []string{
		`declare x86_stdcallcc i32 @WinRegisterCb(ptr, i32)`,
		`call x86_stdcallcc i32 @WinRegisterCb(ptr @"main.goPairHandler$ctram.stdcall"`,
		`invoke x86_stdcallcc i64 (i32, ptr)`,
		`define internal x86_stdcallcc i64 @"main.goPairHandler$ctram.stdcall"(i32 %p0, ptr byval([8 x i8]) align 4 %p1)`,
		`define x86_stdcallcc void @WinExportSRet(ptr sret([24 x i8]) align 8 %p0, i32 %p1, ptr byval([24 x i8]) align 4 %p2)`,
	} {
		if !strings.Contains(ir32, want) {
			t.Fatalf("windows/386 IR missing %q:\n%s", want, ir32)
		}
	}

	ir64 := extractPackageIR(llgoIR(t, buildOpts{
		Dir:    modDir,
		Opt:    "-O0",
		GC:     "precise",
		Coro:   "stackless",
		Triple: "x86_64-pc-windows-msvc",
		Env:    []string{"GOOS=windows", "GOARCH=amd64"},
	}), "main")
	if strings.Contains(ir64, "x86_stdcallcc") {
		t.Fatalf("windows/amd64 IR must not contain x86_stdcallcc:\n%s", ir64)
	}
	for _, want := range []string{
		`declare i32 @WinRegisterCb(ptr, i32)`,
		`call i32 @WinRegisterCb(ptr @"main.goPairHandler$ctram.stdcall"`,
		`invoke i64 (i32, i64)`,
		`define internal i64 @"main.goPairHandler$ctram.stdcall"(i32 %p0, i64 %p1)`,
		`define void @WinExportSRet(ptr sret([24 x i8]) align 8 %p0, i32 %p1, ptr %p2)`,
	} {
		if !strings.Contains(ir64, want) {
			t.Fatalf("windows/amd64 IR missing %q:\n%s", want, ir64)
		}
	}

	if clangPath == "" {
		t.Log("clang not found (LLGO_CLANG unset and clang not on PATH); skipping i386-pc-windows-msvc assembly verification")
		return
	}
	runClangWin32ASM := func(src string) (string, string, error) {
		cmd := exec.Command(clangPath, "--target=i386-pc-windows-msvc", "-O2", "-x", "ir", "-", "-S", "-o", "-")
		cmd.Stdin = strings.NewReader(src)
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout, cmd.Stderr = &outBuf, &errBuf
		err := cmd.Run()
		return outBuf.String(), errBuf.String(), err
	}
	isUnsupportedTarget := func(msg string) bool {
		return strings.Contains(msg, "unable to create target") ||
			strings.Contains(msg, "No available targets are compatible") ||
			strings.Contains(msg, "unsupported target") ||
			strings.Contains(msg, "unknown target")
	}

	asmInput := ir32
	if _, probeErr, err := runClangWin32ASM("define x86_stdcallcc void @p(ptr captures(none) %a) { ret void }\n"); err != nil {
		if isUnsupportedTarget(probeErr) {
			t.Skipf("host clang lacks i386-pc-windows-msvc target support: %s", strings.TrimSpace(probeErr))
		}
		if _, legacyErr, lerr := runClangWin32ASM("define x86_stdcallcc void @p(ptr nocapture %a) { ret void }\n"); lerr != nil {
			if isUnsupportedTarget(legacyErr) {
				t.Skipf("host clang lacks i386-pc-windows-msvc target support: %s", strings.TrimSpace(legacyErr))
			}
			t.Fatalf("clang --target=i386-pc-windows-msvc probe failed: %v\n%s", lerr, legacyErr)
		}
		asmInput = strings.ReplaceAll(ir32, "captures(none)", "nocapture")
	}

	asm32, errText, err := runClangWin32ASM(asmInput)
	if err != nil {
		if isUnsupportedTarget(errText) {
			t.Skipf("host clang lacks i386-pc-windows-msvc target support: %s", strings.TrimSpace(errText))
		}
		t.Fatalf("clang --target=i386-pc-windows-msvc -S failed: %v\n%s", err, errText)
	}
	for _, want := range []string{
		`_WinExportSRet@28:`,
		`_WinRegisterCb@8`,
		`main.goPairHandler$ctram.stdcall@12`,
	} {
		if !strings.Contains(asm32, want) {
			t.Fatalf("Win32 stdcall ASM missing %q:\n%s", want, asm32)
		}
	}
	if !regexp.MustCompile(`(?m)^\s*retl?\s+\$?32\b`).MatchString(asm32) {
		t.Fatalf("Win32 stdcall ASM missing callee-cleanup ret 32 for WinExportSRet:\n%s", asm32)
	}
	if !regexp.MustCompile(`(?m)^\s*retl?\s+\$?12\b`).MatchString(asm32) {
		t.Fatalf("Win32 stdcall ASM missing callee-cleanup ret 12 for goPairHandler$ctram.stdcall:\n%s", asm32)
	}
}
