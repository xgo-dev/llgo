package dag_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestE2E_StaticCompositeGlobalsUnicodeAndGCMutation(t *testing.T) {
	t.Parallel()
	spec, err := target.Resolve("", "", "")
	if err != nil {
		t.Skipf("host target resolve failed: %v", err)
	}
	be, err := llvm.New(llvm.Config{})
	if err != nil || be.ClangPath() == "" {
		if be != nil {
			_ = be.Close()
		}
		t.Skipf("clang/LLVM unavailable: %v", err)
	}

	modDir := t.TempDir()
	cacheDir := sharedE2ECache(t)
	outBin := filepath.Join(t.TempDir(), "static-init-app")
	if runtime.GOOS == "windows" {
		outBin += ".exe"
	}

	const src = `package main

import (
	"runtime"
	"unicode"
)

type Range16 struct {
	Lo, Hi, Stride uint16
}

type Table struct {
	R16    []Range16
	R32    []uint32
	NilRaw []byte
	Tag    string
	Extra  *int
}

var anchor = 77

var Custom = &Table{
	R16:    []Range16{{0x41, 0x5A, 1}, {0x61, 0x7A, 1}},
	R32:    []uint32{},
	NilRaw: []byte(nil),
	Tag:    "initial",
	Extra:  &anchor,
}

var EmptySlice = []int{}
var EmptyBytes = []byte("")
var NilSlice []Range16 = nil
var NilBytes = []byte(nil)
var ZeroU64s = []uint64{0, 0, 0}
var HelloBytes = []byte("hello")
var Names = []string{"one", "two"}
var TableList = []*Table{
	{R16: []Range16{{1, 9, 1}}, R32: []uint32{}, Tag: "elided"},
	nil,
}

func makeHeapString(prefix string, n int) string {
	buf := make([]byte, 0, len(prefix)*n)
	for range n {
		buf = append(buf, prefix...)
	}
	return string(buf)
}

func main() {
	if EmptySlice == nil || len(EmptySlice) != 0 || cap(EmptySlice) != 0 {
		panic("EmptySlice must be non-nil empty slice")
	}
	if Custom.R32 == nil || len(Custom.R32) != 0 || cap(Custom.R32) != 0 {
		panic("Custom.R32 must be non-nil empty slice")
	}
	if EmptyBytes == nil || len(EmptyBytes) != 0 {
		panic("EmptyBytes must be non-nil empty slice")
	}
	if NilSlice != nil || len(NilSlice) != 0 || cap(NilSlice) != 0 {
		panic("NilSlice must remain nil with len=0 cap=0")
	}
	if NilBytes != nil || len(NilBytes) != 0 || cap(NilBytes) != 0 {
		panic("NilBytes must remain nil with len=0 cap=0")
	}
	if Custom.NilRaw != nil || len(Custom.NilRaw) != 0 || cap(Custom.NilRaw) != 0 {
		panic("Custom.NilRaw must remain nil with len=0 cap=0")
	}
	if ZeroU64s == nil || len(ZeroU64s) != 3 || cap(ZeroU64s) != 3 || ZeroU64s[0] != 0 || ZeroU64s[2] != 0 {
		panic("ZeroU64s must be non-nil 3-element zero slice")
	}
	EmptySlice = append(EmptySlice, 11, 22)
	if len(EmptySlice) != 2 || EmptySlice[0] != 11 || EmptySlice[1] != 22 {
		panic("append to static empty slice failed")
	}

	Custom.R16[0].Lo = 0x42
	HelloBytes[0] = 'H'
	*Custom.Extra = 88
	if anchor != 88 || string(HelloBytes) != "Hello" || Custom.R16[0].Lo != 0x42 {
		panic("mutating static composite globals failed")
	}
	if TableList[0] == nil || TableList[0].Tag != "elided" || TableList[1] != nil {
		panic("elided pointer slice literal mismatch")
	}

	Custom.Tag = makeHeapString("heap-tag-", 8)
	Names[0] = makeHeapString("heap-name-", 8)
	for i := range 200 {
		_ = make([]byte, 4096+i)
	}
	runtime.GC()
	runtime.GC()
	if Custom.Tag != makeHeapString("heap-tag-", 8) || Names[0] != makeHeapString("heap-name-", 8) {
		panic("GC failed to retain heap pointers stored in static backing globals")
	}

	if !unicode.IsLetter('A') || unicode.IsLetter('9') {
		panic("unicode.IsLetter failed")
	}
	if !unicode.Is(unicode.Ahom, 0x11700) || unicode.Is(unicode.Ahom, 'A') {
		panic("unicode.Ahom RangeTable check failed")
	}
	if !unicode.Is(unicode.Greek, 0x03B1) || unicode.ToLower('Z') != 'z' {
		panic("unicode Greek/ToLower failed")
	}
	if unicode.TurkishCase.ToUpper('i') != 0x0130 {
		panic("unicode.TurkishCase failed")
	}

	println("OK", string(HelloBytes), Names[1], anchor)
}
`
	writeTestFile(t, modDir, "go.mod", "module example.com/staticinit\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", src)

	drv, err := dag.NewDriver(dag.DriverConfig{
		Backend:   be,
		CacheDir:  cacheDir,
		ClangPath: be.ClangPath(),
	})
	if err != nil {
		_ = be.Close()
		t.Fatalf("NewDriver failed: %v", err)
	}
	defer drv.Close()

	cfg := build.Config{
		Dir:        modDir,
		Target:     spec,
		OptLevel:   build.OptO2,
		OutputPath: outBin,
	}

	inspected, _, err := drv.InspectPackages(context.Background(), cfg, false, "unicode")
	if err != nil {
		t.Fatalf("InspectPackages(unicode): %v", err)
	}
	uniPkg := inspected["unicode"]
	if uniPkg == nil || uniPkg.CGU == nil {
		t.Fatal("missing inspected unicode CGU")
	}
	if initFn := uniPkg.CGU.Func("unicode.init"); initFn != nil && initFn.NumBlocks() > 0 {
		for vi := range initFn.NumValues() {
			v := initFn.Value(ssa.ValueID(vi))
			if v.Op == lir.OpCall && (v.AuxSym == "runtime.gcAlloc" || v.AuxSym == "runtime.gcAllocNoScan") {
				t.Fatalf("unicode.init unexpectedly calls %s after static composite init lowering", v.AuxSym)
			}
		}
	}

	if _, err := drv.Build(context.Background(), cfg, "."); err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	out, err := exec.Command(outBin).CombinedOutput()
	if err != nil {
		t.Fatalf("run binary failed: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "OK Hello two 88" {
		t.Fatalf("binary output = %q, want %q", got, "OK Hello two 88")
	}
}

func TestAsmReferencedGoFuncsRetainedOnAMD64(t *testing.T) {
	t.Parallel()
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/asmref\n\ngo 1.24\n")
	writeTestFile(t, modDir, "asmdep/asmdep.go", `package asmdep

// Entry is implemented in asmdep_amd64.s and tail-jumps to goTarget.
func Entry() uint64

//go:noinline
func goTarget() uint64 {
	return 42
}

//go:noinline
func deadHelper() uint64 {
	return 99
}
`)
	writeTestFile(t, modDir, "asmdep/asmdep_amd64.s", `TEXT ·Entry(SB), 4, $0-8
	JMP ·goTarget(SB)
`)
	writeTestFile(t, modDir, "main.go", `package main

import (
	"example.com/asmref/asmdep"
	"runtime"
	"sync"
	"unicode"
)

func main() {
	var p sync.Pool
	p.Put(1)
	_ = p.Get()
	if asmdep.Entry() != 42 {
		panic("bad asmdep")
	}
	runtime.GC()
	if !unicode.IsLetter('A') {
		panic("not letter")
	}
}
`)

	for _, tc := range []struct {
		goos, goarch string
	}{
		{"windows", "amd64"},
		{"linux", "amd64"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			be, err := llvm.New(llvm.Config{})
			if err != nil {
				t.Skipf("LLVM backend unavailable: %v", err)
			}
			drv, err := dag.NewDriver(dag.DriverConfig{
				Backend:  be,
				CacheDir: sharedE2ECache(t),
			})
			if err != nil {
				_ = be.Close()
				t.Fatalf("NewDriver: %v", err)
			}
			defer drv.Close()

			inspected, _, err := drv.InspectPackages(context.Background(), build.Config{
				Dir:      modDir,
				Target:   spec,
				OptLevel: build.OptO2,
			}, false, ".")
			if err != nil {
				t.Fatalf("InspectPackages(.): %v", err)
			}

			// 1. Self-contained local .s -> Go reference check (independent of GOROOT layout).
			asmPkg := inspected["example.com/asmref/asmdep"]
			if asmPkg == nil || asmPkg.CGU == nil {
				t.Fatal("missing inspected example.com/asmref/asmdep CGU")
			}
			if fn := asmPkg.CGU.Func("example.com/asmref/asmdep.goTarget"); fn == nil || fn.NumBlocks() == 0 {
				t.Fatalf("%s/%s: goTarget was pruned despite asmdep_amd64.s JMP reference", tc.goos, tc.goarch)
			}
			if fn := asmPkg.CGU.Func("example.com/asmref/asmdep.deadHelper"); fn != nil && fn.NumBlocks() > 0 {
				t.Fatalf("%s/%s: unreferenced deadHelper should remain pruned", tc.goos, tc.goarch)
			}

			// 2. Real GOROOT internal/runtime/atomic check.
			pkg := inspected["internal/runtime/atomic"]
			if pkg == nil || pkg.CGU == nil {
				t.Fatal("missing inspected internal/runtime/atomic CGU")
			}
			for _, sym := range []string{"internal/runtime/atomic.Load64", "internal/runtime/atomic.Load"} {
				fn := pkg.CGU.Func(sym)
				if fn == nil || fn.NumBlocks() == 0 {
					t.Fatalf("%s/%s: %s was pruned from internal/runtime/atomic CGU despite atomic_amd64.s tail-jumps", tc.goos, tc.goarch, sym)
				}
			}
		})
	}
}
