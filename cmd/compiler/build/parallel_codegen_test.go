// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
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

	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	gllvm "github.com/xgo-dev/llvm"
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

func readTraceCGUShards(t *testing.T, tracePath, pkgPath string) int {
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
		if v, ok := ev.Args["cgu_shards"].(float64); ok {
			return int(v)
		}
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
		for _, s := range f.Symbols {
			name := strings.TrimPrefix(s.Name, "_")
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
