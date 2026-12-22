// Package build provides the programmatic, zero-LLVM-transitive-dependency
// build and test driver API for cmd/llgo and external ecosystem consumers (xgo, CI, IDEs).
package build

import (
	"context"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// BuildMode selects the output artifact format.
type BuildMode uint8

const (
	ModeExe BuildMode = iota
	ModeCArchive
	ModeCShared
	ModePlugin
)

// OptLevel mirrors standard LLVM optimization tiers.
type OptLevel uint8

const (
	OptO0 OptLevel = iota
	OptO1
	OptO2
	OptO3
	OptOs
	OptOz
)

// Config configures a programmatic build or test session.
type Config struct {
	Dir        string
	OutputPath string
	Target     *target.Spec
	Toolchain  *toolchain.Set
	Mode       BuildMode
	OptLevel   OptLevel
	LTO        string // off | thin | full
	CoroMode   string // stackless | stackful | pthread
	GCProfile  string // precise | linear | tiny | nogc | bdwgc | arena
	BuildTags  []string
	Overlay    map[string][]byte // Virtual in-memory source files
	DebugInfo  bool
	Race       bool
	ASan       bool
	Cover      bool
	PGOProfile string
	DebugTrace string // Optional Chrome/Perfetto JSON build trace path
	Jobs       int
}

// SizeItem reports section/module/package byte size in a SizeReport.
type SizeItem struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	Size uint64 `json:"size"`
}

// SizeReport describes binary section and package footprint breakdown.
type SizeReport struct {
	Path   string     `json:"path"`
	Format string     `json:"binary_format"`
	Code   uint64     `json:"code"`
	ROData uint64     `json:"rodata"`
	Data   uint64     `json:"data"`
	BSS    uint64     `json:"bss"`
	Total  uint64     `json:"total"`
	Items  []SizeItem `json:"sections,omitempty"`
}

// Result summarizes a completed Build invocation.
type Result struct {
	OutputPath  string
	Size        *SizeReport
	Diagnostics []diag.Diagnostic
}

// TestResult summarizes a completed Test invocation for one package.
type TestResult struct {
	PkgPath     string
	Passed      bool
	Output      []byte
	Diagnostics []diag.Diagnostic
}

// Session manages warm caches and priority DAG execution across builds/tests.
type Session struct {
	cfg Config
}

func NewSession(cfg Config) (*Session, error) {
	panic("not implemented")
}

func (s *Session) Build(ctx context.Context, patterns ...string) (*Result, error) {
	panic("not implemented")
}

func (s *Session) Test(ctx context.Context, patterns ...string) ([]*TestResult, error) {
	panic("not implemented")
}

func (s *Session) Close() error { return nil }
