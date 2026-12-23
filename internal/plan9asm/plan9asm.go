// Package plan9asm compiles unmodified Go Plan 9 assembly (.s) files into
// verified backend-agnostic lir.CGU units for Stage 7 code generation.
//
// Pipeline:
//  1. Preprocessor & Parser (parse.go): handles #include (resolving names
//     strictly against Config.Headers rather than the host filesystem, with
//     built-in textflag.h and funcdata.h definitions plus an empty go_asm.h
//     placeholder that callers override via Config.Headers["go_asm.h"] when
//     .s files reference compiler-generated struct offsets or constants),
//     #define object-like and function-like macros (with depth and expansion
//     budgets), #ifdef/#ifndef/#if/#elif/#else/#endif, comments, line
//     continuations, TEXT/DATA/GLOBL directives, labels, and addressing modes.
//  2. Lowering (lower.go, amd64.go, arm64.go): canonicalizes Go middle-dot
//     symbols, emits DATA/GLOBL tables as lir.Global records with relocations,
//     lowers trivial branch-free routines directly to pure physical LIR SSA, and
//     lowers full amd64/arm64 routines to LLVM-MC/gas OpInlineAsm with explicit
//     FP/SB bindings, scoped local labels, and conservative register clobbers.
//  3. Verification: every emitted *lir.CGU passes cgu.Verify() and
//     cgu.VerifyAggregateLimit(64) before returning.
//
// InlineAsm encoding in lir.Value:
//   - AuxSym stores "<asmTemplate>\x00<llvmConstraints>" (parsed via SplitInlineAsm).
//   - AuxInt stores an InlineAsmFlags bitmask.
//   - Templates follow LLVM IR inline asm conventions: $0, $1, ... refer to bound
//     output/input operands, $$ emits a literal '$' for AT&T immediates, AT&T
//     registers use single '%' (%rax, %xmm0), and AArch64 uses standard UAL syntax.
package plan9asm

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/target"
)

// Flag represents Go Plan 9 textflag.h symbol and function attribute bits.
type Flag uint32

const (
	FlagNoProf        Flag = 1
	FlagDupOK         Flag = 2
	FlagNoSplit       Flag = 4
	FlagROData        Flag = 8
	FlagNoPtr         Flag = 16
	FlagWrapper       Flag = 32
	FlagNeedCtxt      Flag = 64
	FlagTLSBSS        Flag = 256
	FlagNoFrame       Flag = 512
	FlagReflectMethod Flag = 1024
	FlagTopFrame      Flag = 2048
	FlagABIWrapper    Flag = 4096
)

// InlineAsmFlags are stored in lir.Value.AuxInt for lir.OpInlineAsm instructions.
const (
	InlineAsmSideEffects  int64 = 1 << 0
	InlineAsmAlignStack   int64 = 1 << 1
	InlineAsmIntelDialect int64 = 1 << 2
)

// ABI identifies the calling convention suffix on a Plan 9 TEXT symbol.
type ABI uint8

const (
	ABIDefault ABI = iota
	ABI0
	ABIInternal
)

func (a ABI) String() string {
	switch a {
	case ABI0:
		return "ABI0"
	case ABIInternal:
		return "ABIInternal"
	default:
		return "default"
	}
}

// SlotKind identifies the physical scalar or pointer kind of a Go ABI slot.
type SlotKind uint8

const (
	SlotI8 SlotKind = iota + 1
	SlotI16
	SlotI32
	SlotI64
	SlotF32
	SlotF64
	SlotPtr
	SlotUintptr
)

// Size returns the byte width of k on a target with pointer width ptrSize.
func (k SlotKind) Size(ptrSize int64) int64 {
	switch k {
	case SlotI8:
		return 1
	case SlotI16:
		return 2
	case SlotI32, SlotF32:
		return 4
	case SlotI64, SlotF64:
		return 8
	default:
		return ptrSize
	}
}

// Slot describes one flattened scalar or pointer parameter/result slot in a Go
// function signature (aggregates like slices/strings are flattened into consecutive slots).
type Slot struct {
	Name      string
	Kind      SlotKind
	Offset    int64 // Explicit FP byte offset when HasOffset is true or Offset > 0
	HasOffset bool
}

// FuncSig supplies optional Go signature metadata for a Plan 9 TEXT symbol.
type FuncSig struct {
	Params  []Slot
	Results []Slot
	ABI     ABI
}

// SourceFile represents one named Plan 9 assembly source unit in memory.
type SourceFile struct {
	Name string
	Data []byte
}

// Config configures preprocessing, parsing, and LIR lowering.
type Config struct {
	PkgPath string
	Target  *target.Spec
	ID      string
	Defines map[string]string
	Headers map[string]string
	Sigs    map[string]FuncSig
}

// Error bundles structured diagnostics produced by Parse or Compile.
type Error struct {
	Diagnostics []diag.Diagnostic
}

func (e *Error) Error() string {
	if e == nil || len(e.Diagnostics) == 0 {
		return "plan9asm: unknown error"
	}
	var b strings.Builder
	for i, d := range e.Diagnostics {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(d.Error())
	}
	return b.String()
}

// Unit is the parsed representation of one or more Plan 9 assembly files.
type Unit struct {
	Files  []string
	Funcs  []*TextFunc
	Data   []DataStmt
	Globls []GloblStmt
}

// TextFunc represents a parsed Plan 9 TEXT function definition.
type TextFunc struct {
	FileIdx   int
	Span      diag.Span
	RawSym    string
	Sym       string
	ABI       ABI
	FileLocal bool
	Flags     Flag
	FrameSize int64
	ArgSize   int64 // -1 when omitted in TEXT header
	Stmts     []Stmt
}

// DataKind classifies the value payload of a Plan 9 DATA directive.
type DataKind uint8

const (
	DataInt DataKind = iota + 1
	DataFloat
	DataString
	DataSymAddr
)

// DataStmt represents a parsed `DATA sym+off(SB)/width, value` directive.
type DataStmt struct {
	FileIdx   int
	Span      diag.Span
	RawSym    string
	Sym       string
	FileLocal bool
	Offset    int64
	Width     int64
	Kind      DataKind
	IntVal    uint64
	FloatVal  float64
	StrVal    string
	TargetRaw string
	TargetSym string
	TargetOff int64
	TargetLoc bool
}

// GloblStmt represents a parsed `GLOBL sym(SB), flags, $size` directive.
type GloblStmt struct {
	FileIdx   int
	Span      diag.Span
	RawSym    string
	Sym       string
	FileLocal bool
	Flags     Flag
	Size      int64
}

// StmtKind distinguishes labels from instructions inside a TextFunc.
type StmtKind uint8

const (
	StmtLabel StmtKind = iota + 1
	StmtInstr
)

// Stmt is a single label or instruction inside a TextFunc.
type Stmt struct {
	Kind  StmtKind
	Span  diag.Span
	Label string
	Instr Instr
}

// Instr is a parsed Plan 9 assembly instruction.
type Instr struct {
	Op       string
	Operands []Operand
}

// OperandKind classifies a parsed Plan 9 instruction operand.
type OperandKind uint8

const (
	OpInvalid OperandKind = iota
	OpReg
	OpImm
	OpFloatImm
	OpSymAddr
	OpMem
	OpLabel
	OpRegList
	OpRegPair
	OpShift
)

// MemBase identifies Plan 9 pseudo-registers in memory operands.
type MemBase uint8

const (
	MemReg MemBase = iota
	MemSB
	MemFP
	MemSP
	MemPC
)

// Operand represents one parsed Plan 9 instruction operand.
type Operand struct {
	Kind     OperandKind
	Raw      string
	Reg      string
	Imm      int64
	UImm     uint64
	FloatImm float64
	Sym      string
	Offset   int64
	MemBase  MemBase
	BaseReg  string
	IndexReg string
	Scale    int64
	RegList  []string
	ShiftOp  string
	ShiftAmt int64
	ShiftReg string
}

// SplitInlineAsm splits a lir.OpInlineAsm Value.AuxSym into its assembly
// template string and LLVM constraint string.
func SplitInlineAsm(auxSym string) (asm, constraints string) {
	asm, constraints, _ = strings.Cut(auxSym, "\x00")
	return asm, constraints
}

func joinInlineAsm(asm, constraints string) string {
	return asm + "\x00" + constraints
}

// CanonicalSym resolves a raw Plan 9 symbol name (Unicode middle dot U+00B7,
// division slash U+2215, file-local <> suffix, and <ABI0>/<ABIInternal> suffixes)
// into a canonical Go/LIR symbol name.
func CanonicalSym(pkgPath, rawSym string) (sym string, abi ABI, fileLocal bool) {
	s := strings.TrimSpace(rawSym)
	switch {
	case strings.HasSuffix(s, "<ABIInternal>"):
		abi, s = ABIInternal, strings.TrimSuffix(s, "<ABIInternal>")
	case strings.HasSuffix(s, "<ABI0>"):
		abi, s = ABI0, strings.TrimSuffix(s, "<ABI0>")
	}
	if strings.HasSuffix(s, "<>") {
		fileLocal, s = true, strings.TrimSuffix(s, "<>")
	}
	s = strings.ReplaceAll(s, "\u2215", "/")

	const midDot = "\u00b7"
	switch {
	case strings.HasPrefix(s, midDot):
		name := strings.TrimPrefix(s, midDot)
		if pkgPath != "" {
			sym = pkgPath + "." + name
		} else {
			sym = name
		}
	case strings.Contains(s, midDot):
		sym = strings.ReplaceAll(s, midDot, ".")
	case fileLocal && pkgPath != "":
		sym = pkgPath + "." + s
	default:
		sym = s
	}
	return sym, abi, fileLocal
}

func newDiagError(bag *diag.Bag) error {
	if bag == nil || !bag.HasErrors() {
		return nil
	}
	all := bag.All()
	cp := make([]diag.Diagnostic, len(all))
	copy(cp, all)
	return &Error{Diagnostics: cp}
}

func addErr(bag *diag.Bag, code string, span diag.Span, format string, args ...any) {
	bag.Add(diag.Diagnostic{
		Code:     code,
		Severity: diag.SeverityError,
		Span:     span,
		Message:  fmt.Sprintf(format, args...),
	})
}
