package plan9asm_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/target"
)

func TestReflectMakeFuncTrampolinesAllTargets(t *testing.T) {
	asmStub := "#include \"textflag.h\"\n" +
		"TEXT \"\".makeFuncStub(SB), NOSPLIT, $64\n" +
		"\tCALL\truntime\u00b7spillArgs(SB)\n" +
		"\tRET\n\n" +
		"TEXT \"\".methodValueCall(SB), NOSPLIT, $64\n" +
		"\tCALL\truntime\u00b7spillArgs(SB)\n" +
		"\tRET\n\n" +
		"TEXT \"\".unknownReflectHelper(SB), NOSPLIT, $0\n" +
		"\tCALL\truntime\u00b7spillArgs(SB)\n" +
		"\tRET\n"

	cases := []struct {
		name      string
		spec      *target.Spec
		file      string
		wantSub   []string
		clangArgs []string
	}{
		{
			name: "darwin_arm64",
			spec: &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx14.0.0"},
			file: "asm_arm64.s",
			wantSub: []string{
				`define { i64, i64, i64, i64, i64, i64, i64, i64, double, double, double, double, double, double, double, double } @"reflect.makeFuncStub"`,
				`define { i64, i64, i64, i64, i64, i64, i64, i64, double, double, double, double, double, double, double, double } @"reflect.methodValueCall"`,
				`asm sideeffect "", "={x8}"()`,
				`ptr byval([8 x i8]) %stk`,
				`@"runtime.rtReflectMakeFuncCall"(ptr %rawArgs, ptr %rawRets, ptr @"reflect.callReflect", ptr @"reflect.moveMakeFuncArgPtrs", i1 false)`,
				`@"runtime.rtReflectMakeFuncCall"(ptr %rawArgs, ptr %rawRets, ptr @"reflect.callMethod", ptr @"reflect.moveMakeFuncArgPtrs", i1 true)`,
				`define void @"reflect.unknownReflectHelper"()`,
				`"frame-pointer"="all"`,
			},
			clangArgs: []string{"-target", "arm64-apple-macosx14.0.0"},
		},
		{
			name: "linux_arm64",
			spec: &target.Spec{GOOS: "linux", GOARCH: "arm64", Triple: "aarch64-unknown-linux-gnu"},
			file: "asm_arm64.s",
			wantSub: []string{
				`@"runtime.rtReflectMakeFuncCall"`,
				`asm sideeffect "", "={x8}"()`,
			},
			clangArgs: []string{"-target", "aarch64-unknown-linux-gnu"},
		},
		{
			name: "linux_amd64",
			spec: &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"},
			file: "asm_amd64.s",
			wantSub: []string{
				`define { i64, i64, i64, double, double } @"reflect.makeFuncStub"`,
				`define { i64, i64, i64, double, double } @"reflect.methodValueCall"`,
				`@llvm.addressofreturnaddress()`,
				`getelementptr i8, ptr %ra, i64 8`,
				`@"runtime.rtReflectMakeFuncCall"`,
			},
			clangArgs: []string{"-target", "x86_64-unknown-linux-gnu"},
		},
		{
			name: "windows_amd64",
			spec: &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"},
			file: "asm_amd64.s",
			wantSub: []string{
				`define { i64, i64, i64, double, double } @"reflect.makeFuncStub"(i64 %a0, i64 %a1, i64 %a2, i64 %a3)`,
				`asm sideeffect "", "={xmm0}"()`,
				`asm sideeffect "", "={xmm3}"()`,
				`getelementptr i8, ptr %ra, i64 40`,
				`@"runtime.rtReflectMakeFuncCall"`,
			},
			clangArgs: []string{"-target", "x86_64-pc-windows-msvc"},
		},
		{
			name: "linux_386",
			spec: &target.Spec{GOOS: "linux", GOARCH: "386", Triple: "i686-unknown-linux-gnu"},
			file: "asm_386.s",
			wantSub: []string{
				`define hidden { i32, i32, i32 } @"reflect.makeFuncStub.__llgo_body"(ptr %stk, ptr %popSRetOut)`,
				`define hidden { i32, i32, i32 } @"reflect.methodValueCall.__llgo_body"(ptr %stk, ptr %popSRetOut)`,
				`module asm "  retl $4"`,
				`module asm "reflect.makeFuncStub:"`,
				`module asm "reflect.methodValueCall:"`,
				`@"runtime.rtReflectMakeFuncCall"`,
			},
			clangArgs: []string{"-target", "i686-unknown-linux-gnu", "-fPIC"},
		},
		{
			name: "windows_386",
			spec: &target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i686-pc-windows-msvc"},
			file: "asm_386.s",
			wantSub: []string{
				`define { i32, i32, i32 } @"reflect.makeFuncStub"()`,
				`define { i32, i32, i32 } @"reflect.methodValueCall"()`,
				`getelementptr i8, ptr %ra, i32 4`,
				`@"runtime.rtReflectMakeFuncCall"`,
			},
			clangArgs: []string{"-target", "i686-pc-windows-msvc"},
		},
		{
			name: "linux_arm",
			spec: &target.Spec{GOOS: "linux", GOARCH: "arm", Triple: "armv7-unknown-linux-gnueabihf"},
			file: "asm_arm.s",
			wantSub: []string{
				`define { i32, i32, i32, i32 } @"reflect.makeFuncStub"(i32 %a0, i32 %a1, i32 %a2, i32 %a3, ptr byval([4 x i8]) %stk)`,
				`@"runtime.rtReflectMakeFuncCall"`,
			},
			clangArgs: []string{"-target", "armv7-unknown-linux-gnueabihf"},
		},
		{
			name: "wasip1_wasm",
			spec: &target.Spec{GOOS: "wasip1", GOARCH: "wasm", Triple: "wasm32-unknown-wasip1"},
			file: "asm_wasm.s",
			wantSub: []string{
				`define void @"reflect.makeFuncStub"()`,
				`define void @"reflect.methodValueCall"()`,
				`@"runtime.getClosureCtx"()`,
				`@"runtime.rtWasmMakeFuncCall"(ptr %ctx, ptr null, i32 0, ptr %rawRet, i1 false)`,
				`@"runtime.rtWasmMakeFuncCall"(ptr %ctx, ptr null, i32 0, ptr %rawRet, i1 true)`,
			},
			clangArgs: []string{"-target", "wasm32-unknown-wasip1"},
		},
	}

	clangPath, _ := exec.LookPath("clang")

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			unit, err := plan9asm.Compile(plan9asm.Config{
				PkgPath: "reflect",
				Target:  tc.spec,
				Sigs: map[string]plan9asm.FuncSig{
					"reflect.makeFuncStub":         {},
					"reflect.methodValueCall":      {},
					"reflect.unknownReflectHelper": {},
				},
			}, []plan9asm.SourceFile{{Name: tc.file, Data: []byte(asmStub)}})
			if err != nil {
				t.Fatalf("Compile(%s) failed: %v", tc.name, err)
			}
			if len(unit.Files) != 1 {
				t.Fatalf("expected 1 IR file, got %d", len(unit.Files))
			}
			ir := unit.Files[0].IR
			for _, sub := range tc.wantSub {
				if !strings.Contains(ir, sub) {
					t.Errorf("IR for %s missing %q:\n%s", tc.name, sub, ir)
				}
			}
			if tc.name == "windows_386" && strings.Contains(ir, "retl $4") {
				t.Errorf("windows_386 must not emit SysV callee-pop retl $4:\n%s", ir)
			}
			if strings.Contains(ir, "nounwind") {
				t.Errorf("IR for %s must not mark trampolines nounwind:\n%s", tc.name, ir)
			}
			if clangPath != "" && len(tc.clangArgs) > 0 {
				tmpDir := t.TempDir()
				llPath := filepath.Join(tmpDir, tc.name+".ll")
				objPath := filepath.Join(tmpDir, tc.name+".o")
				if err := os.WriteFile(llPath, []byte(ir), 0o600); err != nil {
					t.Fatalf("write IR: %v", err)
				}
				args := append(append([]string{}, tc.clangArgs...), "-x", "ir", "-c", "-O1", llPath, "-o", objPath)
				if out, err := exec.Command(clangPath, args...).CombinedOutput(); err != nil {
					t.Fatalf("clang compile failed for %s: %v\n%s\nIR:\n%s", tc.name, err, out, ir)
				}
			}
		})
	}
}

func TestReflectExtractSymRefsIncludesRuntimeHook(t *testing.T) {
	asmStub := "#include \"textflag.h\"\n" +
		"TEXT \"\".makeFuncStub(SB), NOSPLIT, $64\n" +
		"\tCALL\truntime\u00b7spillArgs(SB)\n" +
		"\tRET\n"
	refs := plan9asm.ExtractSymRefs("reflect", []plan9asm.SourceFile{{Name: "asm_arm64.s", Data: []byte(asmStub)}}, nil)
	found := false
	for _, r := range refs {
		if r == "runtime.rtReflectMakeFuncCall" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("ExtractSymRefs(reflect) = %v, want runtime.rtReflectMakeFuncCall", refs)
	}
}
