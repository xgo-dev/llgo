package plan9asm_test

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/plan9asm"
)

func TestExtractSymRefs(t *testing.T) {
	if got := plan9asm.ExtractSymRefs("example.com/p", nil, nil); got != nil {
		t.Fatalf("nil sources = %v, want nil", got)
	}

	const midDot = "\u00b7"
	const divSlash = "\u2215"

	src := "#include \"textflag.h\"\n" +
		"#define CALL_MACRO CALL " + midDot + "MacroTarget(SB)\n" +
		"/* block comment mentioning " + midDot + "IgnoredBlock(SB)\n" +
		"   still inside comment " + midDot + "IgnoredBlock2(SB) */\n" +
		"// line comment mentioning " + midDot + "IgnoredLine(SB)\n" +
		"DATA " + midDot + "tbl+0(SB)/8, $" + midDot + "DataTarget(SB)\n" +
		"GLOBL " + midDot + "tbl(SB), (RODATA|NOPTR), $8\n" +
		"TEXT " + midDot + "Loaduintptr(SB), NOSPLIT, $0-16\n" +
		"\tFUNCDATA $0, gclocals" + midDot + "ignored(SB)\n" +
		"\tPCDATA $1, $0\n" +
		"\tJMP " + midDot + "Load64(SB)\n" +
		"TEXT " + midDot + "Loadint32(SB), NOSPLIT, $0-12; JMP " + midDot + "Load(SB)\n" +
		"TEXT " + midDot + "Cas(SB), NOSPLIT, $0-17\n" +
		"\tMOVQ internal" + divSlash + "cpu" + midDot + "X86+const_off(SB), AX\n" +
		"\tCALL localHelper<>(SB)\n" +
		"\tRET\n" +
		"TEXT localHelper<>(SB), NOSPLIT, $0-0\n" +
		"loop: JMP " + midDot + "Cas(SB)\n" +
		"TEXT \"\".Trampoline(SB), NOSPLIT, $0-0\n" +
		"\tJMP libc_alias(SB)\n" +
		"\tCALL \"\".QuotedTarget(SB)\n"

	got := plan9asm.ExtractSymRefs(
		"internal/runtime/atomic",
		[]plan9asm.SourceFile{{Name: "atomic_amd64.s", Data: []byte(src)}},
		map[string]string{"libc_alias": "real_libc_sym"},
	)

	want := []string{
		"internal/cpu.X86",
		"internal/runtime/atomic.DataTarget",
		"internal/runtime/atomic.Load",
		"internal/runtime/atomic.Load64",
		"internal/runtime/atomic.MacroTarget",
		"internal/runtime/atomic.QuotedTarget",
		"real_libc_sym",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ExtractSymRefs:\n got: %v\nwant: %v", got, want)
	}
}
