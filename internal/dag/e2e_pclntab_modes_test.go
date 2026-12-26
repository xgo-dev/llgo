package dag_test

import (
	"bytes"
	"context"
	"debug/dwarf"
	"debug/elf"
	"debug/macho"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/internal/objpcln"
)

func hasPCLNSection(t *testing.T, binPath string) bool {
	t.Helper()
	if mf, err := macho.Open(binPath); err == nil {
		defer mf.Close()
		return mf.Section("__llgo_pcln") != nil || mf.Section("__llgo_pcln_data") != nil
	}
	if ef, err := elf.Open(binPath); err == nil {
		defer ef.Close()
		for _, s := range ef.Sections {
			if s.Name == "llgo_pcln" || strings.HasPrefix(s.Name, ".rodata.llgo_pcln") {
				return true
			}
		}
		return false
	}
	t.Fatalf("unsupported binary format: %s", binPath)
	return false
}

func dwarfContainsFunc(dw *dwarf.Data, wantFunc string) bool {
	if dw == nil {
		return false
	}
	r := dw.Reader()
	for {
		e, err := r.Next()
		if err != nil || e == nil {
			break
		}
		if n, ok := e.Val(dwarf.AttrName).(string); ok && strings.Contains(n, wantFunc) {
			return true
		}
		if n, ok := e.Val(dwarf.AttrLinkageName).(string); ok && strings.Contains(n, wantFunc) {
			return true
		}
	}
	return false
}

func hasDWARFDebugInfo(t *testing.T, binPath, wantFunc string) bool {
	t.Helper()
	if runtime.GOOS == "darwin" {
		dsymutil, err := exec.LookPath("dsymutil")
		if err != nil {
			t.Skipf("dsymutil not found; skipping DWARF verification: %v", err)
		}
		dsymPath := binPath + ".dSYM"
		_ = os.RemoveAll(dsymPath)
		out, err := exec.Command(dsymutil, binPath, "-o", dsymPath).CombinedOutput()
		if err != nil || strings.Contains(string(out), "no debug symbols in executable") {
			return false
		}
		if _, stErr := os.Stat(dsymPath); stErr != nil {
			return false
		}
		defer os.RemoveAll(dsymPath)
		dsymMacho := filepath.Join(dsymPath, "Contents", "Resources", "DWARF", filepath.Base(binPath))
		mf, err := macho.Open(dsymMacho)
		if err != nil {
			return false
		}
		defer mf.Close()
		dw, err := mf.DWARF()
		if err != nil {
			return false
		}
		return dwarfContainsFunc(dw, wantFunc)
	}
	ef, err := elf.Open(binPath)
	if err != nil {
		t.Fatalf("elf.Open(%s): %v", binPath, err)
	}
	defer ef.Close()
	if ef.Section(".debug_info") == nil {
		return false
	}
	dw, err := ef.DWARF()
	if err != nil {
		return false
	}
	return dwarfContainsFunc(dw, wantFunc)
}

func hasLocalSymbol(t *testing.T, binPath, substr string) bool {
	t.Helper()
	if mf, err := macho.Open(binPath); err == nil {
		defer mf.Close()
		if mf.Symtab == nil {
			return false
		}
		for _, s := range mf.Symtab.Syms {
			if s.Type&0xe0 == 0 && strings.Contains(s.Name, substr) {
				return true
			}
		}
		return false
	}
	if ef, err := elf.Open(binPath); err == nil {
		defer ef.Close()
		syms, err := ef.Symbols()
		if err != nil {
			return false
		}
		for _, s := range syms {
			if strings.Contains(s.Name, substr) {
				return true
			}
		}
		return false
	}
	return false
}

// TestE2E_PCLNTabModesAndStripFlags verifies all 3 PCLN packaging modes
// (embedded, external, none) together with Go-compatible -ldflags="-s -w" and
// -ldflags="-s -w=false" / "-w=false -s" in real native compiled executables.
func TestE2E_PCLNTabModesAndStripFlags(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)
	if spec.GOOS != "darwin" && spec.GOOS != "linux" {
		t.Skip("PCLN packaging mode E2E requires darwin or linux")
	}

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/pclnmodes\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
)

var initFrame string

var _ = captureInit() // line 12

func captureInit() int {
	_, f, l, ok := runtime.Caller(0) // line 15
	if ok && strings.HasSuffix(f, "main.go") && l == 15 {
		initFrame = fmt.Sprintf("init:%d", l)
	} else {
		initFrame = fmt.Sprintf("init:fallback:%v:%d", ok, l)
	}
	return 1
}

func inlineLeaf(skip int) (uintptr, string, int, bool) {
	return runtime.Caller(skip) // line 25
}

func inlineMid(skip int) (uintptr, string, int, bool) {
	return inlineLeaf(skip) // line 29
}

//go:noinline
func hiddenHelper(x int) int {
	return x*3 + 1
}

//go:noinline
func probeCaller() string {
	pc0, f0, l0, ok0 := inlineMid(0) // line 39
	pc1, f1, l1, ok1 := inlineMid(1) // line 40
	fn0 := runtime.FuncForPC(pc0)
	fn1 := runtime.FuncForPC(pc1)
	name0, name1 := "", ""
	if fn0 != nil {
		name0 = fn0.Name()
	}
	if fn1 != nil {
		name1 = fn1.Name()
	}
	var panicInfo string
	func() {
		defer func() {
			if recover() != nil {
				stk := string(debug.Stack())
				if strings.Contains(stk, "main.probeCaller") {
					panicInfo = "panic:sym"
				} else {
					panicInfo = "panic:nosym"
				}
			}
		}()
		panic("boom")
	}()
	return fmt.Sprintf("h=%d %s f0=%v:%s:%s:%d f1=%v:%s:%s:%d %s",
		hiddenHelper(13), initFrame,
		ok0, name0, filepathBase(f0), l0,
		ok1, name1, filepathBase(f1), l1,
		panicInfo)
}

func filepathBase(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

func main() {
	fmt.Println(probeCaller())
}
`)

	drv, err := dag.NewDriver(dag.DriverConfig{
		Backend:  be,
		CacheDir: sharedE2ECache(t),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	wantFullSym := "h=40 init:15 f0=true:main.inlineLeaf:main.go:25 f1=true:main.inlineMid:main.go:29 panic:sym"
	wantNoSymPrefix := "h=40 init:fallback:true:0 "

	runWithDeadline := func(t *testing.T, bin string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			t.Fatalf("exec %s failed: %v\n%s", bin, err, out.String())
		}
		return strings.TrimSpace(out.String())
	}

	// 1. Default build: embedded PCLN + DWARF preserved by default.
	var embeddedBinSize int64
	t.Run("DefaultEmbeddedWithDWARF", func(t *testing.T) {
		bin := filepath.Join(t.TempDir(), "app_default")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir: modDir, Target: spec, Mode: build.ModeExe, OptLevel: build.OptO2, OutputPath: bin,
		}, "."); err != nil {
			t.Fatalf("Build(default): %v", err)
		}
		if got := runWithDeadline(t, bin); got != wantFullSym {
			t.Fatalf("output = %q, want %q", got, wantFullSym)
		}
		if !hasPCLNSection(t, bin) {
			t.Fatal("default embedded build missing .llgo_pcln section")
		}
		if _, err := os.Stat(bin + ".pclntab"); !os.IsNotExist(err) {
			t.Fatalf("default embedded build unexpectedly wrote .pclntab: %v", err)
		}
		if !hasDWARFDebugInfo(t, bin, "hiddenHelper") {
			t.Fatal("default native build did not preserve DWARF debug info for hiddenHelper")
		}
		if hasLocalSymbol(t, bin, "rtLoadExternalPCLN") {
			t.Fatal("embedded build failed to dead-strip rtLoadExternalPCLN")
		}
	})

	// 2. -ldflags="-s -w" + -pclntab=embedded: DWARF & symtab stripped, symbolization still exact.
	t.Run("StrippedEmbedded", func(t *testing.T) {
		bin := filepath.Join(t.TempDir(), "app_strip_emb")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir: modDir, Target: spec, Mode: build.ModeExe, OptLevel: build.OptO2,
			LDFlags: []string{"-s -w"}, PCLNMode: build.PCLNEmbedded, OutputPath: bin,
		}, "."); err != nil {
			t.Fatalf("Build(-s -w embedded): %v", err)
		}
		if got := runWithDeadline(t, bin); got != wantFullSym {
			t.Fatalf("output = %q, want %q", got, wantFullSym)
		}
		if !hasPCLNSection(t, bin) {
			t.Fatal("-s -w embedded build missing .llgo_pcln section")
		}
		if hasDWARFDebugInfo(t, bin, "hiddenHelper") {
			t.Fatal("-s -w build unexpectedly kept DWARF debug info")
		}
		if hasLocalSymbol(t, bin, "hiddenHelper") {
			t.Fatal("-s -w build unexpectedly kept hiddenHelper in symtab")
		}
		st, err := os.Stat(bin)
		if err != nil {
			t.Fatal(err)
		}
		embeddedBinSize = st.Size()
	})

	// 3. -ldflags="-s -w=false" and "-w=false -s": symtab stripped, DWARF explicitly preserved!
	for _, tc := range []struct {
		name string
		flag string
	}{
		{"StripSymPreserveDWARF_s_first", "-s -w=false"},
		{"StripSymPreserveDWARF_w_first", "-w=false -s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "app_"+tc.name)
			if _, err := drv.Build(context.Background(), build.Config{
				Dir: modDir, Target: spec, Mode: build.ModeExe, OptLevel: build.OptO2,
				LDFlags: []string{tc.flag}, OutputPath: bin,
			}, "."); err != nil {
				t.Fatalf("Build(%q): %v", tc.flag, err)
			}
			if got := runWithDeadline(t, bin); got != wantFullSym {
				t.Fatalf("output = %q, want %q", got, wantFullSym)
			}
			if !hasDWARFDebugInfo(t, bin, "hiddenHelper") {
				t.Fatalf("%q must preserve DWARF debug info", tc.flag)
			}
			if runtime.GOOS == "darwin" && hasLocalSymbol(t, bin, "hiddenHelper") {
				t.Fatalf("%q on darwin must strip hiddenHelper from normal symtab", tc.flag)
			}
		})
	}

	// 4. -ldflags="-s -w" + -pclntab=external: no .llgo_pcln in binary, sidecar works + soft-fail modes!
	t.Run("StrippedExternalAndSoftFails", func(t *testing.T) {
		dir := t.TempDir()
		bin := filepath.Join(dir, "app_ext")
		sidecar := bin + ".pclntab"

		if _, err := drv.Build(context.Background(), build.Config{
			Dir: modDir, Target: spec, Mode: build.ModeExe, OptLevel: build.OptO2,
			LDFlags: []string{"-s -w"}, PCLNMode: build.PCLNExternal, OutputPath: bin,
		}, "."); err != nil {
			t.Fatalf("Build(-s -w external): %v", err)
		}
		if hasPCLNSection(t, bin) {
			t.Fatal("external build unexpectedly embedded .llgo_pcln section in binary")
		}
		if hasDWARFDebugInfo(t, bin, "hiddenHelper") {
			t.Fatal("-s -w external build unexpectedly kept DWARF")
		}

		// Verify sidecar format & binary fingerprint independently via objpcln.
		binBytes, err := os.ReadFile(bin)
		if err != nil {
			t.Fatal(err)
		}
		scBytes, err := os.ReadFile(sidecar)
		if err != nil {
			t.Fatalf("missing external sidecar %s: %v", sidecar, err)
		}
		hdr, entries, _, err := objpcln.ParseAndVerifyExternalPCLN(scBytes, binBytes)
		if err != nil {
			t.Fatalf("ParseAndVerifyExternalPCLN: %v", err)
		}
		if hdr.AnchorPC == 0 || len(entries) < 5 {
			t.Fatalf("unexpected external sidecar header=%+v entries=%d", hdr, len(entries))
		}
		wantFPKind := objpcln.ExternalFPELFBuildID
		if spec.GOOS == "darwin" {
			wantFPKind = objpcln.ExternalFPMachOUUID
		}
		if gotKind := objpcln.ExternalFingerprintKind(hdr.Flags); gotKind != wantFPKind {
			t.Fatalf("external sidecar fingerprint kind = %d, want %d (O(1) build ID)", gotKind, wantFPKind)
		}

		// 4a. Present valid sidecar: exact file:line, inline expansion, init(), and panic stack!
		if got := runWithDeadline(t, bin); got != wantFullSym {
			t.Fatalf("external valid sidecar output = %q, want %q", got, wantFullSym)
		}

		// 4b. Warm L4 cache restore: delete binary & sidecar, rebuild with same config -> both restored!
		_ = os.Remove(bin)
		_ = os.Remove(sidecar)
		_, mWarm, err := drv.BuildWithMetrics(context.Background(), build.Config{
			Dir: modDir, Target: spec, Mode: build.ModeExe, OptLevel: build.OptO2,
			LDFlags: []string{"-s -w"}, PCLNMode: build.PCLNExternal, OutputPath: bin,
		}, ".")
		if err != nil {
			t.Fatalf("warm external rebuild: %v", err)
		}
		if mWarm.Relinked {
			t.Fatal("expected L4 cache hit (Relinked=false) on warm external rebuild")
		}
		if got := runWithDeadline(t, bin); got != wantFullSym {
			t.Fatalf("warm-restored external output = %q, want %q", got, wantFullSym)
		}

		// 4c. World-writable sidecar -> rejected cleanly (soft-fail without crash)!
		if err := os.Chmod(sidecar, 0o666); err != nil {
			t.Fatal(err)
		}
		if got := runWithDeadline(t, bin); !strings.HasPrefix(got, wantNoSymPrefix) {
			t.Fatalf("world-writable sidecar soft-fail output = %q, want prefix %q", got, wantNoSymPrefix)
		}
		if err := os.Chmod(sidecar, 0o644); err != nil {
			t.Fatal(err)
		}

		// 4d. Corrupt sidecar -> clean soft-fail without crash!
		corrupt := bytes.Clone(scBytes)
		corrupt[len(corrupt)-1] ^= 0xff
		if err := os.WriteFile(sidecar, corrupt, 0o644); err != nil {
			t.Fatal(err)
		}
		if got := runWithDeadline(t, bin); !strings.HasPrefix(got, wantNoSymPrefix) {
			t.Fatalf("corrupt sidecar soft-fail output = %q, want prefix %q", got, wantNoSymPrefix)
		}

		// 4d. Stale sidecar (valid checksum, wrong binary fingerprint) -> clean soft-fail!
		stale, err := objpcln.BuildExternalPCLNWithFingerprint([32]byte{0xde, 0xad}, nil, nil, objpcln.ExternalOptions{
			GOOS: spec.GOOS, GOARCH: spec.GOARCH, PtrSize: 8,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sidecar, stale, 0o644); err != nil {
			t.Fatal(err)
		}
		if got := runWithDeadline(t, bin); !strings.HasPrefix(got, wantNoSymPrefix) {
			t.Fatalf("stale sidecar soft-fail output = %q, want prefix %q", got, wantNoSymPrefix)
		}

		// 4e. Missing sidecar -> clean soft-fail!
		if err := os.Remove(sidecar); err != nil {
			t.Fatal(err)
		}
		if got := runWithDeadline(t, bin); !strings.HasPrefix(got, wantNoSymPrefix) {
			t.Fatalf("missing sidecar soft-fail output = %q, want prefix %q", got, wantNoSymPrefix)
		}

		// 4f. FIFO at sidecar path -> must NOT hang, soft-fails immediately!
		if err := makeTestFIFO(sidecar); err == nil {
			if got := runWithDeadline(t, bin); !strings.HasPrefix(got, wantNoSymPrefix) {
				t.Fatalf("FIFO sidecar soft-fail output = %q, want prefix %q", got, wantNoSymPrefix)
			}
			_ = os.Remove(sidecar)
		}

		// 4g. Unstripped external build exercises native LC_SYMTAB / ELF .symtab path.
		binUnstripped := filepath.Join(t.TempDir(), "app_ext_unstripped")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir: modDir, Target: spec, Mode: build.ModeExe, OptLevel: build.OptO2,
			PCLNMode: build.PCLNExternal, OutputPath: binUnstripped,
		}, "."); err != nil {
			t.Fatalf("Build(unstripped external): %v", err)
		}
		if hasPCLNSection(t, binUnstripped) {
			t.Fatal("unstripped external build unexpectedly embedded .llgo_pcln")
		}
		if got := runWithDeadline(t, binUnstripped); got != wantFullSym {
			t.Fatalf("unstripped external output = %q, want %q", got, wantFullSym)
		}

		// 4h. Rebuilding same output path in embedded mode removes stale sidecar!
		if err := os.WriteFile(sidecar, scBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := drv.Build(context.Background(), build.Config{
			Dir: modDir, Target: spec, Mode: build.ModeExe, OptLevel: build.OptO2,
			LDFlags: []string{"-s -w"}, PCLNMode: build.PCLNEmbedded, OutputPath: bin,
		}, "."); err != nil {
			t.Fatalf("rebuild embedded over external: %v", err)
		}
		if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
			t.Fatalf("embedded rebuild did not remove stale sidecar %s", sidecar)
		}
	})

	// 5. -pclntab=none: no .llgo_pcln, no sidecar, no external loader, smaller than embedded!
	t.Run("StrippedNone", func(t *testing.T) {
		bin := filepath.Join(t.TempDir(), "app_none")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir: modDir, Target: spec, Mode: build.ModeExe, OptLevel: build.OptO2,
			LDFlags: []string{"-s -w"}, PCLNMode: build.PCLNNone, OutputPath: bin,
		}, "."); err != nil {
			t.Fatalf("Build(-s -w none): %v", err)
		}
		if got := runWithDeadline(t, bin); !strings.HasPrefix(got, wantNoSymPrefix) {
			t.Fatalf("-pclntab=none output = %q, want prefix %q", got, wantNoSymPrefix)
		}
		if hasPCLNSection(t, bin) {
			t.Fatal("-pclntab=none unexpectedly embedded .llgo_pcln section")
		}
		if _, err := os.Stat(bin + ".pclntab"); !os.IsNotExist(err) {
			t.Fatal("-pclntab=none unexpectedly wrote .pclntab sidecar")
		}
		if hasLocalSymbol(t, bin, "rtLoadExternalPCLN") {
			t.Fatal("-pclntab=none failed to dead-strip rtLoadExternalPCLN")
		}
		st, err := os.Stat(bin)
		if err != nil {
			t.Fatal(err)
		}
		if embeddedBinSize > 0 && st.Size() >= embeddedBinSize {
			t.Fatalf("expected -pclntab=none (%d B) < -pclntab=embedded (%d B)", st.Size(), embeddedBinSize)
		}
	})
}
