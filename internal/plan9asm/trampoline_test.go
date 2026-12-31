package plan9asm_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/target"
)

func readGOROOTAsm(t *testing.T, rel string) []byte {
	t.Helper()
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	data, err := os.ReadFile(filepath.Join(goroot, "src", filepath.FromSlash(rel)))
	if err != nil {
		t.Skipf("GOROOT source %s unavailable: %v", rel, err)
	}
	return data
}

// syncAtomicAsmSigs mirrors plan9asm.ExtractSigs for the body-less
// declarations in sync/atomic/doc.go that sync/atomic/asm.s forwards to
// internal/runtime/atomic.
func syncAtomicAsmSigs() map[string]plan9asm.FuncSig {
	sizes := []struct {
		suffix string
		kind   plan9asm.SlotKind
	}{
		{"Int32", plan9asm.SlotI32}, {"Uint32", plan9asm.SlotI32},
		{"Int64", plan9asm.SlotI64}, {"Uint64", plan9asm.SlotI64},
		{"Uintptr", plan9asm.SlotUintptr},
	}
	sigs := map[string]plan9asm.FuncSig{
		"sync/atomic.LoadPointer": {
			Params:  []plan9asm.Slot{{Kind: plan9asm.SlotPtr}},
			Results: []plan9asm.Slot{{Kind: plan9asm.SlotPtr}},
		},
	}
	for _, k := range sizes {
		sigs["sync/atomic.Load"+k.suffix] = plan9asm.FuncSig{
			Params:  []plan9asm.Slot{{Kind: plan9asm.SlotPtr}},
			Results: []plan9asm.Slot{{Kind: k.kind}},
		}
		sigs["sync/atomic.Store"+k.suffix] = plan9asm.FuncSig{
			Params: []plan9asm.Slot{{Kind: plan9asm.SlotPtr}, {Kind: k.kind}},
		}
		for _, op := range []string{"Swap", "Add", "And", "Or"} {
			sigs["sync/atomic."+op+k.suffix] = plan9asm.FuncSig{
				Params:  []plan9asm.Slot{{Kind: plan9asm.SlotPtr}, {Kind: k.kind}},
				Results: []plan9asm.Slot{{Kind: k.kind}},
			}
		}
		sigs["sync/atomic.CompareAndSwap"+k.suffix] = plan9asm.FuncSig{
			Params:  []plan9asm.Slot{{Kind: plan9asm.SlotPtr}, {Kind: k.kind}, {Kind: k.kind}},
			Results: []plan9asm.Slot{{Kind: plan9asm.SlotI8}},
		}
	}
	return sigs
}

// TestArchAgnosticTrampolineSyncAtomic verifies sync/atomic/asm.s (pure
// `TEXT f; JMP internal/runtime/atomic.X` tail-jump trampolines) compiles for
// GOARCH values with no p9ir backend.
func TestArchAgnosticTrampolineSyncAtomic(t *testing.T) {
	src := readGOROOTAsm(t, "sync/atomic/asm.s")
	spec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatalf("target.Resolve(riscv32-none): %v", err)
	}
	unit, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "sync/atomic",
		Target:  spec,
		Sigs:    syncAtomicAsmSigs(),
	}, []plan9asm.SourceFile{{Name: "asm.s", Data: src}})
	if err != nil {
		t.Fatalf("Compile(sync/atomic/asm.s, riscv32): %v", err)
	}
	if len(unit.Files) != 1 {
		t.Fatalf("Compile produced %d files, want 1", len(unit.Files))
	}
	ir := unit.Files[0].IR
	for _, want := range []string{
		`target triple = "riscv32-unknown-none-elf"`,
		`define i32 @"sync/atomic.SwapInt32"(ptr %arg0, i32 %arg1) {`,
		`%r = call i32 @"internal/runtime/atomic.Xchg"(ptr %arg0, i32 %arg1)`,
		`define ptr @"sync/atomic.LoadPointer"(ptr %arg0) {`,
		`%r = call ptr @"internal/runtime/atomic.Loadp"(ptr %arg0)`,
		`define i64 @"sync/atomic.AndInt64"(ptr %arg0, i64 %arg1) {`,
		`%r = call i64 @"internal/runtime/atomic.And64"(ptr %arg0, i64 %arg1)`,
		`define i8 @"sync/atomic.CompareAndSwapInt32"(ptr %arg0, i32 %arg1, i32 %arg2) {`,
		`declare i32 @"internal/runtime/atomic.Xchg"(ptr, i32)`,
	} {
		if !strings.Contains(ir, want) {
			t.Errorf("trampoline IR missing %q\nIR:\n%s", want, ir)
		}
	}
	if len(unit.Files[0].Funcs) != 36 {
		t.Errorf("Compile produced %d Funcs, want all 36 sync/atomic/asm.s trampolines", len(unit.Files[0].Funcs))
	}
}

// TestArchAgnosticTrampolineStubFiles covers the other arch-agnostic stdlib
// assembly shapes: a single tail-jump stub (chacha8rand), RET-only no-op
// markers (boring/sig), a comment-only marker (internal/abi/stub.s) and an
// error for real architecture-specific instructions.
func TestArchAgnosticTrampolineStubFiles(t *testing.T) {
	xtensa := &target.Spec{
		GOOS:      "none",
		GOARCH:    "xtensa",
		Triple:    "xtensa",
		BuildTags: []string{"xtensa", "baremetal"},
	}
	xtensa.Finalize()

	t.Run("chacha8rand_stub", func(t *testing.T) {
		src := readGOROOTAsm(t, "internal/chacha8rand/chacha8_stub.s")
		unit, err := plan9asm.Compile(plan9asm.Config{
			PkgPath: "internal/chacha8rand",
			Target:  xtensa,
			Sigs: map[string]plan9asm.FuncSig{
				"internal/chacha8rand.block": {
					Params: []plan9asm.Slot{
						{Name: "seed", Kind: plan9asm.SlotPtr},
						{Name: "blocks", Kind: plan9asm.SlotPtr},
						{Name: "counter", Kind: plan9asm.SlotI32},
					},
				},
			},
		}, []plan9asm.SourceFile{{Name: "chacha8_stub.s", Data: src}})
		if err != nil {
			t.Fatalf("Compile(chacha8_stub.s, xtensa): %v", err)
		}
		if len(unit.Files) != 1 {
			t.Fatalf("Compile produced %d files, want 1", len(unit.Files))
		}
		ir := unit.Files[0].IR
		for _, want := range []string{
			`define void @"internal/chacha8rand.block"(ptr %arg0, ptr %arg1, i32 %arg2) {`,
			`call void @"internal/chacha8rand.block_generic"(ptr %arg0, ptr %arg1, i32 %arg2)`,
			`ret void`,
		} {
			if !strings.Contains(ir, want) {
				t.Errorf("chacha8_stub IR missing %q\nIR:\n%s", want, ir)
			}
		}
	})

	t.Run("boring_sig_noop_markers", func(t *testing.T) {
		src := readGOROOTAsm(t, "crypto/internal/boring/sig/sig_other.s")
		unit, err := plan9asm.Compile(plan9asm.Config{
			PkgPath: "crypto/internal/boring/sig",
			Target:  xtensa,
		}, []plan9asm.SourceFile{{Name: "sig_other.s", Data: src}})
		if err != nil {
			t.Fatalf("Compile(sig_other.s, xtensa): %v", err)
		}
		if len(unit.Files) != 1 {
			t.Fatalf("Compile produced %d files, want 1", len(unit.Files))
		}
		ir := unit.Files[0].IR
		for _, sym := range []string{"BoringCrypto", "FIPSOnly", "StandardCrypto"} {
			want := `define void @"crypto/internal/boring/sig.` + sym + `"() {`
			if !strings.Contains(ir, want) {
				t.Errorf("sig_other IR missing %q\nIR:\n%s", want, ir)
			}
		}
	})

	t.Run("comment_only_marker", func(t *testing.T) {
		src := readGOROOTAsm(t, "internal/abi/stub.s")
		unit, err := plan9asm.Compile(plan9asm.Config{
			PkgPath: "internal/abi",
			Target:  xtensa,
		}, []plan9asm.SourceFile{{Name: "stub.s", Data: src}})
		if err != nil {
			t.Fatalf("Compile(internal/abi/stub.s, xtensa): %v", err)
		}
		if len(unit.Files) != 0 {
			t.Fatalf("comment-only marker produced %d files, want 0", len(unit.Files))
		}
	})

	t.Run("arch_specific_instruction_rejected", func(t *testing.T) {
		src := `#include "textflag.h"
TEXT ·realWork(SB), NOSPLIT, $0
	MOVW $1, R1
	RET
`
		_, err := plan9asm.Compile(plan9asm.Config{PkgPath: "example.com/real", Target: xtensa},
			[]plan9asm.SourceFile{{Name: "real_xtensa.s", Data: []byte(src)}})
		if err == nil {
			t.Fatal("Compile accepted architecture-specific instruction for GOARCH=xtensa")
		}
		if !strings.Contains(err.Error(), `unsupported GOARCH "xtensa"`) {
			t.Errorf("error = %v, want unsupported GOARCH diagnostic", err)
		}
	})
}
