package goir

import (
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// FuncBodyHash returns a deterministic SHA-256 digest of f's canonical GoIR
// signature and body, shared by L2 RawSummary.InlineBodyHash, Stage 3
// ProgramFacts.ComputeSliceHash, and Stage 4 cross-package inline verification.
func FuncBodyHash(f Func) [32]byte {
	return sha256.Sum256([]byte(f.String()))
}

// String formats f in cmd/compile/internal/ssa textual dump style (used by
// tests, diagnostics, and LLGOSSAFUNC phase dumps).
func (f Func) String() string {
	if !f.Valid() {
		return "<invalid func>"
	}
	var sb strings.Builder
	sig := f.Sig()
	fmt.Fprintf(&sb, "func %s(", f.Sym())
	for i := range sig.NumParams() {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(sig.Param(i).String())
	}
	sb.WriteString(")")
	switch sig.NumResults() {
	case 0:
	case 1:
		fmt.Fprintf(&sb, " %s", sig.Result(0))
	default:
		sb.WriteString(" (")
		for i := range sig.NumResults() {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(sig.Result(i).String())
		}
		sb.WriteString(")")
	}
	if f.IsDecl() {
		sb.WriteString(" // decl\n")
		return sb.String()
	}
	sb.WriteString("\n")
	for bi := range f.NumBlocks() {
		b := f.Block(ssa.BlockID(bi))
		fmt.Fprintf(&sb, "  %s:", b)
		if b.NumPreds() > 0 {
			sb.WriteString(" <-")
			for i := range b.NumPreds() {
				fmt.Fprintf(&sb, " %s", b.Pred(i))
			}
		}
		sb.WriteString("\n")
		for i := range b.NumValues() {
			fmt.Fprintf(&sb, "    %s\n", f.Value(b.ValueID(i)).LongString())
		}
		fmt.Fprintf(&sb, "    %s\n", b.LongString())
	}
	return sb.String()
}

// String formats all functions in p in deterministic insertion order.
func (p *Package) String() string {
	if p == nil {
		return "<nil package>"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "package %s\n", p.pkgPath)
	for i := range p.NumFuncs() {
		sb.WriteString(p.FuncAt(i).String())
	}
	return sb.String()
}
