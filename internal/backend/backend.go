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

// PCLNMode selects how runtime PC-to-line metadata is produced during object
// compilation.
type PCLNMode uint8

const (
	PCLNEmbedded PCLNMode = iota
	PCLNExternal
	PCLNNone
)

// ActionConfig recreates a driver's native backend for a compiler action.
// The child still checks the backend ID and fingerprint after opening it.
type ActionConfig struct {
	ClangPath string
	ExtraArgs []string
	TempDir   string
	CacheDir  string
	// Replay selects textual IR emission without toolchain discovery.
	Replay *IRReplayConfig
}

// IRReplayConfig preserves the toolchain inputs to the backend fingerprint.
// A recording cannot select an executable, scratch directory or build cache.
type IRReplayConfig struct {
	ClangVersion string
	ExtraArgs    []string
}

// IRReplayConfigurer supplies the resolved identity needed for IR replay.
type IRReplayConfigurer interface {
	IRReplayConfig() IRReplayConfig
}

// ActionConfigurer is implemented by backends with per-instance settings
// that must be preserved across the compiler process boundary.
type ActionConfigurer interface {
	ActionConfig() ActionConfig
}

// Options configures compilation of one lir.CGU.
type Options struct {
	Target            *target.Spec
	OptLevel          OptLevel
	EmitBitcode       bool // true for ThinLTO / FullLTO / C/C++/Go LTO
	LTOThin           bool // emit ThinLTO bitcode with module summary (-flto=thin) when EmitBitcode is true
	EmitObject        bool
	EmitIR            bool // for `llgo ir`
	DebugInfo         bool
	PCLNMode          PCLNMode
	Race              bool   // LLVM ThreadSanitizer instrumentation
	ASan              bool   // LLVM AddressSanitizer instrumentation
	MSan              bool   // LLVM MemorySanitizer instrumentation
	LLVMPGO           string // -llvmpgo: "off" | "generate" | indexed .profdata path
	FloatToUint32Sat  bool   // Saturating float->uint conversion (-gcflags -d=converthash=qy)
	DisableShrinkWrap bool   // Disable LLVM shrink-wrapping (Darwin SetPanicOnFault compact-unwind honesty)
	AsyncUnwind       bool   // Emit uwtable(async) on all defined functions (SetPanicOnFault)
}

// CompileOutput holds emitted machine code / bitcode / textual IR for one CGU.
type CompileOutput struct {
	Object  []byte
	Bitcode []byte
	IR      string
	PCLN    []byte // Encoded per-CGU PCLN unit when Options.PCLNMode == PCLNExternal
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

// IRCompiler is an optional interface implemented by LLVM backends capable of
// compiling pre-generated textual LLVM IR (such as Stage 7 Plan 9 assembly
// translated via github.com/xgo-dev/p9ir) directly to object code or bitcode.
type IRCompiler interface {
	CompileIR(irText string, opts Options) (*CompileOutput, error)
}

// ClangLocator is an optional interface implemented by backends that invoke an
// external clang executable and can report its resolved path for anchoring
// companion linker and LLVM toolchain discovery.
type ClangLocator interface {
	ClangPath() string
}
