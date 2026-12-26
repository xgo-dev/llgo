package dag_test

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/target"
)

// TestE2E_WinStdcallDirectIndirectCallbackAndWin64Parity compiles a single Go
// package using //llgo:link stdcall.*, //llgo:stdcall function pointer types,
// Go-to-stdcall callback trampolines, and //llgo:stdcall //export sret/aggregate
// functions through the full Go -> GoIR -> Lower -> LIR -> LLVM IR pipeline
// for both windows/386 (i386-pc-windows-msvc) and windows/amd64
// (x86_64-pc-windows-msvc). When host clang supports i386-pc-windows-msvc, it
// also compiles the captured IR to assembly and verifies Win32 callee-cleanup
// `ret <N>` instructions.
func TestE2E_WinStdcallDirectIndirectCallbackAndWin64Parity(t *testing.T) {
	clangPath, _ := exec.LookPath("clang")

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

	captureMainIR := func(spec *target.Spec) string {
		t.Helper()
		capBE := &captureIRBackend{}
		drv, err := dag.NewDriver(dag.DriverConfig{
			Backend:   capBE,
			CacheDir:  filepath.Join(t.TempDir(), "cache"),
			ClangPath: clangPath,
		})
		if err != nil {
			t.Fatalf("NewDriver(%s): %v", spec.Triple, err)
		}
		_, buildErr := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: filepath.Join(t.TempDir(), "out.exe"),
			Target:     spec,
			Mode:       build.ModeExe,
			OptLevel:   build.OptO0,
			GCProfile:  "precise",
			CoroMode:   "stackless",
		}, ".")
		for id, text := range capBE.irByCGU {
			if strings.Contains(id, "winstdcallfull") || strings.Contains(text, "@WinExportSRet") {
				return text
			}
		}
		t.Fatalf("failed to capture main LLVM IR for %s (buildErr=%v)", spec.Triple, buildErr)
		return ""
	}

	// 1. windows/386: direct call, indirect function-pointer call, C-to-Go
	// callback trampoline, and exported sret function all use x86_stdcallcc.
	win32 := &target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i386-pc-windows-msvc"}
	ir32 := captureMainIR(win32)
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

	// 2. windows/amd64: ignores x86_stdcallcc and uses Win64 ABI throughout.
	win64 := &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"}
	ir64 := captureMainIR(win64)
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

	// 3. Optional live Clang assembly check for i386-pc-windows-msvc callee cleanup.
	if clangPath == "" {
		t.Log("clang not found in PATH; skipping i386-pc-windows-msvc assembly verification")
		return
	}
	runClangWin32ASM := func(src string) (string, string, error) {
		cmd := exec.Command(clangPath, "--target=i386-pc-windows-msvc", "-O2", "-x", "ir", "-", "-S", "-o", "-")
		cmd.Stdin = strings.NewReader(src)
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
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
