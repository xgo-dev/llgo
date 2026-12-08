// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"bytes"
	"debug/dwarf"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/types"
	gllvm "github.com/xgo-dev/llvm"
	"go/constant"
	"go/token"
)

func buildLargePureGoMultiFileSource(pkgName string, withMain bool) map[string]string {
	files := make(map[string]string)
	// Four balanced Go files with init(), globals, zero-sized global, closures,
	// defer/recover, generics, promoted methods, bound methods, and enough SSA
	// instructions to exceed the default CGU sharding threshold.
	files["types.go"] = fmt.Sprintf(`package %s

type EmptyTag struct{}

var ZeroTag EmptyTag
var sharedCounter int
var initOrder []int

func init() {
	initOrder = append(initOrder, 1)
	sharedCounter += 10
}

type Inner struct {
	Base int
}

func (in Inner) Add(v int) int { return in.Base + v }
func (in *Inner) Bump(v int) int {
	in.Base += v
	return in.Base
}

type Outer struct {
	Inner
	Scale int
}

type Adder interface {
	Add(int) int
}

type Box[T any] struct {
	Val T
}

func (b Box[T]) Get() T { return b.Val }

func MapSlice[T any, U any](in []T, fn func(T) U) []U {
	out := make([]U, len(in))
	for i, v := range in {
		out[i] = fn(v)
	}
	return out
}

func helperPrivate(x int) int {
	sharedCounter++
	return x*3 + sharedCounter
}
`, pkgName)

	for fileIdx := range 4 {
		var b strings.Builder
		fmt.Fprintf(&b, "package %s\n\n", pkgName)
		if fileIdx == 0 {
			b.WriteString("func init() { initOrder = append(initOrder, 2); sharedCounter += 5 }\n\n")
		}
		for fnIdx := range 18 {
			id := fileIdx*18 + fnIdx
			fmt.Fprintf(&b, `//go:noinline
func Work%02d(x int) (res int) {
	defer func() {
		if r := recover(); r != nil {
			res += 100
		}
		res += 1
	}()
	acc := x + %d
	for i := 0; i < 6; i++ {
		switch (acc + i) %% 5 {
		case 0:
			acc += helperPrivate(i)
		case 1:
			acc ^= (i + %d) * 7
		case 2:
			o := Outer{Inner: Inner{Base: acc}, Scale: %d}
			var a Adder = o
			bound := o.Bump
			acc = a.Add(bound(i + 1))
		case 3:
			box := Box[int]{Val: acc + i}
			cl := func(d int) int {
				inner := func(k int) int { return box.Get() + d + k }
				return inner(i)
			}
			acc = cl(%d)
		default:
			vals := MapSlice([]int{i, i + 1, i + 2}, func(v int) int { return v + %d })
			ch := make(chan int, 1)
			go func(a, b, c int) { ch <- a + b + c }(vals[0], vals[1], vals[2])
			acc += <-ch
		}
	}
	if &ZeroTag == nil {
		panic("unreachable")
	}
	if x < 0 {
		panic("neg")
	}
	return acc
}

`, id, id+1, id+3, id+5, id+7, id+11)
		}
		files[fmt.Sprintf("work_%d.go", fileIdx)] = b.String()
	}

	if withMain {
		var m strings.Builder
		fmt.Fprintf(&m, "package %s\n\nimport \"fmt\"\n\nfunc main() {\n", pkgName)
		m.WriteString("\tsum := 0\n")
		for id := range 72 {
			fmt.Fprintf(&m, "\tsum += Work%02d(%d)\n", id, id-2)
		}
		m.WriteString("\tfmt.Printf(\"%d %d %d\\n\", sum, sharedCounter, len(initOrder))\n}\n")
		files["main.go"] = m.String()
	} else {
		var api strings.Builder
		fmt.Fprintf(&api, "package %s\n\n", pkgName)
		api.WriteString("func RunAll() (int, int, int) {\n\tsum := 0\n")
		for id := range 72 {
			fmt.Fprintf(&api, "\tsum += Work%02d(%d)\n", id, id-2)
		}
		api.WriteString("\treturn sum, sharedCounter, len(initOrder)\n}\n\n")
		api.WriteString("func State() (int, int) { return sharedCounter, len(initOrder) }\n")
		files["api.go"] = api.String()
	}
	return files
}

func readTraceBackendArgs(t *testing.T, tracePath, pkgPath string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read trace %s: %v", tracePath, err)
	}
	var events []buildTraceEvent
	if err := json.Unmarshal(raw, &events); err != nil {
		t.Fatalf("parse trace %s: %v", tracePath, err)
	}
	for _, ev := range events {
		if ev.Category != "llgo.backend+publish" {
			continue
		}
		if pkg, _ := ev.Args["package"].(string); pkg != pkgPath {
			continue
		}
		return ev.Args
	}
	return nil
}

func readTraceCGUShards(t *testing.T, tracePath, pkgPath string) int {
	t.Helper()
	args := readTraceBackendArgs(t, tracePath, pkgPath)
	if args == nil {
		return 0
	}
	if v, ok := args["cgu_shards"].(float64); ok {
		return int(v)
	}
	return 0
}

func TestParallelCodegenEndToEndMainPackage(t *testing.T) {
	workDir := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(workDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("go.mod", "module example.com/cgumain\n\ngo 1.24\n")
	for name, src := range buildLargePureGoMultiFileSource("main", true) {
		writeFile(name, src)
	}

	cacheDir := t.TempDir()
	t.Setenv("LLGO_CACHE", cacheDir)

	buildAndRun := func(parallelism int, opt optlevel.Level, debug bool, force bool) (string, int) {
		outBin := filepath.Join(t.TempDir(), fmt.Sprintf("app_p%d", parallelism))
		if runtime.GOOS == "windows" {
			outBin += ".exe"
		}
		tracePath := filepath.Join(t.TempDir(), "trace.json")
		conf := &Config{
			Goos:             runtime.GOOS,
			Goarch:           runtime.GOARCH,
			Mode:             ModeBuild,
			BuildMode:        BuildModeExe,
			OptLevel:         opt,
			OutFile:          outBin,
			BuildParallelism: parallelism,
			BuildTrace:       tracePath,
			ForceRebuild:     force,
		}
		if debug {
			conf.DebugArtifactMode = DebugArtifactEmbedded
			conf.DebugArtifactModeSet = true
		}
		prevDir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(workDir); err != nil {
			t.Fatal(err)
		}
		_, buildErr := Do([]string{"."}, conf)
		_ = os.Chdir(prevDir)
		if buildErr != nil {
			t.Fatalf("build -p=%d opt=%v debug=%v failed: %v", parallelism, opt, debug, buildErr)
		}
		out, err := exec.Command(outBin).CombinedOutput()
		if err != nil {
			t.Fatalf("run -p=%d failed: %v\n%s", parallelism, err, out)
		}
		return strings.TrimSpace(string(out)), readTraceCGUShards(t, tracePath, "example.com/cgumain")
	}

	// First build warms stdlib cache at -p=1.
	wantOut, shardsP1 := buildAndRun(1, optlevel.Os, false, false)
	if shardsP1 != 1 {
		t.Fatalf("-p=1 expected cgu_shards=1, got %d", shardsP1)
	}
	// Warm build at -p=4: stdlib hits cache, main package rebuilds across idle CGU slots.
	gotOut, shardsP4 := buildAndRun(4, optlevel.Os, false, false)
	if shardsP4 <= 1 {
		t.Fatalf("-p=4 expected cgu_shards > 1 for large main package, got %d", shardsP4)
	}
	if gotOut != wantOut {
		t.Fatalf("output mismatch: -p=1=%q vs -p=4=%q", wantOut, gotOut)
	}

	// Warm O0+Debug stdlib cache at -p=1, then verify Debug info build shards cleanly at -p=4.
	_, _ = buildAndRun(1, optlevel.O0, true, false)
	gotDbgOut, shardsDbg := buildAndRun(4, optlevel.O0, true, false)
	if shardsDbg <= 1 {
		t.Fatalf("-p=4 debug build expected cgu_shards > 1, got %d", shardsDbg)
	}
	if gotDbgOut != wantOut {
		t.Fatalf("debug output mismatch: want=%q got=%q", wantOut, gotDbgOut)
	}
}

func objectDefinedAndUndefinedSymbols(t *testing.T, raw []byte) (defined, undefined map[string]bool) {
	t.Helper()
	defined = make(map[string]bool)
	undefined = make(map[string]bool)
	r := strings.NewReader(string(raw))
	switch {
	case len(raw) >= 4 && string(raw[:4]) == "\x7fELF":
		f, err := elf.NewFile(r)
		if err != nil {
			t.Fatalf("parse ELF: %v", err)
		}
		syms, err := f.Symbols()
		if err != nil {
			t.Fatalf("ELF symbols: %v", err)
		}
		for _, s := range syms {
			if s.Name == "" {
				continue
			}
			if s.Section == elf.SHN_UNDEF {
				undefined[s.Name] = true
			} else {
				defined[s.Name] = true
			}
		}
	case len(raw) >= 4 && (raw[0] == 0xcf && raw[1] == 0xfa || raw[0] == 0xfe && raw[1] == 0xed):
		f, err := macho.NewFile(r)
		if err != nil {
			t.Fatalf("parse Mach-O: %v", err)
		}
		if f.Symtab != nil {
			for _, s := range f.Symtab.Syms {
				name := strings.TrimPrefix(s.Name, "_")
				if name == "" {
					continue
				}
				if s.Sect == 0 {
					undefined[name] = true
				} else {
					defined[name] = true
				}
			}
		}
	default:
		f, err := pe.NewFile(r)
		if err != nil {
			t.Fatalf("parse COFF/PE: %v", err)
		}
		// Only 32-bit x86 COFF prepends a leading underscore to C/external symbols.
		// AMD64 and ARM64 COFF preserve "__llgo_cgu_anchor_*" verbatim.
		stripUnderscore := f.Machine == pe.IMAGE_FILE_MACHINE_I386
		for _, s := range f.Symbols {
			name := s.Name
			if stripUnderscore {
				name = strings.TrimPrefix(name, "_")
			}
			if name == "" {
				continue
			}
			if s.SectionNumber == 0 {
				undefined[name] = true
			} else if s.SectionNumber > 0 {
				defined[name] = true
			}
		}
	}
	return defined, undefined
}

func objectDWARFGlobalNames(t *testing.T, raw []byte) map[string]bool {
	t.Helper()
	var data *dwarf.Data
	var err error
	r := bytes.NewReader(raw)
	switch {
	case len(raw) >= 4 && string(raw[:4]) == "\x7fELF":
		f, openErr := elf.NewFile(r)
		if openErr != nil {
			t.Fatalf("parse ELF: %v", openErr)
		}
		data, err = f.DWARF()
	case len(raw) >= 4 && (raw[0] == 0xcf && raw[1] == 0xfa || raw[0] == 0xfe && raw[1] == 0xed):
		f, openErr := macho.NewFile(r)
		if openErr != nil {
			t.Fatalf("parse Mach-O: %v", openErr)
		}
		data, err = f.DWARF()
	default:
		f, openErr := pe.NewFile(r)
		if openErr != nil {
			t.Fatalf("parse PE: %v", openErr)
		}
		data, err = f.DWARF()
	}
	if err != nil || data == nil {
		return nil
	}
	names := make(map[string]bool)
	reader := data.Reader()
	for {
		entry, readErr := reader.Next()
		if readErr != nil || entry == nil {
			break
		}
		if entry.Tag == dwarf.TagVariable {
			if name, ok := entry.Val(dwarf.AttrName).(string); ok && name != "" {
				names[name] = true
			}
		}
	}
	return names
}

// TestCGUArchiveSelectiveExtraction verifies that a multi-CGU library archive
// (.a) emits a hidden archive anchor in shard 0 referenced by every shard s>=1,
// and that a consumer referencing only a function from a non-zero shard pulls
// shard 0 (package globals & init) into the final link cleanly.
func TestCGUArchiveSelectiveExtraction(t *testing.T) {
	workDir := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(workDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("go.mod", "module example.com/cgulibtest\n\ngo 1.24\n")
	for name, src := range buildLargePureGoMultiFileSource("biglib", false) {
		writeFile(filepath.Join("biglib", name), src)
	}
	// Pure helper in biglib that touches NO globals and NO other functions,
	// placed in separate files so at least one of them lands on shard >= 1.
	for i := range 6 {
		writeFile(filepath.Join("biglib", fmt.Sprintf("leaf_%d.go", i)), fmt.Sprintf(`package biglib

//go:noinline
func IsolatedLeaf%d(x int) int {
	return x*13 + %d
}
`, i, i+1))
	}
	writeFile("main.go", `package main

import (
	"fmt"
	"example.com/cgulibtest/biglib"
)

func main() {
	sum, cnt, inits := biglib.RunAll()
	fmt.Printf("%d %d %d\n", sum, cnt, inits)
}
`)

	cacheDir := t.TempDir()
	t.Setenv("LLGO_CACHE", cacheDir)
	// Warm stdlib cache first with a tiny main so biglib builds with idle CGU slots.
	writeFile("warmup/main.go", "package main\nimport \"fmt\"\nfunc main() { fmt.Println(0) }\n")
	prevDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	warmOut := filepath.Join(t.TempDir(), "warm")
	if runtime.GOOS == "windows" {
		warmOut += ".exe"
	}
	if _, err := Do([]string{"./warmup"}, &Config{
		Goos:             runtime.GOOS,
		Goarch:           runtime.GOARCH,
		Mode:             ModeBuild,
		BuildMode:        BuildModeExe,
		OptLevel:         optlevel.Os,
		OutFile:          warmOut,
		BuildParallelism: 4,
	}); err != nil {
		_ = os.Chdir(prevDir)
		t.Fatalf("warmup build failed: %v", err)
	}

	tracePath := filepath.Join(t.TempDir(), "trace.json")
	outBin := filepath.Join(t.TempDir(), "consumer")
	if runtime.GOOS == "windows" {
		outBin += ".exe"
	}
	pkgs, buildErr := Do([]string{"."}, &Config{
		Goos:             runtime.GOOS,
		Goarch:           runtime.GOARCH,
		Mode:             ModeBuild,
		BuildMode:        BuildModeExe,
		OptLevel:         optlevel.Os,
		OutFile:          outBin,
		BuildParallelism: 4,
		BuildTrace:       tracePath,
	})
	_ = os.Chdir(prevDir)
	if buildErr != nil {
		t.Fatalf("build biglib consumer failed: %v", buildErr)
	}

	shards := readTraceCGUShards(t, tracePath, "example.com/cgulibtest/biglib")
	if shards <= 1 {
		t.Fatalf("expected biglib cgu_shards > 1, got %d", shards)
	}

	// Inspect the cached archive for biglib to verify shard members & anchor relocations.
	var archivePath string
	_ = filepath.WalkDir(cacheDir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".a") && strings.Contains(filepath.ToSlash(path), "biglib") {
			archivePath = path
		}
		return nil
	})
	if archivePath == "" {
		// Fall back to searching any built package archive recorded on pkgs.
		for _, p := range pkgs {
			if p != nil && p.PkgPath == "example.com/cgulibtest/biglib" && p.ArchiveFile != "" {
				archivePath = p.ArchiveFile
			}
		}
	}
	if archivePath == "" {
		t.Fatalf("could not locate biglib archive in %s", cacheDir)
	}

	var objMembers []string
	var shard0Def map[string]bool
	var anchorSym string
	var nonZeroLeaf string
	err = visitArchiveMembers(archivePath, func(name string, data *io.SectionReader) error {
		if name == "" || name == "/" || name == "//" || strings.HasPrefix(name, "__.SYMDEF") || name == packagePCLNMember {
			return nil
		}
		raw, err := io.ReadAll(data)
		if err != nil {
			return err
		}
		objMembers = append(objMembers, name)
		def, undef := objectDefinedAndUndefinedSymbols(t, raw)
		if len(objMembers) == 1 {
			shard0Def = def
			for sym := range def {
				if strings.HasPrefix(sym, "__llgo_cgu_anchor_") {
					anchorSym = sym
				}
			}
		} else {
			if anchorSym == "" {
				t.Fatalf("shard 0 did not define __llgo_cgu_anchor_* symbol")
			}
			if !undef[anchorSym] {
				t.Fatalf("archive member %s does not reference shard 0 anchor %s", name, anchorSym)
			}
			for sym := range def {
				if strings.Contains(sym, "IsolatedLeaf") && !shard0Def[sym] && nonZeroLeaf == "" {
					if idx := strings.LastIndex(sym, "IsolatedLeaf"); idx >= 0 {
						nonZeroLeaf = sym[idx:]
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("visitArchiveMembers(%s): %v", archivePath, err)
	}
	if len(objMembers) != shards {
		t.Fatalf("archive object member count = %d (%v), want %d", len(objMembers), objMembers, shards)
	}
	if anchorSym == "" {
		t.Fatal("shard 0 missing archive anchor symbol")
	}

	// Build a second consumer that calls ONLY a leaf function living on shard >= 1
	// (plus checking biglib's package init ran properly).
	if nonZeroLeaf == "" {
		nonZeroLeaf = "IsolatedLeaf0"
	}
	writeFile("leafonly/main.go", fmt.Sprintf(`package main

import (
	"fmt"
	"example.com/cgulibtest/biglib"
)

func main() {
	v := biglib.%s(10)
	cnt, inits := biglib.State()
	fmt.Printf("%%d %%d %%d\n", v, cnt, inits)
}
`, nonZeroLeaf))

	outLeaf := filepath.Join(t.TempDir(), "leafonly")
	if runtime.GOOS == "windows" {
		outLeaf += ".exe"
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	_, leafErr := Do([]string{"./leafonly"}, &Config{
		Goos:             runtime.GOOS,
		Goarch:           runtime.GOARCH,
		Mode:             ModeBuild,
		BuildMode:        BuildModeExe,
		OptLevel:         optlevel.Os,
		OutFile:          outLeaf,
		BuildParallelism: 4,
	})
	_ = os.Chdir(prevDir)
	if leafErr != nil {
		t.Fatalf("build leafonly consumer failed: %v", leafErr)
	}
	out, err := exec.Command(outLeaf).CombinedOutput()
	if err != nil {
		t.Fatalf("run leafonly consumer failed: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	// State() must reflect both init() functions having run (sharedCounter=15, len(initOrder)=2).
	if !strings.HasSuffix(got, " 15 2") {
		t.Fatalf("leafonly output = %q, expected suffix ' 15 2' proving shard 0 init ran", got)
	}
}

func TestParallelCodegenIneligibleModuleHook(t *testing.T) {
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "go.mod"), []byte("module example.com/cguhook\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, src := range buildLargePureGoMultiFileSource("main", true) {
		if err := os.WriteFile(filepath.Join(workDir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tracePath := filepath.Join(t.TempDir(), "trace.json")
	outBin := filepath.Join(t.TempDir(), "hookapp")
	if runtime.GOOS == "windows" {
		outBin += ".exe"
	}
	hookCalled := false
	prevDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	_, buildErr := Do([]string{"."}, &Config{
		Goos:             runtime.GOOS,
		Goarch:           runtime.GOARCH,
		Mode:             ModeBuild,
		BuildMode:        BuildModeExe,
		OptLevel:         optlevel.Os,
		OutFile:          outBin,
		BuildParallelism: 4,
		BuildTrace:       tracePath,
		ForceRebuild:     true,
		ModuleHook: func(pkg Package) {
			if pkg != nil && pkg.PkgPath == "example.com/cguhook" {
				hookCalled = true
			}
		},
	})
	_ = os.Chdir(prevDir)
	if buildErr != nil {
		t.Fatalf("build with ModuleHook failed: %v", buildErr)
	}
	if !hookCalled {
		t.Fatal("ModuleHook was not invoked")
	}
	if shards := readTraceCGUShards(t, tracePath, "example.com/cguhook"); shards != 1 {
		t.Fatalf("ModuleHook build expected cgu_shards=1, got %d", shards)
	}
}

func TestParallelCodegenRespectsSchedulerBudget(t *testing.T) {
	const limit = 4
	budget := make(chan struct{}, limit)
	var current atomic.Int64
	var peak atomic.Int64

	record := func(delta int64) {
		n := current.Add(delta)
		for {
			prev := peak.Load()
			if n <= prev || peak.CompareAndSwap(prev, n) {
				break
			}
		}
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			budget <- struct{}{}
			record(1)
			defer func() {
				record(-1)
				<-budget
			}()
			extra := acquireCGUExtraSlots(budget, 3)
			if extra > 0 {
				record(int64(extra))
				releaseCGUExtraSlots(budget, extra)
				record(-int64(extra))
			}
		}()
	}
	wg.Wait()
	if got := peak.Load(); got > limit {
		t.Fatalf("peak concurrent workers = %d, exceeds budget %d", got, limit)
	}
	if len(budget) != 0 {
		t.Fatalf("budget leaked %d slots", len(budget))
	}
}

func TestVerifyCGUShardModuleRejectsGlobalCtor(t *testing.T) {
	lc := gllvm.NewContext()
	defer lc.Dispose()
	mod := lc.NewModule("ctor_check")
	defer mod.Dispose()

	i8 := lc.Int8Type()
	i32 := lc.Int32Type()
	ptrTy := gllvm.PointerType(i8, 0)
	voidFnTy := gllvm.FunctionType(lc.VoidType(), nil, false)
	fn := gllvm.AddFunction(mod, "my_ctor", voidFnTy)
	entry := gllvm.AddBasicBlock(fn, "entry")
	b := lc.NewBuilder()
	defer b.Dispose()
	b.SetInsertPointAtEnd(entry)
	b.CreateRetVoid()

	ctorEntryTy := lc.StructType([]gllvm.Type{i32, ptrTy, ptrTy}, false)
	ctorEntry := gllvm.ConstStruct([]gllvm.Value{
		gllvm.ConstInt(i32, 65535, false),
		fn,
		gllvm.ConstNull(ptrTy),
	}, false)
	ctorsInit := gllvm.ConstArray(ctorEntryTy, []gllvm.Value{ctorEntry})
	ctors := gllvm.AddGlobal(mod, ctorsInit.Type(), "llvm.global_ctors")
	ctors.SetInitializer(ctorsInit)
	ctors.SetLinkage(gllvm.AppendingLinkage)

	if err := verifyCGUShardModule(mod, 0, ""); err == nil {
		t.Fatal("expected verifyCGUShardModule to reject active llvm.global_ctors")
	}
}

func TestNormalizeNativeActionBuffersMultiShard(t *testing.T) {
	aPkg := &aPackage{
		Package: &packages.Package{PkgPath: "example.com/p"},
		ObjBuffers: []packageArchiveBuffer{
			{name: "p.0.o"},
			{name: "p.1.o"},
			{name: packagePCLNMember},
		},
	}
	if !normalizeNativeActionBuffers(aPkg, "p") {
		t.Fatal("normalizeNativeActionBuffers returned false")
	}
	if aPkg.ObjBuffers[0].name != "_llgo_.0.o" || aPkg.ObjBuffers[1].name != "_llgo_.1.o" || aPkg.ObjBuffers[2].name != packagePCLNMember {
		t.Fatalf("unexpected normalized names: %+v", aPkg.ObjBuffers)
	}
}

// TestParallelCodegenMainWithCExport verifies that a large pure-Go main package
// containing //export directives falls back to single-module compilation (even
// though preloaded exports are keyed under "main.<Func>" instead of pkgPath).
func TestParallelCodegenMainWithCExport(t *testing.T) {
	workDir := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(workDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("go.mod", "module example.com/cgumainexport\n\ngo 1.24\n")
	for name, src := range buildLargePureGoMultiFileSource("main", true) {
		writeFile(name, src)
	}
	writeFile("export_cb.go", `package main

//export Callback0
func Callback0(x int32) int32 {
	return x + int32(Work00(int(x)))
}
`)

	cacheDir := t.TempDir()
	t.Setenv("LLGO_CACHE", cacheDir)
	buildAndRun := func(parallelism int) (string, int) {
		outBin := filepath.Join(t.TempDir(), fmt.Sprintf("exp_p%d", parallelism))
		if runtime.GOOS == "windows" {
			outBin += ".exe"
		}
		tracePath := filepath.Join(t.TempDir(), "trace.json")
		prevDir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(workDir); err != nil {
			t.Fatal(err)
		}
		_, buildErr := Do([]string{"."}, &Config{
			Goos:             runtime.GOOS,
			Goarch:           runtime.GOARCH,
			Mode:             ModeBuild,
			BuildMode:        BuildModeExe,
			OptLevel:         optlevel.Os,
			OutFile:          outBin,
			BuildParallelism: parallelism,
			BuildTrace:       tracePath,
		})
		_ = os.Chdir(prevDir)
		if buildErr != nil {
			t.Fatalf("build main //export -p=%d failed: %v", parallelism, buildErr)
		}
		out, err := exec.Command(outBin).CombinedOutput()
		if err != nil {
			t.Fatalf("run main //export -p=%d failed: %v\n%s", parallelism, err, out)
		}
		return strings.TrimSpace(string(out)), readTraceCGUShards(t, tracePath, "example.com/cgumainexport")
	}

	wantOut, _ := buildAndRun(1)
	gotOut, shardsP4 := buildAndRun(4)
	if shardsP4 != 1 {
		t.Fatalf("main package with //export expected cgu_shards=1, got %d", shardsP4)
	}
	if gotOut != wantOut {
		t.Fatalf("output mismatch: want=%q got=%q", wantOut, gotOut)
	}
}

// TestParallelCodegenSkipsPythonModuleConsumer verifies that packages importing
// a Python binding package (LLGoPackage = "py.math") are kept single-CGU so
// shard 0's init loads every Python symbol referenced anywhere in the package.
func TestParallelCodegenSkipsPythonModuleConsumer(t *testing.T) {
	pyPkg := types.NewPackage("example.com/pymath", "pymath")
	pyPkg.Scope().Insert(types.NewConst(token.NoPos, pyPkg, "LLGoPackage", types.Typ[types.String], constant.MakeString("py.math")))
	if kind, _ := cl.PkgKindOf(pyPkg); kind != cl.PkgPyModule {
		t.Fatalf("expected PkgPyModule, got %d", kind)
	}

	userTypes := types.NewPackage("example.com/pyuser", "pyuser")
	aPkg := &aPackage{
		Package: &packages.Package{
			ID:         "example.com/pyuser",
			PkgPath:    "example.com/pyuser",
			Name:       "pyuser",
			Types:      userTypes,
			ExportFile: "pyuser.a",
			Imports: map[string]*packages.Package{
				"example.com/pymath": {
					ID:      "example.com/pymath",
					PkgPath: "example.com/pymath",
					Name:    "pymath",
					Types:   pyPkg,
				},
			},
		},
		SSA: &ssa.Package{Pkg: userTypes},
	}
	ctx := &context{
		mode: ModeBuild,
		buildConf: &Config{
			Goos:             runtime.GOOS,
			Goarch:           runtime.GOARCH,
			BuildMode:        BuildModeExe,
			BuildParallelism: 4,
		},
		codegenBudget: make(chan struct{}, 4),
	}
	task := &packageBuildTask{
		pkg:      aPkg,
		kind:     cl.PkgNormal,
		isolated: true,
	}
	if ctx.canShardIsolatedPackage(task) {
		t.Fatal("expected package importing PkgPyModule to be ineligible for CGU sharding")
	}
	// Removing the Python import makes the same task eligible.
	aPkg.Imports = nil
	if !ctx.canShardIsolatedPackage(task) {
		t.Fatal("expected pure-Go package without PkgPyModule import to be eligible for CGU sharding")
	}
}

// TestParallelCodegenNativeArchiveActionCacheHit verifies that a large sharded
// workspace library populates and hits the content-addressed native archive
// action cache when a dependency's non-inlined implementation changes without
// altering the library's lowered LLVM IR.
func TestParallelCodegenNativeArchiveActionCacheHit(t *testing.T) {
	workDir := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(workDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("go.mod", "module example.com/cguaction\n\ngo 1.24\n")
	writeFile("dep/dep.go", `package dep

//go:noinline
func Value(x int) int {
	return x + 10
}
`)
	for name, src := range buildLargePureGoMultiFileSource("biglib", false) {
		writeFile(filepath.Join("biglib", name), src)
	}
	writeFile("biglib/use_dep.go", `package biglib

import "example.com/cguaction/dep"

//go:noinline
func FromDep(x int) int {
	return dep.Value(x)
}
`)
	writeFile("main.go", `package main

import (
	"fmt"
	"example.com/cguaction/biglib"
)

func main() {
	sum, cnt, inits := biglib.RunAll()
	fmt.Printf("%d %d %d %d\n", sum, cnt, inits, biglib.FromDep(5))
}
`)
	cacheDir := t.TempDir()
	oldCacheRoot := cacheRootFunc
	cacheRootFunc = func() string { return cacheDir }
	t.Cleanup(func() { cacheRootFunc = oldCacheRoot })
	t.Setenv("LLGO_BUILD_CACHE", "1")

	runBuild := func(pattern string) (string, string) {
		outBin := filepath.Join(t.TempDir(), "app")
		if runtime.GOOS == "windows" {
			outBin += ".exe"
		}
		tracePath := filepath.Join(t.TempDir(), "trace.json")
		prevDir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(workDir); err != nil {
			t.Fatal(err)
		}
		_, buildErr := Do([]string{pattern}, &Config{
			Goos:             runtime.GOOS,
			Goarch:           runtime.GOARCH,
			Mode:             ModeBuild,
			BuildMode:        BuildModeExe,
			OptLevel:         optlevel.Os,
			OutFile:          outBin,
			BuildParallelism: 4,
			BuildTrace:       tracePath,
		})
		_ = os.Chdir(prevDir)
		if buildErr != nil {
			t.Fatalf("build %s failed: %v", pattern, buildErr)
		}
		out, err := exec.Command(outBin).CombinedOutput()
		if err != nil {
			t.Fatalf("run %s failed: %v\n%s", pattern, err, out)
		}
		return strings.TrimSpace(string(out)), tracePath
	}

	// Build 1 starts from an isolated empty cache at -p=4 with zero borrowable
	// extra slots deterministically forced (simulating a saturated scheduler on
	// a cold build). biglib must still execute its deterministic shard plan
	// serially (workers==1) and publish the sharded native archive action.
	origAcquire := cguAcquireExtraSlots
	t.Cleanup(func() { cguAcquireExtraSlots = origAcquire })
	var zeroSlotCalls atomic.Int64
	cguAcquireExtraSlots = func(budget chan struct{}, maxExtra int) int {
		zeroSlotCalls.Add(1)
		return 0
	}
	out1, trace1 := runBuild(".")
	if zeroSlotCalls.Load() == 0 {
		t.Fatal("expected cold build to query cguAcquireExtraSlots")
	}
	args1 := readTraceBackendArgs(t, trace1, "example.com/cguaction/biglib")
	shards1, _ := args1["cgu_shards"].(float64)
	if shards1 <= 1 {
		t.Fatalf("cold build with zero idle slots expected biglib cgu_shards > 1, got %v (args=%v)", shards1, args1)
	}
	if !strings.HasSuffix(out1, " 15") {
		t.Fatalf("first build output = %q, want suffix ' 15'", out1)
	}

	// Build 2 restores normal idle-slot borrowing and edits dep's export
	// interface (invalidating biglib's frontend fingerprint) while keeping
	// biglib's lowered LLVM IR identical. biglib must borrow > 0 slots yet keep
	// the exact same shard count and hit the sharded native archive action cache.
	var warmBorrowed atomic.Int64
	cguAcquireExtraSlots = func(budget chan struct{}, maxExtra int) int {
		got := origAcquire(budget, maxExtra)
		warmBorrowed.Add(int64(got))
		return got
	}
	writeFile("dep/dep.go", `package dep

//go:noinline
func Value(x int) int {
	return x + 40
}

func UnusedExtra() int { return 99 }
`)
	out2, trace2 := runBuild(".")
	if !strings.HasSuffix(out2, " 45") {
		t.Fatalf("second build output = %q, want suffix ' 45'", out2)
	}
	if warmBorrowed.Load() <= 0 {
		t.Fatal("expected warm build to borrow > 0 idle CGU slots")
	}
	args2 := readTraceBackendArgs(t, trace2, "example.com/cguaction/biglib")
	if hit, _ := args2["native_archive_action_hit"].(bool); !hit {
		t.Fatalf("expected cold-to-warm sharded native_archive_action_hit=true, got args=%v", args2)
	}
	if started, _ := args2["llvm_codegen_started"].(bool); started {
		t.Fatalf("expected llvm_codegen_started=false on native archive action hit, got args=%v", args2)
	}
	if shards2, _ := args2["cgu_shards"].(float64); shards2 != shards1 {
		t.Fatalf("expected matching cgu_shards=%v on warm hit, got %v", shards1, shards2)
	}
}

// TestParallelCodegenDebugPreservesAllGlobals verifies that debug builds of
// sharded packages emit DWARF DW_TAG_variable records for all package globals
// defined in shard 0, even when those globals are only referenced by functions
// living in shards 1..K-1.
func TestParallelCodegenDebugPreservesAllGlobals(t *testing.T) {
	workDir := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(workDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("go.mod", "module example.com/cgudbg\n\ngo 1.24\n")
	for name, src := range buildLargePureGoMultiFileSource("biglib", false) {
		writeFile(filepath.Join("biglib", name), src)
	}
	// Declare 16 distinct package globals across 4 files, each referenced only
	// inside its own file so most live outside shard 0's call graph.
	for fileIdx := range 4 {
		var b strings.Builder
		b.WriteString("package biglib\n\n")
		for j := range 4 {
			idx := fileIdx*4 + j
			fmt.Fprintf(&b, "var DbgGlobal%02d = %d\n", idx, idx+100)
			fmt.Fprintf(&b, "//go:noinline\nfunc UseDbgGlobal%02d(x int) int { DbgGlobal%02d += x; return DbgGlobal%02d }\n\n", idx, idx, idx)
		}
		writeFile(filepath.Join("biglib", fmt.Sprintf("dbg_globals_%d.go", fileIdx)), b.String())
	}
	// Also declare two zero-sized globals sharing zerobase storage where only
	// the alphabetically later variable is referenced.
	writeFile(filepath.Join("biglib", "dbg_zero_aliases.go"), `package biglib

var ReviewAlias00Unused EmptyTag
var ReviewAlias99Used EmptyTag

//go:noinline
func UseZeroAlias() *EmptyTag {
	return &ReviewAlias99Used
}
`)
	var mainSrc strings.Builder
	mainSrc.WriteString("package main\n\nimport (\n\t\"fmt\"\n\t\"example.com/cgudbg/biglib\"\n)\n\nfunc main() {\n\tsum := 0\n")
	for i := range 16 {
		fmt.Fprintf(&mainSrc, "\tsum += biglib.UseDbgGlobal%02d(%d)\n", i, i+1)
	}
	mainSrc.WriteString("\tif biglib.UseZeroAlias() == nil { panic(\"nil\") }\n\t_, _, _ = biglib.RunAll()\n\tfmt.Println(sum)\n}\n")
	writeFile("main.go", mainSrc.String())
	writeFile("warmup/main.go", "package main\nimport \"fmt\"\nfunc main() { fmt.Println(0) }\n")

	cacheDir := t.TempDir()
	t.Setenv("LLGO_CACHE", cacheDir)
	prevDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	warmOut := filepath.Join(t.TempDir(), "warm")
	if runtime.GOOS == "windows" {
		warmOut += ".exe"
	}
	if _, err := Do([]string{"./warmup"}, &Config{
		Goos:                 runtime.GOOS,
		Goarch:               runtime.GOARCH,
		Mode:                 ModeBuild,
		BuildMode:            BuildModeExe,
		OptLevel:             optlevel.O0,
		DebugArtifactMode:    DebugArtifactEmbedded,
		DebugArtifactModeSet: true,
		OutFile:              warmOut,
		BuildParallelism:     4,
	}); err != nil {
		_ = os.Chdir(prevDir)
		t.Fatalf("warmup debug build failed: %v", err)
	}

	tracePath := filepath.Join(t.TempDir(), "trace.json")
	outBin := filepath.Join(t.TempDir(), "dbgapp")
	if runtime.GOOS == "windows" {
		outBin += ".exe"
	}
	pkgs, buildErr := Do([]string{"."}, &Config{
		Goos:                 runtime.GOOS,
		Goarch:               runtime.GOARCH,
		Mode:                 ModeBuild,
		BuildMode:            BuildModeExe,
		OptLevel:             optlevel.O0,
		DebugArtifactMode:    DebugArtifactEmbedded,
		DebugArtifactModeSet: true,
		OutFile:              outBin,
		BuildParallelism:     4,
		BuildTrace:           tracePath,
	})
	_ = os.Chdir(prevDir)
	if buildErr != nil {
		t.Fatalf("debug build failed: %v", buildErr)
	}
	if shards := readTraceCGUShards(t, tracePath, "example.com/cgudbg/biglib"); shards <= 1 {
		t.Fatalf("expected biglib debug build cgu_shards > 1, got %d", shards)
	}

	// Collect all DWARF DW_TAG_variable names from every object member in biglib's archive.
	var archivePath string
	_ = filepath.WalkDir(cacheDir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".a") && strings.Contains(filepath.ToSlash(path), "biglib") {
			archivePath = path
		}
		return nil
	})
	if archivePath == "" {
		for _, p := range pkgs {
			if p != nil && p.PkgPath == "example.com/cgudbg/biglib" && p.ArchiveFile != "" {
				archivePath = p.ArchiveFile
			}
		}
	}
	if archivePath == "" {
		t.Fatalf("could not locate biglib archive in %s", cacheDir)
	}
	foundGlobals := make(map[string]bool)
	err = visitArchiveMembers(archivePath, func(name string, data *io.SectionReader) error {
		if name == "" || name == "/" || name == "//" || strings.HasPrefix(name, "__.SYMDEF") || name == packagePCLNMember {
			return nil
		}
		raw, err := io.ReadAll(data)
		if err != nil {
			return err
		}
		for g := range objectDWARFGlobalNames(t, raw) {
			foundGlobals[g] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("visitArchiveMembers(%s): %v", archivePath, err)
	}
	var missing []string
	for i := range 16 {
		want := fmt.Sprintf("DbgGlobal%02d", i)
		if !foundGlobals[want] {
			missing = append(missing, want)
		}
	}
	for _, want := range []string{"ReviewAlias00Unused", "ReviewAlias99Used"} {
		if !foundGlobals[want] {
			missing = append(missing, want)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("missing DWARF DW_TAG_variable entries for sharded package globals: %v (found %d globals total)", missing, len(foundGlobals))
	}
}
