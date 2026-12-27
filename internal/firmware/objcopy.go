// Portions of this file are derived from tinygo/builder/objcopy.go.
// Copyright (c) 2018-2025 The TinyGo Authors. All rights reserved.
// See ../../LICENSES/TinyGo-BSD-3-Clause.txt for license terms.

package firmware

import (
	"debug/elf"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/xgo-dev/llgo/internal/gohex"
	"github.com/xgo-dev/llgo/toolchain"
)

// maxPadBytes is the maximum allowed gap padded with zeros between contiguous
// ROM segments during pure-Go ELF extraction (4096-byte page alignment - 1).
const maxPadBytes = 4095

// objcopyError is returned by pure-Go ELF extraction and formatting routines.
type objcopyError struct {
	Op  string
	Err error
}

func (e objcopyError) Error() string {
	if e.Err == nil {
		return e.Op
	}
	return e.Op + ": " + e.Err.Error()
}

func (e objcopyError) Unwrap() error {
	return e.Err
}

type progSlice []*elf.Prog

func (s progSlice) Len() int           { return len(s) }
func (s progSlice) Less(i, j int) bool { return s[i].Paddr < s[j].Paddr }
func (s progSlice) Swap(i, j int)      { s[i], s[j] = s[j], s[i] }

// ExtractROM extracts a contiguous firmware image and its starting physical
// load address from an ELF file, matching GNU objcopy -O binary semantics.
func ExtractROM(path string) (uint64, []byte, error) {
	f, err := elf.Open(path)
	if err != nil {
		return 0, nil, objcopyError{"failed to open ELF file to extract text segment", err}
	}
	defer f.Close()

	// Find the lowest allocated PROGBITS section address.
	startAddr := ^uint64(0)
	for _, section := range f.Sections {
		if section.Type != elf.SHT_PROGBITS || section.Flags&elf.SHF_ALLOC == 0 {
			continue
		}
		if section.Addr < startAddr {
			startAddr = section.Addr
		}
	}

	progs := make(progSlice, 0, len(f.Progs))
	for _, prog := range f.Progs {
		if prog.Type != elf.PT_LOAD || prog.Filesz == 0 || prog.Off == 0 {
			continue
		}
		progs = append(progs, prog)
	}
	if len(progs) == 0 && startAddr != ^uint64(0) {
		// Handle ELFs where the linker maps the ELF header into the first PT_LOAD
		// segment at file offset 0.
		for _, prog := range f.Progs {
			if prog.Type != elf.PT_LOAD || prog.Filesz == 0 {
				continue
			}
			if startAddr >= prog.Paddr && startAddr < prog.Paddr+prog.Filesz {
				progs = append(progs, prog)
			}
		}
	}
	if len(progs) == 0 {
		return 0, nil, objcopyError{"file does not contain ROM segments: " + path, nil}
	}
	sort.Sort(progs)

	var rom []byte
	for _, prog := range progs {
		romEnd := progs[0].Paddr + uint64(len(rom))
		if prog.Paddr < romEnd {
			return 0, nil, objcopyError{"ROM segments overlap: " + path, nil}
		}
		if prog.Paddr > romEnd {
			diff := prog.Paddr - romEnd
			if diff > maxPadBytes {
				return 0, nil, objcopyError{"ROM segments are non-contiguous: " + path, nil}
			}
			rom = append(rom, make([]byte, diff)...)
		}
		data, err := io.ReadAll(prog.Open())
		if err != nil {
			return 0, nil, objcopyError{"failed to extract segment from ELF file: " + path, err}
		}
		rom = append(rom, data...)
	}
	if startAddr != ^uint64(0) && progs[0].Paddr < startAddr {
		trim := startAddr - progs[0].Paddr
		if trim >= uint64(len(rom)) {
			return 0, nil, objcopyError{"lowest section address lies outside ROM segments: " + path, nil}
		}
		return startAddr, rom[trim:], nil
	}
	return progs[0].Paddr, rom, nil
}

// FindObjcopy locates llvm-objcopy (preferring siblings of tc's tools) or falls
// back to llvm-objcopy / objcopy on PATH. Returns "" if no tool is found.
func FindObjcopy(tc *toolchain.NativeToolchain) string {
	names := []string{"llvm-objcopy"}
	if runtime.GOOS == "windows" {
		names = []string{"llvm-objcopy.exe", "llvm-objcopy"}
	}
	if tc != nil {
		seen := make(map[string]bool)
		for _, anchor := range []string{tc.Clang, tc.Linker, tc.LLVMConfig} {
			anchor = strings.TrimSpace(anchor)
			if anchor == "" {
				continue
			}
			dirs := []string{filepath.Dir(anchor)}
			if resolved, err := filepath.EvalSymlinks(anchor); err == nil && resolved != "" {
				if rdir := filepath.Dir(resolved); rdir != dirs[0] {
					dirs = append(dirs, rdir)
				}
			}
			for _, dir := range dirs {
				if seen[dir] {
					continue
				}
				seen[dir] = true
				for _, name := range names {
					cand := filepath.Join(dir, name)
					if st, err := os.Stat(cand); err == nil && !st.IsDir() {
						return cand
					}
				}
			}
		}
	}
	for _, name := range []string{"llvm-objcopy", "objcopy"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	return ""
}

// RunObjcopy invokes an external llvm-objcopy or GNU objcopy binary to convert
// an ELF executable into raw binary ("bin") or Intel HEX ("hex").
func RunObjcopy(tool, infile, outfile, format string) error {
	if strings.TrimSpace(tool) == "" {
		return fmt.Errorf("objcopy tool path is empty")
	}
	var objcopyFmt string
	switch format {
	case "bin":
		objcopyFmt = "binary"
	case "hex":
		objcopyFmt = "ihex"
	default:
		return fmt.Errorf("unsupported objcopy format %q", format)
	}
	cmd := exec.Command(tool, "-O", objcopyFmt, infile, outfile)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%s -O %s failed: %w: %s", tool, objcopyFmt, err, msg)
		}
		return fmt.Errorf("%s -O %s failed: %w", tool, objcopyFmt, err)
	}
	return nil
}

func resolveObjcopy(opts Options) string {
	if strings.TrimSpace(opts.Objcopy) != "" {
		return strings.TrimSpace(opts.Objcopy)
	}
	if opts.Toolchain != nil {
		return FindObjcopy(opts.Toolchain)
	}
	return ""
}

func isValidELF(path string) bool {
	f, err := elf.Open(path)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

// EmitBin converts an ELF file into a raw binary (.bin) file using pure-Go ROM
// extraction (with optional llvm-objcopy fallback when configured).
func EmitBin(infile, outfile string, opts Options) error {
	opts.logf("Converting firmware format: %s -> %s (format: bin)\n", infile, outfile)
	_, data, err := ExtractROM(infile)
	if err != nil {
		if tool := resolveObjcopy(opts); tool != "" && isValidELF(infile) {
			if ferr := RunObjcopy(tool, infile, outfile, "bin"); ferr != nil {
				return fmt.Errorf("%w (objcopy fallback failed: %v)", err, ferr)
			}
			if opts.RP2040BootPatch {
				raw, rerr := os.ReadFile(outfile)
				if rerr != nil {
					return rerr
				}
				if perr := PatchRP2040Boot2(raw); perr != nil {
					return perr
				}
				return os.WriteFile(outfile, raw, 0o666)
			}
			return nil
		}
		return err
	}
	if opts.RP2040BootPatch {
		if err := PatchRP2040Boot2(data); err != nil {
			return err
		}
	}
	return os.WriteFile(outfile, data, 0o666)
}

// EmitHex converts an ELF file into an Intel HEX (.hex) file using pure-Go ROM
// extraction and internal/gohex (with optional llvm-objcopy fallback).
func EmitHex(infile, outfile string, opts Options) error {
	opts.logf("Converting firmware format: %s -> %s (intel hex format)\n", infile, outfile)
	addr, data, err := ExtractROM(infile)
	if err != nil {
		if tool := resolveObjcopy(opts); tool != "" && !opts.RP2040BootPatch && isValidELF(infile) {
			if ferr := RunObjcopy(tool, infile, outfile, "hex"); ferr != nil {
				return fmt.Errorf("%w (objcopy fallback failed: %v)", err, ferr)
			}
			return nil
		}
		return err
	}
	if opts.RP2040BootPatch {
		if err := PatchRP2040Boot2(data); err != nil {
			return err
		}
	}
	if addr > math.MaxUint32 || (len(data) > 0 && uint64(len(data))-1 > math.MaxUint32-addr) {
		return objcopyError{fmt.Sprintf("ROM address range [0x%x, +0x%x) exceeds 32-bit Intel HEX limit", addr, len(data)), nil}
	}
	f, err := os.OpenFile(outfile, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return err
	}
	mem := gohex.NewMemory()
	if err := mem.AddBinary(uint32(addr), data); err != nil {
		_ = f.Close()
		return objcopyError{"failed to create .hex file", err}
	}
	if err := mem.DumpIntelHex(f, 16); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
