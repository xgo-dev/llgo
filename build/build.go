// Package build provides the programmatic, zero-LLVM-transitive-dependency
// build and test driver API for cmd/llgo and external ecosystem consumers (xgo, CI, IDEs).
//
// Zero-LLVM Decoupling Contract:
//   - Public `build` NEVER imports LLVM or CGo packages.
//   - Callers supply execution via Config.Driver:
//     1. In-process compiler driver (wired explicitly by cmd/llgo or embedders
//     linking an LLVM backend), OR
//     2. Out-of-process CLI driver via ExecDriver(llgoBin) for pure-Go embedders
//     on machines/builds without LLVM headers or CGo.
//   - If Config.Driver is nil, Session.Build/Test returns ErrNoDriver.
package build

import (
	"context"
	"errors"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// ErrNoDriver is returned when Session.Build or Session.Test is invoked without
// an explicit in-process or out-of-process Driver configured on Config.Driver.
var ErrNoDriver = errors.New("build: no compiler driver configured (set Config.Driver or use ExecDriver)")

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

// Driver executes compilation, linking, and test runs on behalf of Session.
// Separating Driver from public build keeps LLVM/CGo strictly out of build's
// transitive dependency graph.
type Driver interface {
	Build(ctx context.Context, cfg Config, patterns ...string) (*Result, error)
	Test(ctx context.Context, cfg Config, patterns ...string) ([]*TestResult, error)
	Close() error
}

// ExecDriver returns a pure-Go Driver that invokes an external `llgo` binary
// (ideal for pure-Go embedders that want zero CGo/LLVM build dependencies).
// See exec.go for the implementation.

// Config configures a programmatic build or test session.
type Config struct {
	Dir        string
	OutputPath string
	Target     *target.Spec
	Toolchain  *toolchain.Set
	Driver     Driver // Explicit in-process driver or ExecDriver(llgoBin)
	Mode       BuildMode
	OptLevel   OptLevel
	LTO        string // off | thin | full
	CoroMode   string // stackless | stackful | pthread
	GCProfile  string // precise | linear | tiny | nogc | bdwgc | arena
	BuildTags  []string
	LDFlags    []string          // Linker flags (e.g. "-X example.com/pkg.Version=1.0")
	CacheDir   string            // Optional on-disk artifact cache directory
	Overlay    map[string][]byte // Virtual in-memory source files
	DebugInfo  bool
	Race       bool
	ASan       bool
	Cover      bool
	PGOProfile string // Go pprof CPU profile (-pgo=auto|off|<path>, Stage 4 inlining)
	LLVMPGO    string // LLVM IR PGO (-llvmpgo=off|generate|<indexed.profdata>, Stage 7)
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
	return &Session{cfg: cfg}, nil
}

func (s *Session) Build(ctx context.Context, patterns ...string) (*Result, error) {
	if s.cfg.Driver == nil {
		return nil, ErrNoDriver
	}
	return s.cfg.Driver.Build(ctx, s.cfg, patterns...)
}

func (s *Session) Test(ctx context.Context, patterns ...string) ([]*TestResult, error) {
	if s.cfg.Driver == nil {
		return nil, ErrNoDriver
	}
	return s.cfg.Driver.Test(ctx, s.cfg, patterns...)
}

func (s *Session) Close() error {
	if s.cfg.Driver != nil {
		return s.cfg.Driver.Close()
	}
	return nil
}
