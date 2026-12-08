package build

import (
	"github.com/xgo-dev/llgo/types"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/cmd/compiler/env"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/lto"
	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	"github.com/xgo-dev/llgo/cmd/compiler/pclnmap"
	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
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
	backend := llvmgen.NewProgram(&llvmgen.Target{GOOS: "darwin", GOARCH: "arm64"})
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
		rtInternalPath = llvmgen.PkgRuntime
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
		"runtime/pprof": `package pprof
func StartCPUProfile() {}
`,
		"time": `package time
func newTimer()
func NewTimer() { newTimer() }
`,
	}
	order := []string{rtInternalPath, threadPath, "runtime", "os", "os/signal", "runtime/pprof", "time", "main"}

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
			name:      "runtime internal Go",
			body:      `llrt.Go()`,
			buildMode: BuildModeExe,
		},
		{
			name:      "pprof StartCPUProfile",
			body:      `pprof.StartCPUProfile()`,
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
			name:      "user linkname pthread_create",
			body:      `os.WriteStdout()`,
			linknames: map[string]string{"main.startThread": "C.pthread_create"},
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
	"runtime/pprof"
	"time"
	llrt "` + rtInternalPath + `"
	"` + threadPath + `"
)
func main() { ` + tc.body + ` }
`
			prog, pkgs := buildNativeGuardFixture(t, sources, order)
			ctx, cleanup := makeNativeGuardContext(t, prog, pkgs, pkgs["main"], tc.buildMode, tc.linknames)
			defer cleanup()
			if tc.buildMode == BuildModeCShared {
				configureNativeRuntimeGuards(ctx, "", nil, nil, func(string) bool { return false })
				if len(ctx.initializerGuardsOff) != 0 {
					t.Fatal("whole-program guards must stay enabled for a shared library")
				}
			}
			res := nativeReachabilityFixpoint(ctx, "", tc.assembly, nil, nil)
			if res == nil {
				t.Fatal("reachability returned nil")
			}
			configureNativeSingleGoroutine(ctx, res.paths, tc.assembly, func(name string) bool {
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

func TestNativeCPUCallbackProof(t *testing.T) {
	const mainSrc = "package main\nimport _ \"internal/cpu\"\nfunc main() {}\n"
	const direct = "var doDerived func()\nfunc Initialize() { doDerived() }\n"
	for _, tt := range []struct {
		name, src string
		outside   bool
		rewrite   bool
	}{
		{name: "outside GOROOT", src: direct, outside: true},
		{name: "unrecognized callback", src: "func Initialize() {}"},
		{name: "stores the callback address", src: "var doDerived func()\nvar alias *func()\nfunc Initialize() { alias = &doDerived; doDerived() }"},
		{name: "uses the callback result", src: "var doDerived func() int\nfunc Initialize() { println(doDerived()) }"},
		{name: "never calls the callback", src: "var doDerived func()\nfunc Initialize() { println(doDerived == nil) }"},
		{name: "keeps a second indirect call", src: `var doDerived func()
func derived() {}
func Initialize(other func()) {
	doDerived = derived
	doDerived()
	other()
}
`, rewrite: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			prog, pkgs := buildNativeGuardFixture(t, map[string]string{
				"internal/cpu": "package cpu\n" + tt.src,
				"main":         mainSrc,
			}, []string{"internal/cpu", "main"})
			ctx, cleanup := makeNativeGuardContext(t, prog, pkgs, pkgs["main"], BuildModeExe, nil)
			defer cleanup()
			goroot := ""
			if tt.outside {
				goroot = t.TempDir()
				pkgs["internal/cpu"].Dir = filepath.Join(t.TempDir(), "internal", "cpu")
			}
			cpu := prog.ImportedPackage("internal/cpu")
			init := cpu.Func("Initialize")
			block := init.Blocks[0]
			original := slices.Clone(block.Instrs)
			providers, restore := devirtualizeInternalCPUDoDerivedRTA(ctx, goroot, nil)
			defer restore()
			if tt.rewrite {
				if !slices.Equal(providers[init], []*ssa.Function{cpu.Func("derived")}) {
					t.Fatal("verified callback target is missing")
				}
				var indirect []*ssa.Call
				for _, inst := range block.Instrs {
					if call, ok := inst.(*ssa.Call); ok && call.Common().StaticCallee() == nil {
						indirect = append(indirect, call)
					}
				}
				if len(indirect) != 1 || indirect[0].Call.Value != init.Params[0] {
					t.Fatal("the unrelated indirect call must remain visible")
				}
			} else if providers != nil || !slices.Equal(block.Instrs, original) {
				t.Fatal("unproven callback must remain unchanged")
			}
		})
	}
}

func TestNativeUnobservedEnvironmentSnapshotWithLinknames(t *testing.T) {
	const baseCPUSrc = `package cpu
var doDerived func()
var derivedFlag bool
func doinit() {
	v := true
	doDerived = nil
	doDerived = func() { derivedFlag = v }
}
func processOptions(env string) { _ = env }
func Initialize(env string) {
	doinit()
	processOptions(env)
	if doDerived != nil {
		doDerived()
	}
}
func init() { Initialize("") }
`
	const linknameEnvCPUSrc = `package cpu
var doDerived func()
func readHostEnv() string
func doinit() { _ = readHostEnv() }
func Initialize(env string) {
	doinit()
	if doDerived != nil {
		doDerived()
	}
}
func init() { Initialize("") }
`
	const derivedEnvCPUSrc = `package cpu
var doDerived func()
func readHostEnv() string
func doinit() {
	doDerived = func() { _ = readHostEnv() }
}
func Initialize(env string) {
	doinit()
	if doDerived != nil {
		doDerived()
	}
}
func init() { Initialize("") }
`
	const dynamicDerivedCPUSrc = `package cpu
var doDerived func()
func setDerived(fn func()) { doDerived = fn }
func Initialize(env string) {
	if doDerived != nil {
		doDerived()
	}
}
func init() { Initialize("") }
`
	const addrTakenDerivedCPUSrc = `package cpu
var doDerived func()
func addr() *func() { return &doDerived }
func Initialize(env string) {
	_ = addr()
	if doDerived != nil {
		doDerived()
	}
}
func init() { Initialize("") }
`
	const bodylessDerivedCPUSrc = `package cpu
var doDerived func()
func readHostEnv()
func doinit() { doDerived = readHostEnv }
func Initialize(env string) {
	doinit()
	if doDerived != nil {
		doDerived()
	}
}
func init() { Initialize("") }
`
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
var localOnce = initLocal
func legacyTimeTimeAbs() { localOnce() }
func envHelper() string { return syscall.Getenv("TZ") }
func envProbe() { _ = syscall.Getenv("TZ") }
`
	for _, tc := range []struct {
		name       string
		cpuSrc     string
		mainSrc    string
		linknames  map[string]string
		symbolRoot string
		wantOmit   bool
	}{
		{
			name:   "dead compatibility push-linkname and pure internal/cpu.doDerived do not retain native snapshot",
			cpuSrc: baseCPUSrc,
			mainSrc: `package main
import (
	_ "internal/cpu"
	_ "time"
)
func main() { println("ok") }
`,
			linknames: map[string]string{"time.legacyTimeTimeAbs": "time.Time.abs"},
			wantOmit:  true,
		},
		{
			name: "LLGo amd64 CPU startup wrapper uses the same proven callback targets",
			cpuSrc: strings.Replace(baseCPUSrc, `func init() { Initialize("") }`, `
func llgoInitializeCPU(env string) {
	doinit()
	processOptions(env)
	if doDerived != nil {
		doDerived()
	}
}
func init() { llgoInitializeCPU("") }
`, 1),
			mainSrc: `package main
import (
	_ "internal/cpu"
	_ "time"
)
func main() { println("ok") }
`,
			linknames: map[string]string{"time.legacyTimeTimeAbs": "time.Time.abs"},
			wantOmit:  true,
		},
		{
			name:   "static linkname call inside internal/cpu.Initialize retains native snapshot",
			cpuSrc: linknameEnvCPUSrc,
			mainSrc: `package main
import (
	_ "internal/cpu"
	_ "time"
)
func main() { println("ok") }
`,
			linknames: map[string]string{
				"internal/cpu.readHostEnv": "time.envHelper",
				"time.legacyTimeTimeAbs":   "time.Time.abs",
			},
			wantOmit: false,
		},
		{
			name:   "doDerived closure reading env retains native snapshot",
			cpuSrc: derivedEnvCPUSrc,
			mainSrc: `package main
import (
	_ "internal/cpu"
	_ "time"
)
func main() { println("ok") }
`,
			linknames: map[string]string{
				"internal/cpu.readHostEnv": "time.envHelper",
				"time.legacyTimeTimeAbs":   "time.Time.abs",
			},
			wantOmit: false,
		},
		{
			name:   "bodyless linkname doDerived target terminates and retains native snapshot",
			cpuSrc: bodylessDerivedCPUSrc,
			mainSrc: `package main
import (
	_ "internal/cpu"
	_ "time"
)
func main() { println("ok") }
`,
			linknames: map[string]string{
				"internal/cpu.readHostEnv": "time.envProbe",
				"time.legacyTimeTimeAbs":   "time.Time.abs",
			},
			wantOmit: false,
		},
		{
			name:   "dynamic store to doDerived falls back conservatively",
			cpuSrc: dynamicDerivedCPUSrc,
			mainSrc: `package main
import (
	_ "internal/cpu"
	_ "time"
)
func main() { println("ok") }
`,
			linknames: map[string]string{"time.legacyTimeTimeAbs": "time.Time.abs"},
			wantOmit:  false,
		},
		{
			name:   "address-taken doDerived falls back conservatively",
			cpuSrc: addrTakenDerivedCPUSrc,
			mainSrc: `package main
import (
	_ "internal/cpu"
	_ "time"
)
func main() { println("ok") }
`,
			linknames: map[string]string{"time.legacyTimeTimeAbs": "time.Time.abs"},
			wantOmit:  false,
		},
		{
			name:   "symbol root on doDerived falls back conservatively",
			cpuSrc: baseCPUSrc,
			mainSrc: `package main
import (
	_ "internal/cpu"
	_ "time"
)
func main() { println("ok") }
`,
			linknames:  map[string]string{"time.legacyTimeTimeAbs": "time.Time.abs"},
			symbolRoot: "internal/cpu.doDerived",
			wantOmit:   false,
		},
		{
			name:   "reached user pull-linkname stub retains native snapshot",
			cpuSrc: baseCPUSrc,
			mainSrc: `package main
import (
	_ "internal/cpu"
	_ "time"
)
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
			name:   "finalizer reading env retains native snapshot",
			cpuSrc: baseCPUSrc,
			mainSrc: `package main
import (
	"runtime"
	"syscall"
)
func observe(*int) { _ = syscall.Getenv("HOME") }
func main() { runtime.SetFinalizer(new(int), observe) }
`,
		},
		{
			name:   "exported C entry reading env retains native snapshot",
			cpuSrc: baseCPUSrc,
			mainSrc: `package main
import "syscall"
//export ReadEnv
func ReadEnv() { _ = syscall.Getenv("HOME") }
func main() {}
`,
		},
		{
			name:   "cleanup reached from a finalizer retains native snapshot",
			cpuSrc: baseCPUSrc,
			mainSrc: `package main
import (
	"runtime"
	"syscall"
)
func cleanup(string) { _ = syscall.Getenv("HOME") }
func finalize(p *int) { runtime.AddCleanup(p, cleanup, "arg") }
func main() { runtime.SetFinalizer(new(int), finalize) }
`,
		},
		{
			name:   "known finalizer without an environment read allows snapshot omission",
			cpuSrc: baseCPUSrc,
			mainSrc: `package main
import "runtime"
func main() { runtime.SetFinalizer(new(int), func(*int) {}) }
`,
			wantOmit: true,
		},
		{
			name:   "unresolved callback value retains native snapshot",
			cpuSrc: baseCPUSrc,
			mainSrc: `package main
import "runtime"
var callback any
func main() { runtime.SetFinalizer(new(int), callback) }
`,
		},
		{
			name:   "indirect registrar retains native snapshot",
			cpuSrc: baseCPUSrc,
			mainSrc: `package main
import "runtime"
var register = runtime.SetFinalizer
func main() { register(new(int), func(*int) {}) }
`,
		},
		{
			name:   "linkname finalizer registration retains native snapshot",
			cpuSrc: baseCPUSrc,
			mainSrc: `package main
import "syscall"
func register(any, any)
func observe(*int) { _ = syscall.Getenv("HOME") }
func main() { register(new(int), observe) }
`,
			linknames: map[string]string{"main.register": "runtime.SetFinalizer"},
		},
		{
			name:   "direct Getenv retains native snapshot",
			cpuSrc: baseCPUSrc,
			mainSrc: `package main
import (
	_ "internal/cpu"
	"syscall"
)
func main() { println(syscall.Getenv("HOME")) }
`,
			linknames: map[string]string{"time.legacyTimeTimeAbs": "time.Time.abs"},
			wantOmit:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sources := map[string]string{
				"internal/cpu": tc.cpuSrc,
				"syscall":      syscallSrc,
				"time":         timeSrc,
				"runtime": `package runtime
func SetFinalizer(obj, fn any) {}
func AddCleanup(obj, fn, arg any) {}
`,
				"main": tc.mainSrc,
			}
			prog, pkgs := buildNativeGuardFixture(t, sources, []string{"internal/cpu", "syscall", "time", "runtime", "main"})
			ctx, cleanup := makeNativeGuardContext(t, prog, pkgs, pkgs["main"], BuildModeExe, tc.linknames)
			defer cleanup()
			initFn := prog.ImportedPackage("internal/cpu").Func("Initialize")
			origCounts := make([]int, len(initFn.Blocks))
			for i, b := range initFn.Blocks {
				origCounts[i] = len(b.Instrs)
			}
			configureNativeRuntimeGuards(ctx, "", nil, nil, func(name string) bool { return name == tc.symbolRoot })
			for i, b := range initFn.Blocks {
				if len(b.Instrs) != origCounts[i] {
					t.Fatalf("internal/cpu.Initialize block %d instr count mutated: got %d, want %d", i, len(b.Instrs), origCounts[i])
				}
			}
			if got := slices.Contains(ctx.initializerGuardsOff, wasiEnvironmentNeededGuard); got != tc.wantOmit {
				t.Fatalf("omit native env snapshot = %v, want %v", got, tc.wantOmit)
			}
		})
	}
}

func TestConfigureNativeRuntimeGuardsFullFlow(t *testing.T) {
	const (
		rtLibPath      = env.LLGoRuntimePkg + "/internal/lib/runtime"
		rtInternalPath = llvmgen.PkgRuntime
	)
	sources := map[string]string{
		rtInternalPath: `package runtime
var llgoRuntimeMultiThread bool
`,
		rtLibPath: `package runtime
var llgoNativeMultiGoroutine bool
func tracebackCreator() {}
func appendCurrentCreatedBy() {}
func appendOtherTracebacks() {}
func Helper() {}
func init() {
	if llgoNativeMultiGoroutine {
		tracebackCreator()
		appendCurrentCreatedBy()
		appendOtherTracebacks()
	}
}
`,
		"runtime": `package runtime
// Replaced by AltPkg; stdlib body spawns a goroutine that LLGo never compiles.
func init() { go func() {}() }
func Helper() { go func() {}() }
`,
		"syscall": `package syscall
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
`,
		"os": `package os
import (
	"runtime"
	"syscall"
)
var llgoStdoutMultiThread bool
func llgoInitExecutableCwd() { _ = syscall.Getenv("PWD") }
func llgoStdoutLock() { _ = llgoStdoutMultiThread }
func llgoStdoutUnlock() {}
func WriteStdout() {
	llgoStdoutLock()
	llgoStdoutUnlock()
	runtime.Helper()
}
func init() { llgoInitExecutableCwd() }
`,
		"main": `package main
import "os"
func cHelper() {}
func asmEntry() {}
func main() { os.WriteStdout() }
`,
	}
	order := []string{rtInternalPath, rtLibPath, "runtime", "syscall", "os", "main"}
	prog, pkgs := buildNativeGuardFixture(t, sources, order)
	ctx, cleanup := makeNativeGuardContext(t, prog, pkgs, pkgs["main"], BuildModeExe, map[string]string{
		"main.cHelper": "C.my_c_helper",
	})
	defer cleanup()
	ctx.pkgByID["runtime"].AltPkg = &packages.Cached{Package: pkgs[rtLibPath]}
	delete(ctx.pkgByID, rtLibPath)
	ctx.initializerGuardsOff = append(ctx.initializerGuardsOff, darwinExecutableCwdGuard)

	configureNativeRuntimeGuards(ctx, "", nil, []string{"main.asmEntry"}, func(string) bool { return false })
	for _, want := range []string{
		nativeMultiGoroutineGuard,
		runtimeMultiThreadGuard,
		stdoutMultiThreadGuard,
		wasiEnvironmentNeededGuard,
	} {
		if !slices.Contains(ctx.initializerGuardsOff, want) {
			t.Fatalf("missing guard %s in %v", want, ctx.initializerGuardsOff)
		}
	}
	// Verify linknamePackagePath edge cases.
	if got := linknamePackagePath("nodot"); got != "" {
		t.Fatalf("linknamePackagePath(nodot) = %q, want empty", got)
	}
	if got := linknamePackagePath("example.com/pkg.Fn"); got != "example.com/pkg" {
		t.Fatalf("linknamePackagePath = %q, want example.com/pkg", got)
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
		prog := llvmgen.NewProgram(&llvmgen.Target{GOOS: "darwin", GOARCH: "arm64"})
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
		prog := llvmgen.NewProgram(&llvmgen.Target{GOOS: "darwin", GOARCH: "arm64"})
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

func TestNativeReachabilityFixpointIgnoresBodylessProviders(t *testing.T) {
	prog, pkgs := buildNativeGuardFixture(t, map[string]string{
		"main": `package main
func stub()
func main() { println("ok") }
`,
	}, []string{"main"})
	ctx, cleanup := makeNativeGuardContext(t, prog, pkgs, pkgs["main"], BuildModeExe, nil)
	defer cleanup()
	mainPkg := prog.Package(pkgs["main"].Types)
	mainFn, stub := mainPkg.Func("main"), mainPkg.Func("stub")
	done := make(chan []*ssa.Function, 1)
	go func() {
		res := nativeReachabilityFixpoint(ctx, "", nil, nil,
			map[*ssa.Function][]*ssa.Function{mainFn: {stub}})
		done <- res.roots
	}()
	select {
	case roots := <-done:
		if slices.Contains(roots, stub) {
			t.Fatal("bodyless provider must not become a root")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("nativeReachabilityFixpoint did not terminate with a bodyless provider")
	}
}
