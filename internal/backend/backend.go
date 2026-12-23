// Package backend defines the strict Stage 7 code-generation isolation contract.
// Concrete backend implementations (such as internal/backend/llvm) import ONLY
// internal/lir and target, with zero visibility into frontend, goir, opt, coro, or lower.
package backend

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

type OptLevel uint8

const (
	OptO0 OptLevel = iota
	OptO1
	OptO2
	OptO3
	OptOs
	OptOz
)

// Options configures compilation of one lir.CGU.
type Options struct {
	Target           *target.Spec
	OptLevel         OptLevel
	EmitBitcode      bool // true for ThinLTO / FullLTO / C/C++/Go LTO
	EmitObject       bool
	EmitIR           bool // for `llgo ir`
	DebugInfo        bool
	Race             bool                // LLVM ThreadSanitizer instrumentation
	ASan             bool                // LLVM AddressSanitizer instrumentation
	PGOProfile       string              // Path to indexed .profdata (PGO: auto/off/<path>)
	PGOGenDir        string              // Directory for .profraw profile generation
	FloatToUint32Sat bool                // Saturating float->uint conversion (-gcflags -d=converthash=qy)
	WPDMap           map[string][]string // Closed-world 1-2 target guarded WPD hints
}

// CompileOutput holds emitted machine code / bitcode / textual IR for one CGU.
type CompileOutput struct {
	Object  []byte
	Bitcode []byte
	IR      string
}

// Backend translates a verified lir.CGU into object code or LTO bitcode.
type Backend interface {
	// ID names the adapter. Fingerprint identifies its implementation, wire
	// format and ABI version; both are stable across equivalent sessions.
	ID() string
	Fingerprint() [32]byte
	CompileCGU(cgu *lir.CGU, opts Options) (*CompileOutput, error)
	Close() error
}
