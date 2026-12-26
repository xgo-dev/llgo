package e2e

import (
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func findLLVMSymbolizer(clangPath string) string {
	if clangPath != "" {
		cand := filepath.Join(filepath.Dir(clangPath), "llvm-symbolizer")
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	if p, err := exec.LookPath("llvm-symbolizer"); err == nil {
		return p
	}
	return ""
}

func tsanSymbolizerEnv(clangPath string) []string {
	sym := findLLVMSymbolizer(clangPath)
	if sym == "" {
		return nil
	}
	opt := "external_symbolizer_path=" + sym
	if prev := strings.TrimSpace(os.Getenv("TSAN_OPTIONS")); prev != "" {
		opt = prev + ":" + opt
	}
	return []string{"TSAN_OPTIONS=" + opt}
}

// resolveELFSymbolsForTSanTrace parses unsymbolized TSan frame offsets of the
// form `(<module>+0x<hex>)` matching binPath's basename and resolves them
// against the ELF .symtab so Linux environments lacking llvm-symbolizer still
// verify exact racing Go functions and globals.
func resolveELFSymbolsForTSanTrace(binPath, stderr, wantGlobal string) ([]string, bool, error) {
	ef, err := elf.Open(binPath)
	if err != nil {
		return nil, false, err
	}
	defer ef.Close()

	syms, err := ef.Symbols()
	if err != nil {
		return nil, false, err
	}

	var minLoadVaddr uint64
	hasLoad := false
	for _, p := range ef.Progs {
		if p.Type != elf.PT_LOAD {
			continue
		}
		aligned := p.Vaddr &^ 0xfff
		if !hasLoad || aligned < minLoadVaddr {
			minLoadVaddr = aligned
			hasLoad = true
		}
	}

	hasGlobal := false
	for _, s := range syms {
		if s.Name == wantGlobal {
			hasGlobal = true
			break
		}
	}

	base := filepath.Base(binPath)
	offsets := extractTSanModuleOffsets(stderr, base)
	lookup := func(addr uint64) string {
		for _, s := range syms {
			if s.Name == "" || s.Size == 0 || elf.ST_TYPE(s.Info) != elf.STT_FUNC {
				continue
			}
			if s.Value <= addr && addr < s.Value+s.Size {
				return s.Name
			}
		}
		return ""
	}

	var frames []string
	for _, off := range offsets {
		name := lookup(off)
		if name == "" && minLoadVaddr != 0 {
			name = lookup(minLoadVaddr + off)
		}
		if name != "" && !slices.Contains(frames, name) {
			frames = append(frames, name)
		}
	}
	return frames, hasGlobal, nil
}

func extractTSanModuleOffsets(stderr, moduleBase string) []uint64 {
	var out []uint64
	needle := moduleBase + "+0x"
	rem := stderr
	for {
		idx := strings.Index(rem, needle)
		if idx < 0 {
			break
		}
		if idx > 0 {
			prev := rem[idx-1]
			if prev != '(' && prev != '/' {
				rem = rem[idx+len(needle):]
				continue
			}
		}
		rest := rem[idx+len(needle):]
		end := strings.IndexByte(rest, ')')
		if end <= 0 {
			break
		}
		if off, err := strconv.ParseUint(rest[:end], 16, 64); err == nil {
			out = append(out, off)
		}
		rem = rest[end+1:]
	}
	return out
}

func verifyTSanSharedCounterRace(t *testing.T, binPath, stderr string) {
	t.Helper()
	if !strings.Contains(stderr, "WARNING: ThreadSanitizer: data race") {
		t.Fatalf("expected ThreadSanitizer data race report, got:\n%s", stderr)
	}
	if strings.Contains(stderr, "Atomic write") || strings.Contains(stderr, "Atomic read") {
		t.Fatalf("unexpected false-positive race against atomic operation:\n%s", stderr)
	}
	if strings.Contains(stderr, "sharedCounter") {
		return
	}
	if runtime.GOOS == "linux" && (strings.Contains(stderr, "external symbolizer") || strings.Contains(stderr, "<null> <null>")) {
		frames, hasGlobal, err := resolveELFSymbolsForTSanTrace(binPath, stderr, "main.sharedCounter")
		if err != nil {
			t.Fatalf("failed to resolve ELF symbols for unsymbolized TSan trace: %v\nstderr:\n%s", err, stderr)
		}
		if !hasGlobal || !slices.Contains(frames, "main.writeShared") || !slices.Contains(frames, "main.readInto") {
			t.Fatalf("expected unsymbolized TSan trace to resolve main.writeShared and main.readInto (hasGlobal=%v frames=%v):\n%s",
				hasGlobal, frames, stderr)
		}
		return
	}
	t.Fatalf("expected ThreadSanitizer data race on sharedCounter, got:\n%s", stderr)
}
