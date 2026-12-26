package plan9asm

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestLinuxRawVforkSyscallWrapper(t *testing.T) {
	tests := []struct {
		goarch    string
		asmSrc    string
		wantTrap  string
		wantAsm   string
		wantWord  string
		wantOther string
	}{
		{
			goarch: "amd64",
			asmSrc: `
#include "textflag.h"
TEXT ·rawVforkSyscall(SB),NOSPLIT|NOFRAME,$0-48
	MOVQ trap+0(FP), AX
	POPQ R12
	SYSCALL
	PUSHQ R12
	RET
TEXT ·rawSyscallNoError(SB),NOSPLIT,$0-48
	MOVQ trap+0(FP), AX
	SYSCALL
	RET
`,
			wantTrap:  "icmp eq i64 %trap, 56",
			wantAsm:   `asm sideeffect "syscall"`,
			wantWord:  "define { i64, i64 } @\"syscall.rawVforkSyscall\"(i64 %trap, i64 %a1, i64 %a2, i64 %a3) nounwind",
			wantOther: `"syscall.rawSyscallNoError"`,
		},
		{
			goarch: "arm64",
			asmSrc: `
#include "textflag.h"
TEXT ·rawVforkSyscall(SB),NOSPLIT,$0-48
	MOVD trap+0(FP), R8
	SVC
	RET
`,
			wantTrap: "icmp eq i64 %trap, 220",
			wantAsm:  `asm sideeffect "svc #0"`,
			wantWord: "define { i64, i64 } @\"syscall.rawVforkSyscall\"(i64 %trap, i64 %a1, i64 %a2, i64 %a3) nounwind",
		},
		{
			goarch: "386",
			asmSrc: `
#include "textflag.h"
TEXT ·rawVforkSyscall(SB),NOSPLIT|NOFRAME,$0-24
	MOVL trap+0(FP), AX
	INT $0x80
	RET
`,
			wantTrap: "icmp eq i32 %trap, 120",
			wantAsm:  `asm sideeffect "int $$0x80"`,
			wantWord: "define { i32, i32 } @\"syscall.rawVforkSyscall\"(i32 %trap, i32 %a1, i32 %a2, i32 %a3) nounwind",
		},
		{
			goarch: "arm",
			asmSrc: `
#include "textflag.h"
TEXT ·rawVforkSyscall(SB),NOSPLIT|NOFRAME,$0-24
	MOVW trap+0(FP), R7
	SWI $0
	RET
`,
			wantTrap: "icmp eq i32 %trap, 120",
			wantAsm:  `asm sideeffect "svc #0"`,
			wantWord: "define { i32, i32 } @\"syscall.rawVforkSyscall\"(i32 %trap, i32 %a1, i32 %a2, i32 %a3) nounwind",
		},
	}

	for _, tc := range tests {
		t.Run(tc.goarch, func(t *testing.T) {
			spec := &target.Spec{GOOS: "linux", GOARCH: tc.goarch}
			unit, err := Compile(Config{
				PkgPath: "syscall",
				Target:  spec,
				Sigs: map[string]FuncSig{
					"rawVforkSyscall": {
						Params:  []Slot{{Kind: SlotUintptr}, {Kind: SlotUintptr}, {Kind: SlotUintptr}, {Kind: SlotUintptr}},
						Results: []Slot{{Kind: SlotUintptr}, {Kind: SlotUintptr}},
					},
					"rawSyscallNoError": {
						Params:  []Slot{{Kind: SlotUintptr}, {Kind: SlotUintptr}, {Kind: SlotUintptr}, {Kind: SlotUintptr}},
						Results: []Slot{{Kind: SlotUintptr}, {Kind: SlotUintptr}},
					},
				},
			}, []SourceFile{{Name: "asm_linux_" + tc.goarch + ".s", Data: []byte(tc.asmSrc)}})
			if err != nil {
				t.Fatalf("Compile failed: %v", err)
			}
			if len(unit.Files) != 1 {
				t.Fatalf("got %d files, want 1", len(unit.Files))
			}
			ir := unit.Files[0].IR
			for _, want := range []string{tc.wantWord, tc.wantTrap, tc.wantAsm, "-16641", "435", "-4095", `call void @"syscall.runtime_AfterForkInChild"()`} {
				if !strings.Contains(ir, want) {
					t.Errorf("IR missing %q:\n%s", want, ir)
				}
			}
			if tc.wantOther != "" && !strings.Contains(ir, tc.wantOther) {
				t.Errorf("IR dropped sibling function %s:\n%s", tc.wantOther, ir)
			}
			if strings.Contains(ir, `declare `) && strings.Contains(ir, `"syscall.rawVforkSyscall"`) {
				for _, line := range strings.Split(ir, "\n") {
					if strings.HasPrefix(strings.TrimSpace(line), "declare ") && strings.Contains(line, `"syscall.rawVforkSyscall"`) {
						t.Errorf("IR must not both declare and define syscall.rawVforkSyscall:\n%s", ir)
					}
				}
			}
		})
	}
}
