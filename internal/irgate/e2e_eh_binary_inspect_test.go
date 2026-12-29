package irgate_test

import (
	"debug/elf"
	"debug/macho"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// verifyLinuxELFEHFrameFDE confirms via nm + llvm-dwarfdump/readelf/objdump
// that symName in an unstripped Linux ELF binary has a real .eh_frame FDE
// (strictly inside the .eh_frame section, never .debug_frame) covering
// symAddr.
func verifyLinuxELFEHFrameFDE(t *testing.T, binPath, symName string) {
	t.Helper()
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		return
	}
	nmBin, err := exec.LookPath("nm")
	if err != nil {
		return
	}
	nmOut, err := exec.Command(nmBin, "-n", binPath).CombinedOutput()
	if err != nil {
		t.Fatalf("nm %s: %v\n%s", binPath, err, nmOut)
	}
	var symAddr uint64
	foundSym := false
	for _, line := range strings.Split(string(nmOut), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[2] == symName {
			if addr, perr := strconv.ParseUint(fields[0], 16, 64); perr == nil {
				symAddr = addr
				foundSym = true
				break
			}
		}
	}
	if !foundSym {
		t.Fatalf("symbol %q not found in %s", symName, binPath)
	}

	if dumpBin, err := exec.LookPath("llvm-dwarfdump"); err == nil {
		frameOut, err := exec.Command(dumpBin, "--eh-frame", binPath).CombinedOutput()
		if err != nil {
			t.Fatalf("llvm-dwarfdump --eh-frame %s: %v\n%s", binPath, err, frameOut)
		}
		// llvm-dwarfdump --eh-frame prints both ".debug_frame contents:" and
		// ".eh_frame contents:"; slice strictly to ".eh_frame contents:" so
		// .debug_frame entries can never satisfy this check.
		const ehHeader = ".eh_frame contents:"
		text := string(frameOut)
		ehIdx := strings.Index(text, ehHeader)
		if ehIdx < 0 {
			t.Fatalf("%s: missing %q in llvm-dwarfdump --eh-frame output for %s", symName, ehHeader, binPath)
		}
		ehSection := text[ehIdx+len(ehHeader):]
		if nextSec := strings.Index(ehSection, " contents:"); nextSec >= 0 {
			ehSection = ehSection[:nextSec]
		}
		rePC := regexp.MustCompile(`pc=([0-9a-fA-F]+)\.\.\.?([0-9a-fA-F]+)`)
		for _, m := range rePC.FindAllStringSubmatch(ehSection, -1) {
			lo, err1 := strconv.ParseUint(m[1], 16, 64)
			hi, err2 := strconv.ParseUint(m[2], 16, 64)
			if err1 == nil && err2 == nil && lo <= symAddr && symAddr < hi {
				return
			}
		}
		t.Fatalf("%s (%#x): no .eh_frame FDE covers first instruction in %s (llvm-dwarfdump --eh-frame)", symName, symAddr, binPath)
	}

	var frameOut []byte
	if readelfBin, err := exec.LookPath("readelf"); err == nil {
		frameOut, err = exec.Command(readelfBin, "--debug-dump=frames", binPath).CombinedOutput()
		if err != nil {
			t.Fatalf("readelf --debug-dump=frames %s: %v\n%s", binPath, err, frameOut)
		}
	} else if objdumpBin, err := exec.LookPath("objdump"); err == nil {
		frameOut, err = exec.Command(objdumpBin, "--dwarf=frames", binPath).CombinedOutput()
		if err != nil {
			t.Fatalf("objdump --dwarf=frames %s: %v\n%s", binPath, err, frameOut)
		}
	} else {
		return
	}

	const ehHeader = "Contents of the .eh_frame section:"
	text := string(frameOut)
	ehIdx := strings.Index(text, ehHeader)
	if ehIdx < 0 {
		t.Fatalf("%s: missing %q in frame dump for %s", symName, ehHeader, binPath)
	}
	ehSection := text[ehIdx+len(ehHeader):]
	if nextSec := strings.Index(ehSection, "Contents of the "); nextSec >= 0 {
		ehSection = ehSection[:nextSec]
	}
	rePC := regexp.MustCompile(`pc=([0-9a-fA-F]+)\.\.([0-9a-fA-F]+)`)
	for _, m := range rePC.FindAllStringSubmatch(ehSection, -1) {
		lo, err1 := strconv.ParseUint(m[1], 16, 64)
		hi, err2 := strconv.ParseUint(m[2], 16, 64)
		if err1 == nil && err2 == nil && lo <= symAddr && symAddr < hi {
			return
		}
	}
	t.Fatalf("%s (%#x): no .eh_frame FDE covers first instruction in %s", symName, symAddr, binPath)
}

// readBinaryFuncSizes returns the byte size of each requested symbol from an
// unstripped Mach-O or ELF executable so framed-fault offsets are validated
// against exact emitted function ranges without basic-block layout assumptions.
func readBinaryFuncSizes(t *testing.T, binPath string, wantSyms []string) map[string]uint64 {
	t.Helper()
	want := make(map[string]bool, len(wantSyms))
	for _, s := range wantSyms {
		want[s] = true
	}
	out := make(map[string]uint64, len(wantSyms))
	switch runtime.GOOS {
	case "darwin":
		mf, err := macho.Open(binPath)
		if err != nil {
			t.Fatalf("macho.Open(%s): %v", binPath, err)
		}
		defer mf.Close()
		sec := mf.Section("__text")
		if sec == nil || mf.Symtab == nil {
			t.Fatalf("missing __text or symtab in %s", binPath)
		}
		textLo, textHi := sec.Addr, sec.Addr+sec.Size
		type symEnt struct {
			name string
			addr uint64
		}
		var syms []symEnt
		for _, s := range mf.Symtab.Syms {
			if s.Value >= textLo && s.Value < textHi && s.Type&0xe0 == 0 {
				syms = append(syms, symEnt{name: strings.TrimPrefix(s.Name, "_"), addr: s.Value})
			}
		}
		slices.SortFunc(syms, func(a, b symEnt) int {
			if a.addr < b.addr {
				return -1
			}
			if a.addr > b.addr {
				return 1
			}
			return 0
		})
		for i, s := range syms {
			if !want[s.name] {
				continue
			}
			hi := textHi
			for j := i + 1; j < len(syms); j++ {
				if syms[j].addr > s.addr {
					hi = syms[j].addr
					break
				}
			}
			out[s.name] = hi - s.addr
		}
	case "linux":
		ef, err := elf.Open(binPath)
		if err != nil {
			t.Fatalf("elf.Open(%s): %v", binPath, err)
		}
		defer ef.Close()
		syms, err := ef.Symbols()
		if err != nil {
			t.Fatalf("elf.Symbols(%s): %v", binPath, err)
		}
		for _, s := range syms {
			if want[s.Name] && s.Size > 0 {
				out[s.Name] = s.Size
			}
		}
	}
	return out
}

func verifyArm64FramelessLeaf(t *testing.T, binPath, symName string, sz uint64) {
	t.Helper()
	if runtime.GOARCH != "arm64" {
		return
	}
	if sz < 4 || sz > 256 {
		t.Fatalf("%s: unexpected arm64 frameless leaf size %d (want 4..256) in %s", symName, sz, binPath)
	}
	code := readArm64FuncCode(t, binPath, symName, sz)
	for off := 0; off+4 <= len(code); off += 4 {
		w := binary.LittleEndian.Uint32(code[off : off+4])
		if isArm64StoreLR(w) {
			t.Fatalf("%s: expected genuinely frameless arm64 leaf, found LR store (%#08x) at +%#x", symName, w, off)
		}
		if isArm64SubSP(w) {
			t.Fatalf("%s: expected stack-neutral arm64 frameless leaf, found SP allocation (%#08x) at +%#x", symName, w, off)
		}
	}
}

func verifyArm64StackAllocNonLRLeaf(t *testing.T, binPath, symName string, sz uint64) {
	t.Helper()
	if runtime.GOARCH != "arm64" {
		return
	}
	if sz < 8 || sz > 512 {
		t.Fatalf("%s: unexpected arm64 stack-alloc leaf size %d (want 8..512) in %s", symName, sz, binPath)
	}
	code := readArm64FuncCode(t, binPath, symName, sz)
	sawSubSP := false
	for off := 0; off+4 <= len(code); off += 4 {
		w := binary.LittleEndian.Uint32(code[off : off+4])
		if isArm64StoreLR(w) {
			t.Fatalf("%s: expected non-LR-spilling stack-alloc arm64 leaf, found LR store (%#08x) at +%#x", symName, w, off)
		}
		if isArm64SubSP(w) {
			sawSubSP = true
		}
	}
	if !sawSubSP {
		t.Fatalf("%s: expected stack-allocating arm64 leaf (sub sp, sp, #...), found none in %d bytes", symName, len(code))
	}
}

// isArm64StoreLR matches any 64-bit STP storing x30 (as Rt or Rt2) or STR/STUR x30.
func isArm64StoreLR(w uint32) bool {
	if (w&0xfe400000) == 0xa8000000 && ((w&0x1f) == 30 || ((w>>10)&0x1f) == 30) {
		return true
	}
	if (w&0xffc0001f) == 0xf900001e || (w&0xffe0001f) == 0xf800001e {
		return true
	}
	return false
}

// isArm64SubSP matches sub sp, sp, #imm (shifted or unshifted), sub sp, sp, Xm,
// and pre-indexed stp/str decrementing sp.
func isArm64SubSP(w uint32) bool {
	if (w&0xff8003ff) == 0xd10003ff || (w&0xffe003ff) == 0xcb2003ff {
		return true
	}
	if (w&0xffc003e0) == 0xa98003e0 || (w&0xffe00fe0) == 0xf8000fe0 {
		return true
	}
	return false
}

func readArm64FuncCode(t *testing.T, binPath, symName string, sz uint64) []byte {
	t.Helper()
	var code []byte
	switch runtime.GOOS {
	case "darwin":
		mf, err := macho.Open(binPath)
		if err != nil {
			t.Fatalf("macho.Open(%s): %v", binPath, err)
		}
		defer mf.Close()
		sec := mf.Section("__text")
		data, err := sec.Data()
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range mf.Symtab.Syms {
			if strings.TrimPrefix(s.Name, "_") == symName && s.Value >= sec.Addr && s.Value+sz <= sec.Addr+sec.Size {
				off := s.Value - sec.Addr
				code = data[off : off+sz]
				break
			}
		}
	case "linux":
		ef, err := elf.Open(binPath)
		if err != nil {
			t.Fatalf("elf.Open(%s): %v", binPath, err)
		}
		defer ef.Close()
		syms, err := ef.Symbols()
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range syms {
			if s.Name == symName && int(s.Section) < len(ef.Sections) {
				sec := ef.Sections[s.Section]
				data, derr := sec.Data()
				if derr != nil {
					t.Fatal(derr)
				}
				off := s.Value - sec.Addr
				if off+sz <= uint64(len(data)) {
					code = data[off : off+sz]
				}
				break
			}
		}
	}
	if len(code) < 4 {
		t.Fatalf("%s: failed to read arm64 code bytes from %s", symName, binPath)
	}
	return code
}

func darwinThinLTOLDFlags(clangPath string) []string {
	if clangPath == "" {
		return nil
	}
	libLTO := filepath.Join(filepath.Dir(filepath.Dir(clangPath)), "lib", "libLTO.dylib")
	if _, err := os.Stat(libLTO); err == nil {
		return []string{fmt.Sprintf("-extldflags=%q", "-Wl,-lto_library,"+libLTO)}
	}
	return nil
}
