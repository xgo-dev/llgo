package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/dwarf"
	"debug/elf"
	"debug/macho"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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

// verifyExternalPCLNSidecar checks the documented external .pclntab binary
// container header, section bounds, O(1) build-ID fingerprint kind, and
// trailing SHA-256 checksum.
func verifyExternalPCLNSidecar(t *testing.T, scBytes []byte) {
	t.Helper()
	const (
		headerSize  = 64
		entrySize   = 24
		trailerSize = 32
		fpMachOUUID = 1
		fpELFBuild  = 2
	)
	if len(scBytes) < headerSize+trailerSize {
		t.Fatalf("external sidecar too small: %d bytes", len(scBytes))
	}
	bodyLen := len(scBytes) - trailerSize
	wantSum := sha256.Sum256(scBytes[:bodyLen])
	if !bytes.Equal(wantSum[:], scBytes[bodyLen:]) {
		t.Fatal("external sidecar trailer SHA-256 mismatch")
	}
	if gotMagic := string(scBytes[:8]); gotMagic != "LLGOPCLN" {
		t.Fatalf("external sidecar magic = %q, want LLGOPCLN", gotMagic)
	}
	le := binary.LittleEndian
	if ver := le.Uint32(scBytes[8:12]); ver != 1 {
		t.Fatalf("external sidecar version = %d, want 1", ver)
	}
	flags := le.Uint32(scBytes[12:16])
	wantFPKind := uint32(fpELFBuild)
	if runtime.GOOS == "darwin" {
		wantFPKind = fpMachOUUID
	}
	if gotKind := (flags >> 7) & 3; gotKind != wantFPKind {
		t.Fatalf("external sidecar fingerprint kind = %d, want %d (O(1) build ID)", gotKind, wantFPKind)
	}
	var zeroFP [32]byte
	if bytes.Equal(scBytes[16:48], zeroFP[:]) {
		t.Fatal("external sidecar has all-zero binary fingerprint")
	}
	anchorPC := le.Uint64(scBytes[48:56])
	entryCount := le.Uint32(scBytes[56:60])
	payloadBytes := le.Uint32(scBytes[60:64])
	if anchorPC == 0 || entryCount < 5 {
		t.Fatalf("unexpected external sidecar anchorPC=%#x entries=%d", anchorPC, entryCount)
	}
	wantBody := uint64(headerSize) + uint64(entryCount)*entrySize + uint64(payloadBytes)
	if wantBody != uint64(bodyLen) {
		t.Fatalf("external sidecar body size = %d, want %d", bodyLen, wantBody)
	}
}

func makeStaleSidecar(scBytes []byte) []byte {
	stale := bytes.Clone(scBytes)
	stale[16] ^= 0xff
	bodyLen := len(stale) - 32
	sum := sha256.Sum256(stale[:bodyLen])
	copy(stale[bodyLen:], sum[:])
	return stale
}

// TestE2E_PCLNTabModesAndStripFlags verifies all 3 PCLN packaging modes
// (embedded, external, none) together with Go-compatible -ldflags="-s -w" and
// -ldflags="-s -w=false" / "-w=false -s" in real native compiled executables.
func TestE2E_PCLNTabModesAndStripFlags(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("PCLN packaging mode E2E requires darwin or linux")
	}
	requireClang(t)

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

	wantFullSym := "h=40 init:15 f0=true:main.inlineLeaf:main.go:25 f1=true:main.inlineMid:main.go:29 panic:sym"
	wantNoSymPrefix := "h=40 init:fallback:true:0 "

	runWithDeadline := func(t *testing.T, bin string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		out, err := runBuiltBinaryCombinedOutput(ctx, bin)
		if err != nil {
			t.Fatalf("exec %s failed: %v\n%s", bin, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	// 1-5: run independent PCLN packaging modes in parallel, then compare sizes.
	var embeddedBinSize, noneBinSize atomic.Int64
	t.Run("modes", func(t *testing.T) {
		t.Run("DefaultEmbeddedWithDWARF", func(t *testing.T) {
			t.Parallel()
			bin, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), "app_default"),
				Opt:    "-O2",
			})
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

		t.Run("StrippedEmbedded", func(t *testing.T) {
			t.Parallel()
			bin, _ := llgoBuild(t, buildOpts{
				Dir:        modDir,
				Output:     filepath.Join(t.TempDir(), "app_strip_emb"),
				Opt:        "-O2",
				RawLDFlags: []string{"-s -w"},
				PCLNTab:    "embedded",
			})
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
			embeddedBinSize.Store(st.Size())
		})

		for _, tc := range []struct {
			name string
			flag string
		}{
			{"StripSymPreserveDWARF_s_first", "-s -w=false"},
			{"StripSymPreserveDWARF_w_first", "-w=false -s"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				bin, _ := llgoBuild(t, buildOpts{
					Dir:        modDir,
					Output:     filepath.Join(t.TempDir(), "app_"+tc.name),
					Opt:        "-O2",
					RawLDFlags: []string{tc.flag},
				})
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

		t.Run("StrippedExternalAndSoftFails", func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			bin := filepath.Join(dir, "app_ext")
			sidecar := bin + ".pclntab"

			llgoBuild(t, buildOpts{
				Dir:        modDir,
				Output:     bin,
				Opt:        "-O2",
				RawLDFlags: []string{"-s -w"},
				PCLNTab:    "external",
			})
			if hasPCLNSection(t, bin) {
				t.Fatal("external build unexpectedly embedded .llgo_pcln section in binary")
			}
			if hasDWARFDebugInfo(t, bin, "hiddenHelper") {
				t.Fatal("-s -w external build unexpectedly kept DWARF")
			}

			// Verify sidecar format, O(1) build ID fingerprint kind, and SHA-256 checksum.
			scBytes, err := os.ReadFile(sidecar)
			if err != nil {
				t.Fatalf("missing external sidecar %s: %v", sidecar, err)
			}
			verifyExternalPCLNSidecar(t, scBytes)

			// 4a. Present valid sidecar: exact file:line, inline expansion, init(), and panic stack!
			if got := runWithDeadline(t, bin); got != wantFullSym {
				t.Fatalf("external valid sidecar output = %q, want %q", got, wantFullSym)
			}

			// 4b. Warm L4 cache restore: delete binary & sidecar, rebuild with same config -> both restored!
			_ = os.Remove(bin)
			_ = os.Remove(sidecar)
			_, warmStderr := llgoBuild(t, buildOpts{
				Dir:        modDir,
				Output:     bin,
				Opt:        "-O2",
				RawLDFlags: []string{"-s -w"},
				PCLNTab:    "external",
				Verbose:    true,
			})
			if !strings.Contains(warmStderr, "relinked=false") {
				t.Fatalf("expected L4 cache hit (relinked=false) on warm external rebuild:\n%s", warmStderr)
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

			// 4e. Stale sidecar (valid checksum, wrong binary fingerprint) -> clean soft-fail!
			if err := os.WriteFile(sidecar, makeStaleSidecar(scBytes), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := runWithDeadline(t, bin); !strings.HasPrefix(got, wantNoSymPrefix) {
				t.Fatalf("stale sidecar soft-fail output = %q, want prefix %q", got, wantNoSymPrefix)
			}

			// 4f. Missing sidecar -> clean soft-fail!
			if err := os.Remove(sidecar); err != nil {
				t.Fatal(err)
			}
			if got := runWithDeadline(t, bin); !strings.HasPrefix(got, wantNoSymPrefix) {
				t.Fatalf("missing sidecar soft-fail output = %q, want prefix %q", got, wantNoSymPrefix)
			}

			// 4g. FIFO at sidecar path -> must NOT hang, soft-fails immediately!
			if err := makeTestFIFO(sidecar); err == nil {
				if got := runWithDeadline(t, bin); !strings.HasPrefix(got, wantNoSymPrefix) {
					t.Fatalf("FIFO sidecar soft-fail output = %q, want prefix %q", got, wantNoSymPrefix)
				}
				_ = os.Remove(sidecar)
			}

			// 4h. Unstripped external build exercises native LC_SYMTAB / ELF .symtab path.
			binUnstripped, _ := llgoBuild(t, buildOpts{
				Dir:     modDir,
				Output:  filepath.Join(t.TempDir(), "app_ext_unstripped"),
				Opt:     "-O2",
				PCLNTab: "external",
			})
			if hasPCLNSection(t, binUnstripped) {
				t.Fatal("unstripped external build unexpectedly embedded .llgo_pcln")
			}
			if got := runWithDeadline(t, binUnstripped); got != wantFullSym {
				t.Fatalf("unstripped external output = %q, want %q", got, wantFullSym)
			}

			// 4i. Rebuilding same output path in embedded mode removes stale sidecar!
			if err := os.WriteFile(sidecar, scBytes, 0o644); err != nil {
				t.Fatal(err)
			}
			llgoBuild(t, buildOpts{
				Dir:        modDir,
				Output:     bin,
				Opt:        "-O2",
				RawLDFlags: []string{"-s -w"},
				PCLNTab:    "embedded",
			})
			if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
				t.Fatalf("embedded rebuild did not remove stale sidecar %s", sidecar)
			}
		})

		t.Run("StrippedNone", func(t *testing.T) {
			t.Parallel()
			bin, _ := llgoBuild(t, buildOpts{
				Dir:        modDir,
				Output:     filepath.Join(t.TempDir(), "app_none"),
				Opt:        "-O2",
				RawLDFlags: []string{"-s -w"},
				PCLNTab:    "none",
			})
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
			noneBinSize.Store(st.Size())
		})
	})

	if emb, none := embeddedBinSize.Load(), noneBinSize.Load(); emb > 0 && none > 0 && none >= emb {
		t.Fatalf("expected -pclntab=none (%d B) < -pclntab=embedded (%d B)", none, emb)
	}
}
