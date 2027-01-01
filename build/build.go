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
	"io"
	"time"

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

// TestOptions configures test compilation and execution for Session.Test / Driver.Test.
type TestOptions struct {
	CompileOnly       bool                                // -c: compile test binary without running
	JSON              bool                                // -json: stream Go test JSON events
	Exec              string                              // -exec: wrapper command invoked as <xprog> <binary> [args...]
	Verbose           bool                                // -v: forward -test.v and stream test output
	Run               string                              // -run: forward -test.run=<re>
	Skip              string                              // -skip: forward -test.skip=<re>
	Bench             string                              // -bench: forward -test.bench=<re>
	BenchTime         string                              // -benchtime: forward -test.benchtime=<d>
	BenchMem          bool                                // -benchmem: forward -test.benchmem
	Count             int                                 // -count: forward -test.count=<n> when HasCount or Count > 0
	HasCount          bool                                // True when -count was explicitly set (including -count=0)
	CPU               string                              // -cpu: forward -test.cpu=<list> (comma-separated GOMAXPROCS values)
	Short             bool                                // -short: forward -test.short
	Timeout           string                              // -timeout: forward -test.timeout=<d>
	Parallel          int                                 // -parallel: forward -test.parallel=<n> when > 0
	FailFast          bool                                // -failfast: forward -test.failfast
	List              string                              // -list: forward -test.list=<re>
	FullPath          bool                                // -fullpath: forward -test.fullpath
	Shuffle           string                              // -shuffle: forward -test.shuffle=<off|on|N>
	OutputDir         string                              // -outputdir: forward -test.outputdir=<dir>
	CPUProfile        string                              // -cpuprofile: forward -test.cpuprofile=<file>
	MemProfile        string                              // -memprofile: forward -test.memprofile=<file>
	MemProfileRate    int                                 // -memprofilerate: forward -test.memprofilerate=<n> when HasMemProfileRate or > 0
	HasMemProfileRate bool                                // True when -memprofilerate was explicitly set
	BlockProfile      string                              // -blockprofile: forward -test.blockprofile=<file>
	MutexProfile      string                              // -mutexprofile: forward -test.mutexprofile=<file>
	Trace             string                              // -trace: forward -test.trace=<file> (Go runtime execution trace)
	CoverProfile      string                              // -coverprofile: write merged coverage profile to file
	Args              []string                            // -args: trailing arguments forwarded to the test binary
	Stdout            io.Writer                           // Optional output writer for streaming logs and Go-style ok/FAIL/? lines
	Stderr            io.Writer                           // Optional error writer for streaming stderr
	OnCompiled        func(pkgPath, binPath string) error // Optional post-link callback invoked before executing or cleaning up a test binary
}

// Config configures a programmatic build or test session.
type Config struct {
	Dir                  string
	OutputPath           string
	Target               *target.Spec
	Toolchain            *toolchain.Set
	Driver               Driver // Explicit in-process driver or ExecDriver(llgoBin)
	Mode                 BuildMode
	CRTMode              CRTMode // auto | system | none | host-owned
	WindowsCRT           string  // "" / auto | static (/MT) | dynamic (/MD)
	OptLevel             OptLevel
	OptLevelAutoPGO      bool   // Promote default OptOs to OptO2 when -pgo=auto resolves a profile
	LTO                  string // off | thin | full
	CoroMode             string // stackless | none (stackful, pthread not yet implemented)
	GCProfile            string // precise | linear | tiny | nogc (bdwgc, arena not yet implemented)
	BuildTags            []string
	GCFlags              []string          // Per-package Go compiler flags (e.g. "-d=converthash=qy", "all=-d=converthash=qy")
	CmdLinePkgs          []string          // Explicit command-line target packages for unscoped -gcflags (e.g. packages under test)
	LDFlags              []string          // Linker flags (e.g. "-X example.com/pkg.Version=1.0")
	PCLNMode             PCLNMode          // PCLN metadata mode: embedded (default) | external | none
	PCLNLoad             PCLNLoadPolicy    // Wasm external PCLN loading policy: lazy (default) | required | background | none
	CacheDir             string            // Optional on-disk artifact cache directory
	ForceRebuild         bool              // -a: force rebuild bypassing cache reads while still writing fresh entries
	ModMode              string            // -mod: "" | "readonly" | "vendor" | "mod"
	ModFile              string            // -modfile: alternate go.mod file path
	ModCacheRW           bool              // -modcacherw: leave newly-created module cache directories writable
	OverlayFile          string            // -overlay: JSON file mapping source path replacements
	Overlay              map[string][]byte // Virtual in-memory source files
	GoVersion            string            // Explicit frontend Go language version override (e.g. from -gcflags=-lang=go1.XX)
	SaturatingFloatToInt bool              // Enable saturating float-to-int lowering (e.g. from -gcflags=-d=converthash=qy)
	CompressDWARF        bool              // Parsed -ldflags -compressdwarf preference (when CompressDWARFSet is true)
	CompressDWARFSet     bool              // True when -compressdwarf was explicitly set
	DebugArtifact        DebugArtifactMode // DWARF packaging mode: default | embedded | external | host | none
	TrimPath             bool              // Strip local filesystem path prefixes (like go build -trimpath)
	DebugInfo            bool
	Race                 bool
	ASan                 bool
	MSan                 bool
	Cover                bool
	CoverMode            string   // Coverage counter mode: "" (default set, atomic with -race) | set | count | atomic
	CoverPkg             []string // Package patterns to instrument for coverage (-coverpkg)
	PGOProfile           string   // Go pprof CPU profile (-pgo=auto|off|<path>, inlining)
	LLVMPGO              string   // LLVM IR PGO (-llvmpgo=off|generate|<indexed.profdata>)
	PthreadStackSize     int64    // Custom worker thread / Wasm stack size in bytes (0 uses platform default)
	ForceEspClang        bool     // Force using Espressif Clang toolchain (-force-esp-clang)
	VerifyIR             bool     // Enable internal compiler IR verification passes (-verify)
	DebugTrace           string   // Optional Chrome/Perfetto JSON build trace path
	Jobs                 int
	Test                 TestOptions // Test flags and streaming outputs for Session.Test / Driver.Test
}

// SanitizerEnabled reports whether any runtime sanitizer (-asan, -race, or
// -msan) is enabled in c.
func (c Config) SanitizerEnabled() bool {
	return c.ASan || c.Race || c.MSan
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
	NoTestFiles bool          // True when the package has no *_test.go files
	Compiled    string        // Compiled test binary path when kept (-c or -o)
	Duration    time.Duration // Wall-clock test execution duration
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
