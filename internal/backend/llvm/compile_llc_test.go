package llvm

import (
	"bytes"
	"debug/elf"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestBuildLLCArgsRequiresValidCC1OnMachOAndELF(t *testing.T) {
	linuxArm64, err := resolveTarget(&target.Spec{GOOS: "linux", GOARCH: "arm64"}, 8)
	if err != nil {
		t.Fatal(err)
	}
	linuxStatic, err := resolveTarget(&target.Spec{GOOS: "linux", GOARCH: "arm64", RelocationModel: "static"}, 8)
	if err != nil {
		t.Fatal(err)
	}
	darwinArm64, err := resolveTarget(&target.Spec{GOOS: "darwin", GOARCH: "arm64"}, 8)
	if err != nil {
		t.Fatal(err)
	}
	winAmd64, err := resolveTarget(&target.Spec{GOOS: "windows", GOARCH: "amd64"}, 8)
	if err != nil {
		t.Fatal(err)
	}

	opts := backend.Options{OptLevel: backend.OptO0, EmitObject: true}

	if _, ok := buildLLCArgs(linuxArm64, opts, cc1Template{}, "/tmp/out.o"); ok {
		t.Fatal("buildLLCArgs(linux/arm64, invalid cc1) must return false instead of defaulting llc to static relocation model")
	}
	if _, ok := buildLLCArgs(linuxStatic, opts, cc1Template{}, "/tmp/out.o"); ok {
		t.Fatal("buildLLCArgs(linux/arm64 explicit static, invalid cc1) must require valid cc1 probe")
	}
	if _, ok := buildLLCArgs(darwinArm64, opts, cc1Template{}, "/tmp/out.o"); ok {
		t.Fatal("buildLLCArgs(darwin/arm64, invalid cc1) must return false")
	}

	// Valid ELF cc1 template without -mrelocation-model and empty rt.relocModel
	// must fail closed rather than letting llc guess static.
	noRelocCC1 := cc1Template{
		Exe:   "/usr/bin/clang",
		Args:  []string{"-cc1", "-triple", "aarch64-unknown-linux-gnu", "-o", cc1OutSentinel, "-x", "ir", "-"},
		Valid: true,
	}
	if _, ok := buildLLCArgs(linuxArm64, opts, noRelocCC1, "/tmp/out.o"); ok {
		t.Fatal("buildLLCArgs(linux/arm64, cc1 missing -mrelocation-model) must return false")
	}

	picCC1 := cc1Template{
		Exe:   "/usr/bin/clang",
		Args:  []string{"-cc1", "-triple", "aarch64-unknown-linux-gnu", "-mrelocation-model", "pic", "-debugger-tuning=gdb", "-o", cc1OutSentinel, "-x", "ir", "-"},
		Valid: true,
	}
	gotArgs, ok := buildLLCArgs(linuxArm64, opts, picCC1, "/tmp/out.o")
	if !ok {
		t.Fatal("buildLLCArgs(linux/arm64, valid PIC cc1) returned false")
	}
	if !slices.Contains(gotArgs, "-relocation-model=pic") {
		t.Fatalf("buildLLCArgs missing -relocation-model=pic: %v", gotArgs)
	}
	if !slices.Contains(gotArgs, "-debugger-tune=gdb") {
		t.Fatalf("buildLLCArgs missing -debugger-tune=gdb: %v", gotArgs)
	}

	// Windows COFF does not use direct -cc1 on Windows hosts and remains eligible
	// using rt.triple directly.
	winArgs, ok := buildLLCArgs(winAmd64, opts, cc1Template{}, "/tmp/out.obj")
	if !ok {
		t.Fatal("buildLLCArgs(windows/amd64, invalid cc1) returned false")
	}
	if !slices.Contains(winArgs, "-mtriple="+winAmd64.triple) {
		t.Fatalf("buildLLCArgs(windows/amd64) = %v, want -mtriple=%s", winArgs, winAmd64.triple)
	}
}

func TestConcurrentDirectLLCO0WaitsForCC1ProbeAndPreservesELFRelocModel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("direct -cc1 probe is Unix-only")
	}

	// Clear process-wide probe cache so the first concurrent -O0 burst forces a
	// fresh clang -### probe under high contention.
	memClangProbeMu.Lock()
	clear(memClangProbes)
	memClangProbeMu.Unlock()

	cacheDir := t.TempDir()
	tmpDir := t.TempDir()
	b, err := New(Config{TempDir: tmpDir, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer b.Close()
	if b.ClangPath() == "" {
		t.Skip("clang not found on PATH")
	}
	if b.llcPath == "" {
		t.Skip("sibling llc unavailable")
	}

	spec := &target.Spec{GOOS: "linux", GOARCH: "arm64"}
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		spec = &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	}
	rt, err := resolveTarget(spec, 8)
	if err != nil {
		t.Fatal(err)
	}
	opts := backend.Options{
		Target:     spec,
		OptLevel:   backend.OptO0,
		EmitObject: true,
	}
	baseArgs, err := b.buildClangBaseArgs(rt, opts)
	if err != nil {
		t.Fatal(err)
	}
	probe := b.probeCC1Template(baseArgs, false, false)
	if !probe.Valid {
		t.Fatalf("probeCC1Template(%v) returned Valid=false", baseArgs)
	}
	wantReloc := extractCC1ValueFlag(probe.Args, "-mrelocation-model")
	if wantReloc == "" {
		t.Fatalf("probeCC1Template missing -mrelocation-model in %v", probe.Args)
	}

	// Build a CGU mirroring read-only RTTI descriptors (constant global with an
	// absolute pointer relocation to an external symbol): under PIC, ELF MUST
	// place this symbol in writable .data.rel.ro*, never read-only .rodata*.
	cgu := lir.NewCGU("example.com/llcpic", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:     "rtti.type.func.llcpic",
		Linkage: lir.LinkOnceODR,
		TypeID:  ptrT,
		Const:   true,
		Align:   8,
		Data:    make([]byte, 8),
		Relocs: []lir.Reloc{
			{Offset: 0, Sym: "rtti.gcdata.01", Kind: lir.RelocAbsPtr},
		},
	})
	if !b.canUseDirectLLC(cgu, rt, opts) {
		t.Fatalf("expected canUseDirectLLC=true with sibling llc %q for %s", b.llcPath, rt.triple)
	}

	// 1. Concurrent syncProbe callers must singleflight and all observe Valid=true.
	const workers = 16
	t.Run("SyncProbeSingleflight", func(t *testing.T) {
		b.cc1Mu.Lock()
		clear(b.cc1Cache)
		b.cc1Mu.Unlock()

		startSync := make(chan struct{})
		var wg sync.WaitGroup
		syncResults := make([]cc1Template, workers)
		syncOKs := make([]bool, workers)
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startSync
				syncResults[idx], syncOKs[idx] = b.lookupOrProbeCC1WithSync(baseArgs, false, false, true)
			}(i)
		}
		close(startSync)
		wg.Wait()
		for i := range workers {
			if !syncOKs[i] || !syncResults[i].Valid {
				t.Fatalf("worker %d: lookupOrProbeCC1WithSync(syncProbe=true) returned ok=%v valid=%v", i, syncOKs[i], syncResults[i].Valid)
			}
		}
	})

	// 2. Concurrent -O0 CompileCGU on a cold cc1Cache must use direct llc with
	//    the probed relocation model and never emit non-PIC .rodata relocations
	//    when clang defaults to PIC/PIE.
	t.Run("ConcurrentCompileCGU", func(t *testing.T) {
		b.cc1Mu.Lock()
		clear(b.cc1Cache)
		b.cc1Mu.Unlock()

		startCompile := make(chan struct{})
		var wg sync.WaitGroup
		objs := make([][]byte, workers)
		errs := make([]error, workers)
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startCompile
				out, cerr := b.CompileCGU(cgu, opts)
				errs[idx] = cerr
				if cerr == nil {
					objs[idx] = out.Object
				}
			}(i)
		}
		close(startCompile)
		wg.Wait()

		llcArgs, ok := b.lookupLLCArgs(baseArgs, rt, opts, "/tmp/out.o")
		if !ok || !slices.Contains(llcArgs, "-relocation-model="+wantReloc) {
			t.Fatalf("lookupLLCArgs = (%v, %v), want ok=true with -relocation-model=%s", llcArgs, ok, wantReloc)
		}

		for i := range workers {
			if errs[i] != nil {
				t.Fatalf("worker %d CompileCGU failed: %v", i, errs[i])
			}
			ef, err := elf.NewFile(bytes.NewReader(objs[i]))
			if err != nil {
				t.Fatalf("worker %d elf.NewFile: %v", i, err)
			}
			found := false
			for _, sec := range ef.Sections {
				if strings.Contains(sec.Name, "rtti.type.func.llcpic") && sec.Type == elf.SHT_PROGBITS {
					found = true
					if wantReloc == "pic" && (strings.HasPrefix(sec.Name, ".rodata") || sec.Flags&elf.SHF_WRITE == 0) {
						t.Fatalf("worker %d emitted non-PIC read-only section %q (flags=%v) for relocated constant global under -mrelocation-model pic", i, sec.Name, sec.Flags)
					}
				}
			}
			_ = ef.Close()
			if !found {
				t.Fatalf("worker %d missing rtti.type.func.llcpic section", i)
			}
		}
	})
}

func TestResolveClangProbeRediscoversNewlyInstalledSiblingLLC(t *testing.T) {
	memClangProbeMu.Lock()
	clear(memClangProbes)
	memClangProbeMu.Unlock()

	cacheDir := t.TempDir()
	b0, err := New(Config{TempDir: t.TempDir(), CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("New(0): %v", err)
	}
	defer b0.Close()
	if b0.ClangPath() == "" || b0.llcPath == "" || !b0.clangIDValid {
		t.Skip("sibling llc not installed alongside cacheable clang binary")
	}

	// Simulate a warm cache written before llc was installed (LLCChecked=true,
	// LLCPath=""). A fresh Backend must re-probe sibling llc via stat so warm
	// PR caches and cold builds never diverge onto different -O0 backends.
	saveDiskClangProbe(clangProbeRecord{
		Identity:   b0.clangID,
		Version:    b0.clangVersion,
		LLCChecked: true,
	}, cacheDir)

	memClangProbeMu.Lock()
	clear(memClangProbes)
	memClangProbeMu.Unlock()

	b1, err := New(Config{TempDir: t.TempDir(), CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("New(1): %v", err)
	}
	defer b1.Close()
	if b1.llcPath != b0.llcPath {
		t.Fatalf("b1.llcPath = %q, want rediscovered %q", b1.llcPath, b0.llcPath)
	}
}
