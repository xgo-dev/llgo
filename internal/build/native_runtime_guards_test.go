package build

import (
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/env"
	"github.com/xgo-dev/llgo/internal/lto"
	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llgo/internal/packages"
	"github.com/xgo-dev/llgo/internal/pclnmap"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
	"golang.org/x/tools/go/ssa"
)

func buildNativeGuardFixture(t *testing.T, sources map[string]string, order []string) (*ssa.Program, map[string]*packages.Package) {
	t.Helper()
	prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions|ssa.GlobalDebug)
	importer := codecInitTestImporter{}
	pkgs := make(map[string]*packages.Package, len(order))
	for _, path := range order {
		pkg := checkFormatTestPackage(t, prog.Fset, path, sources[path], types.Config{
			Importer:                 importer,
			DisableUnusedImportCheck: true,
		})
		pkg.ID = path
		pkg.PkgPath = path
		importer[path] = pkg.Types
		pkgs[path] = pkg
		prog.CreatePackage(pkg.Types, pkg.Syntax, pkg.TypesInfo, true)
	}
	prog.Build()
	return prog, pkgs
}

func makeNativeGuardContext(t *testing.T, prog *ssa.Program, pkgs map[string]*packages.Package,
	mainPkg *packages.Package, buildMode BuildMode, linknames map[string]string) (*context, func()) {
	t.Helper()
	backend := llssa.NewProgram(&llssa.Target{GOOS: "darwin", GOARCH: "arm64"})
	for src, dst := range linknames {
		backend.SetLinkname(src, dst)
	}
	pkgByID := make(map[string]*aPackage, len(pkgs))
	for id, p := range pkgs {
		pkgByID[id] = &aPackage{Package: p}
	}
	ctx := &context{
		prog:                backend,
		progSSA:             prog,
		initial:             []*packages.Package{mainPkg},
		pkgByID:             pkgByID,
		nativeClosedProgram: buildMode == BuildModeExe,
		buildConf: &Config{
			Goos:      "darwin",
			Goarch:    "arm64",
			BuildMode: buildMode,
			Verbose:   true,
		},
	}
	return ctx, func() { backend.Dispose() }
}

func TestConfigureNativeSingleGoroutine(t *testing.T) {
	const (
		rtInternalPath = llssa.PkgRuntime
		threadPath     = env.LLGoRuntimePkg + "/internal/thread"
	)
	baseSources := map[string]string{
		rtInternalPath: `package runtime
var llgoRuntimeMultiThread bool
func Go() {}
`,
		threadPath: `package thread
type Key struct{}
func (k *Key) Create() {}
func Create() {}
`,
		"runtime": `package runtime
var llgoNativeMultiGoroutine bool
func SetFinalizer() {}
func AddCleanup() {}
func newTimer() { go func() {}() }
`,
		"os": `package os
var llgoStdoutMultiThread bool
func WriteStdout() { _ = llgoStdoutMultiThread }
`,
		"os/signal": `package signal
func init() {}
func Notify() {}
`,
		"time": `package time
func newTimer()
func NewTimer() { newTimer() }
`,
	}
	order := []string{rtInternalPath, threadPath, "runtime", "os", "os/signal", "time", "main"}

	for _, tc := range []struct {
		name           string
		body           string
		assembly       []string
		symbolRoot     string
		buildMode      BuildMode
		linknames      map[string]string
		wantRT         bool
		wantRTInternal bool
		wantOS         bool
	}{
		{
			name:           "closed single goroutine",
			body:           `os.WriteStdout(); var k thread.Key; k.Create()`,
			buildMode:      BuildModeExe,
			linknames:      map[string]string{"runtime.newTimer": "time.newTimer"},
			wantRT:         true,
			wantRTInternal: true,
			wantOS:         true,
		},
		{
			name:      "go statement",
			body:      `os.WriteStdout(); go func() {}()`,
			buildMode: BuildModeExe,
		},
		{
			name:      "finalizer",
			body:      `runtime.SetFinalizer()`,
			buildMode: BuildModeExe,
		},
		{
			name:      "cleanup",
			body:      `runtime.AddCleanup()`,
			buildMode: BuildModeExe,
		},
		{
			name:      "signal notify",
			body:      `signal.Notify()`,
			buildMode: BuildModeExe,
		},
		{
			name:      "thread create",
			body:      `thread.Create()`,
			buildMode: BuildModeExe,
		},
		{
			name:      "reached linkname timer provider",
			body:      `time.NewTimer()`,
			buildMode: BuildModeExe,
			linknames: map[string]string{"runtime.newTimer": "time.newTimer"},
		},
		{
			name:      "assembly pthread_create",
			body:      `os.WriteStdout()`,
			assembly:  []string{"pthread_create"},
			buildMode: BuildModeExe,
		},
		{
			name:       "symbol root on guard",
			body:       `os.WriteStdout()`,
			symbolRoot: nativeMultiGoroutineGuard,
			buildMode:  BuildModeExe,
		},
		{
			name:           "c-shared keeps runtime multithread guard",
			body:           `os.WriteStdout()`,
			buildMode:      BuildModeCShared,
			wantRT:         true,
			wantRTInternal: false,
			wantOS:         true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sources := make(map[string]string, len(baseSources)+1)
			for k, v := range baseSources {
				sources[k] = v
			}
			sources["main"] = `package main
import (
	"os"
	"os/signal"
	"runtime"
	"time"
	"` + threadPath + `"
)
func main() { ` + tc.body + ` }
`
			prog, pkgs := buildNativeGuardFixture(t, sources, order)
			ctx, cleanup := makeNativeGuardContext(t, prog, pkgs, pkgs["main"], tc.buildMode, tc.linknames)
			defer cleanup()
			roots, res := nativeReachabilityFixpoint(ctx, "", tc.assembly, nil)
			if res == nil {
				t.Fatal("reachability returned nil")
			}
			configureNativeSingleGoroutine(ctx, roots, res, tc.assembly, func(name string) bool {
				return name == tc.symbolRoot
			})
			if got := slices.Contains(ctx.initializerGuardsOff, nativeMultiGoroutineGuard); got != tc.wantRT {
				t.Fatalf("runtime guard off = %v, want %v", got, tc.wantRT)
			}
			if got := slices.Contains(ctx.initializerGuardsOff, runtimeMultiThreadGuard); got != tc.wantRTInternal {
				t.Fatalf("runtime internal guard off = %v, want %v", got, tc.wantRTInternal)
			}
			if got := slices.Contains(ctx.initializerGuardsOff, stdoutMultiThreadGuard); got != tc.wantOS {
				t.Fatalf("os stdout guard off = %v, want %v", got, tc.wantOS)
			}
		})
	}
}

func TestConfigureNativeCPUInit(t *testing.T) {
	const rtInternalPath = llssa.PkgRuntime
	baseSources := map[string]string{
		"internal/cpu": `package cpu
var llgoCPUInitNeeded bool
var ARM64 struct { HasAES, HasDIT bool }
func Initialize(env string) {
	if env != "" {
		ARM64.HasAES = true
	}
}
func init() {
	if llgoCPUInitNeeded {
		Initialize("")
	}
}
`,
		"internal/runtime/sys": `package sys
import "internal/cpu"
var DITSupported = cpu.ARM64.HasDIT
`,
		rtInternalPath: `package runtime
var CPUFeatures uint64
func SIMDHasAVX() bool { return CPUFeatures != 0 }
`,
	}

	for _, tc := range []struct {
		name         string
		body         string
		blankImports map[string]bool
		withArchSIMD bool
		linknames    map[string]string
		symbolRoot   string
		wantOmit     bool
	}{
		{
			name:     "unobserved with dead DITSupported init copy",
			body:     `println("ok")`,
			wantOmit: true,
		},
		{
			name: "stdlib darwin probe linknames ignored",
			body: `println("ok")`,
			linknames: map[string]string{
				"runtime.internal_cpu_sysctlbynameInt32": "internal/cpu.sysctlbynameInt32",
				"runtime.internal_cpu_sysctlbynameBytes": "internal/cpu.sysctlbynameBytes",
			},
			wantOmit: true,
		},
		{
			name:     "reads ARM64 flag",
			body:     `println(cpu.ARM64.HasAES)`,
			wantOmit: false,
		},
		{
			name:     "reads DITSupported",
			body:     `println(sys.DITSupported)`,
			wantOmit: false,
		},
		{
			name:       "external symbol root on DITSupported",
			body:       `println("ok")`,
			symbolRoot: "internal/runtime/sys.DITSupported",
			wantOmit:   false,
		},
		{
			name:     "calls Initialize",
			body:     `cpu.Initialize("cpu.all=off")`,
			wantOmit: false,
		},
		{
			name:     "reads runtime CPUFeatures",
			body:     `println(llrt.CPUFeatures)`,
			wantOmit: false,
		},
		{
			name:     "calls SIMDHasAVX",
			body:     `println(llrt.SIMDHasAVX())`,
			wantOmit: false,
		},
		{
			name:         "blank import internal/cpu",
			body:         `println("ok")`,
			blankImports: map[string]bool{"internal/cpu": true},
			wantOmit:     false,
		},
		{
			name:         "imports simd/archsimd",
			body:         `println("ok")`,
			withArchSIMD: true,
			wantOmit:     false,
		},
		{
			name:      "user linkname into internal/cpu",
			body:      `println("ok")`,
			linknames: map[string]string{"main.flags": "internal/cpu.ARM64"},
			wantOmit:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sources := make(map[string]string, len(baseSources)+2)
			for k, v := range baseSources {
				sources[k] = v
			}
			order := []string{"internal/cpu", "internal/runtime/sys", rtInternalPath}
			extraImport := ""
			if tc.withArchSIMD {
				sources["simd/archsimd"] = `package archsimd`
				order = append(order, "simd/archsimd")
				extraImport = "\n\t\"simd/archsimd\""
			}
			sources["main"] = `package main
import (
	"internal/cpu"
	"internal/runtime/sys"
	llrt "` + rtInternalPath + `"` + extraImport + `
)
func main() { ` + tc.body + ` }
`
			order = append(order, "main")
			prog, pkgs := buildNativeGuardFixture(t, sources, order)
			ctx, cleanup := makeNativeGuardContext(t, prog, pkgs, pkgs["main"], BuildModeExe, tc.linknames)
			defer cleanup()
			_, _, ok := configureNativeCPUInit(ctx, "", nil, tc.blankImports, func(name string) bool {
				return name == tc.symbolRoot
			}, nil)
			if ok != tc.wantOmit || slices.Contains(ctx.initializerGuardsOff, cpuInitNeededGuard) != tc.wantOmit {
				t.Fatalf("omit internal/cpu init = %v (guards=%v), want %v", ok, ctx.initializerGuardsOff, tc.wantOmit)
			}
		})
	}
}

func TestNativeUnobservedEnvironmentSnapshotWithLinknames(t *testing.T) {
	const syscallSrc = `package syscall
var llgoMutableEnvironment, llgoEnvironmentNeeded bool
var envs = llgoLoadIndexedEnvironment()
var llgoEnvironmentSlots []uint32
func llgoLoadEnvironment() []string { return nil }
func llgoLoadIndexedEnvironment() []string {
	entries := llgoLoadEnvironment()
	llgoEnvironmentSlots = []uint32{1}
	return entries
}
func Getenv(key string) string { return envs[0] }
`
	const timeSrc = `package time
import "syscall"
func initLocal() { _ = syscall.Getenv("TZ") }
func legacyTimeTimeAbs() { initLocal() }
`
	for _, tc := range []struct {
		name      string
		mainSrc   string
		linknames map[string]string
		wantOmit  bool
	}{
		{
			name: "dead compatibility push-linkname does not retain native snapshot",
			mainSrc: `package main
import _ "time"
func main() { println("ok") }
`,
			linknames: map[string]string{"time.legacyTimeTimeAbs": "time.Time.abs"},
			wantOmit:  true,
		},
		{
			name: "reached user pull-linkname stub retains native snapshot",
			mainSrc: `package main
import _ "time"
func myAbs()
func main() { myAbs() }
`,
			linknames: map[string]string{
				"time.legacyTimeTimeAbs": "time.Time.abs",
				"main.myAbs":             "time.Time.abs",
			},
			wantOmit: false,
		},
		{
			name: "direct Getenv retains native snapshot",
			mainSrc: `package main
import "syscall"
func main() { println(syscall.Getenv("HOME")) }
`,
			linknames: map[string]string{"time.legacyTimeTimeAbs": "time.Time.abs"},
			wantOmit:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sources := map[string]string{
				"syscall": syscallSrc,
				"time":    timeSrc,
				"main":    tc.mainSrc,
			}
			prog, pkgs := buildNativeGuardFixture(t, sources, []string{"syscall", "time", "main"})
			ctx, cleanup := makeNativeGuardContext(t, prog, pkgs, pkgs["main"], BuildModeExe, tc.linknames)
			defer cleanup()
			configureNativeRuntimeGuards(ctx, "", nil, nil, nil, func(string) bool { return false })
			if got := slices.Contains(ctx.initializerGuardsOff, wasiEnvironmentNeededGuard); got != tc.wantOmit {
				t.Fatalf("omit native env snapshot = %v, want %v", got, tc.wantOmit)
			}
		})
	}
}

func TestDarwinPrebuiltOnlyFuncInfoLayout(t *testing.T) {
	newRecords := func() []funcInfoRecord {
		return []funcInfoRecord{
			{symbol: "main.dead", name: "main.DeadOnly", file: "/dead/file.go", line: 10},
			{symbol: "main.live", name: "main.Live", file: "/src/main.go", line: 20},
		}
	}

	t.Run("darwin prebuilt only sets layout bit and omits hash", func(t *testing.T) {
		t.Setenv("LLGO_PCLNPOST", "1")
		prog := llssa.NewProgram(&llssa.Target{GOOS: "darwin", GOARCH: "arm64"})
		defer prog.Dispose()
		prog.EnableFuncInfoSites(true)
		pkg := prog.NewPackage("main", "main")
		defer pkg.Module().Dispose()
		ctx := &context{
			prog: prog,
			buildConf: &Config{
				Goos:      "darwin",
				Goarch:    "arm64",
				BuildMode: BuildModeExe,
				PCLNMode:  PCLNEmbedded,
				OptLevel:  optlevel.Oz,
				LTO:       lto.Full,
				LinkOptions: LinkOptions{
					DWARF: DWARFOmit,
				},
			},
		}
		emitFuncInfoTable(ctx, pkg, newRecords(), nil)
		layout := pkg.Module().NamedGlobal(funcInfoLayoutSymbol)
		if layout.IsNil() {
			t.Fatal("missing __llgo_funcinfo_layout")
		}
		flags := uint8(layout.Initializer().ZExtValue())
		if flags&funcInfoPrebuiltOnly == 0 {
			t.Fatalf("__llgo_funcinfo_layout = %#x, want funcInfoPrebuiltOnly (%#x) set", flags, funcInfoPrebuiltOnly)
		}
		if !pkg.Module().NamedGlobal(funcInfoHashDataSymbol).IsNil() {
			t.Fatal("expected __llgo_funcinfo_hash$data to be omitted when funcInfoPrebuiltOnly is set")
		}

		// Verify rewriteEmbeddedPCLNIR preserves funcInfoPrebuiltOnly and keeps hash omitted.
		path := filepath.Join(t.TempDir(), "entry.ll")
		if err := os.WriteFile(path, []byte(pkg.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		data := *ctx.pclnEmbedded
		data.EntrySites = []pclnmap.Site{{PCOffset: 16, ID: funcInfoSymbolID("main.live")}}
		pruned, err := pclnmap.Prune(data)
		if err != nil {
			t.Fatal(err)
		}
		if err := rewriteEmbeddedPCLNIR(path, pruned); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lc := llvm.NewContext()
		defer lc.Dispose()
		buf, err := llvm.NewMemoryBufferFromFile(path)
		if err != nil {
			t.Fatal(err)
		}
		mod, err := lc.ParseIR(buf)
		if err != nil {
			t.Fatal(err)
		}
		defer mod.Dispose()
		rewrittenLayout := mod.NamedGlobal(funcInfoLayoutSymbol)
		rewrittenFlags := uint8(rewrittenLayout.Initializer().ZExtValue())
		if rewrittenFlags&funcInfoPrebuiltOnly == 0 {
			t.Fatalf("rewritten __llgo_funcinfo_layout = %#x, want funcInfoPrebuiltOnly preserved", rewrittenFlags)
		}
		if strings.Contains(string(raw), funcInfoHashDataSymbol) {
			t.Fatalf("rewritten entry unexpectedly reintroduced %s", funcInfoHashDataSymbol)
		}
	})

	t.Run("LLGO_PCLNPOST=0 disables prebuilt only and retains hash", func(t *testing.T) {
		t.Setenv("LLGO_PCLNPOST", "0")
		prog := llssa.NewProgram(&llssa.Target{GOOS: "darwin", GOARCH: "arm64"})
		defer prog.Dispose()
		prog.EnableFuncInfoSites(true)
		pkg := prog.NewPackage("main", "main")
		defer pkg.Module().Dispose()
		ctx := &context{
			prog: prog,
			buildConf: &Config{
				Goos:      "darwin",
				Goarch:    "arm64",
				BuildMode: BuildModeExe,
				PCLNMode:  PCLNEmbedded,
				OptLevel:  optlevel.Oz,
				LTO:       lto.Full,
				LinkOptions: LinkOptions{
					DWARF: DWARFOmit,
				},
			},
		}
		emitFuncInfoTable(ctx, pkg, newRecords(), nil)
		layout := pkg.Module().NamedGlobal(funcInfoLayoutSymbol)
		if layout.IsNil() {
			t.Fatal("missing __llgo_funcinfo_layout")
		}
		flags := uint8(layout.Initializer().ZExtValue())
		if flags&funcInfoPrebuiltOnly != 0 {
			t.Fatalf("__llgo_funcinfo_layout = %#x, want funcInfoPrebuiltOnly clear when LLGO_PCLNPOST=0", flags)
		}
		if pkg.Module().NamedGlobal(funcInfoHashDataSymbol).IsNil() {
			t.Fatal("expected __llgo_funcinfo_hash$data to be retained when LLGO_PCLNPOST=0")
		}
	})
}
