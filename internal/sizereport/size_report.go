// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

// Package sizereport measures final binary artifacts independently of the
// compiler using only the Go standard library. It analyzes ELF, PE, Mach-O,
// and WebAssembly binaries and formats breakdown reports as text or JSON.
package sizereport

import (
	"debug/macho"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

// Symbol attribution granularity levels.
const (
	LevelModule  = "module"
	LevelPackage = "package"
	LevelFull    = "full"
)

// Output formats for rendered reports.
const (
	FormatText = "text"
	FormatJSON = "json"
)

// ErrUnsupportedFormat indicates that an input binary does not match a known
// object format (ELF, PE, Mach-O, or WebAssembly).
var ErrUnsupportedFormat = errors.New("unsupported size report format")

// Package describes package-to-module ownership for symbol aggregation without
// loading compiler packages or backend modules.
type Package struct {
	Path   string
	Module string
}

// Artifact is final build-output metadata attached to a report.
type Artifact struct {
	Path   string
	Format string
	Role   string
	Size   int64
}

// Options configures binary size analysis in Analyze.
type Options struct {
	// Level selects symbol attribution granularity: LevelModule (default),
	// LevelPackage, or LevelFull.
	Level string

	// Packages provides package import paths and owning module paths used by
	// LevelPackage and LevelModule attribution.
	Packages []Package

	// WasmNames optionally maps WebAssembly function indices to symbol names
	// captured before stripping the final module's custom name section.
	WasmNames map[uint32]string

	// Artifacts attaches additional final build outputs to the report.
	Artifacts []Artifact

	// Warnings attaches non-fatal diagnostics to the report.
	Warnings []string

	// IncludeDetails populates Report.Sections and per-symbol Report.Symbols
	// for deep attribution commands such as `llgo size --why`.
	IncludeDetails bool
}

// FormatOptions configures report rendering in Format.
type FormatOptions struct {
	// Format selects output encoding: FormatText (default) or FormatJSON.
	Format string
}

type sectionKind int

const (
	sectionUnknown sectionKind = iota
	sectionText
	sectionROData
	sectionData
	sectionBSS
)

// ELF special section indices from the ELF specification.
const (
	SHN_UNDEF     = 0x0000 // Undefined section
	SHN_LORESERVE = 0xFF00 // Start of reserved indices
	SHN_ABS       = 0xFFF1 // Absolute values
	SHN_COMMON    = 0xFFF2 // Common symbols
	SHN_XINDEX    = 0xFFFF // Escape value for extended section indices
)

type sectionInfo struct {
	Index    int
	Name     string
	Segment  string
	Category string
	Address  uint64
	Size     uint64
	Kind     sectionKind
}

type symbolInfo struct {
	Name         string
	SectionIndex int
	Address      uint64
}

type readelfData struct {
	sections map[int]*sectionInfo
	symbols  map[int][]symbolInfo
}

// Module accumulates section sizes attributed to a single module, package,
// symbol, or unattributed bucket.
type Module struct {
	Name   string
	Code   uint64
	ROData uint64
	Data   uint64
	BSS    uint64
}

// Flash returns the sum of non-volatile image bytes (code + rodata + data).
func (m *Module) Flash() uint64 {
	return m.Code + m.ROData + m.Data
}

// RAM returns the sum of writable runtime image bytes (data + bss).
func (m *Module) RAM() uint64 {
	return m.Data + m.BSS
}

// Report holds the complete size breakdown for a single final binary artifact.
type Report struct {
	Binary    string
	Modules   map[string]*Module
	Total     Module
	Format    string
	Level     string
	FileSize  uint64
	Wasm      *WasmDetails
	Sections  []Section
	Symbols   []Symbol
	Artifacts []Artifact
	Warnings  []string
}

func (r *Report) module(name string) *Module {
	if name == "" {
		name = "(anonymous)"
	}
	if r.Modules == nil {
		r.Modules = make(map[string]*Module)
	}
	m, ok := r.Modules[name]
	if !ok {
		m = &Module{Name: name}
		r.Modules[name] = m
	}
	return m
}

func (r *Report) add(name string, kind sectionKind, size uint64) {
	if size == 0 {
		return
	}
	m := r.module(name)
	switch kind {
	case sectionText:
		m.Code += size
		r.Total.Code += size
	case sectionROData:
		m.ROData += size
		r.Total.ROData += size
	case sectionData:
		m.Data += size
		r.Total.Data += size
	case sectionBSS:
		m.BSS += size
		r.Total.BSS += size
	}
}

// SortedModules returns all module buckets ordered by descending Flash bytes,
// breaking ties lexicographically by Name.
func (r *Report) SortedModules() []*Module {
	mods := make([]*Module, 0, len(r.Modules))
	for _, m := range r.Modules {
		mods = append(mods, m)
	}
	sort.Slice(mods, func(i, j int) bool {
		if mods[i].Flash() == mods[j].Flash() {
			return mods[i].Name < mods[j].Name
		}
		return mods[i].Flash() > mods[j].Flash()
	})
	return mods
}

// ValidateLevel normalizes and validates a size-report granularity level.
// An empty level defaults to LevelModule.
func ValidateLevel(level string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "", LevelModule:
		return LevelModule, nil
	case LevelPackage:
		return LevelPackage, nil
	case LevelFull:
		return LevelFull, nil
	default:
		return "", fmt.Errorf("invalid size level %q (valid: full,module,package)", level)
	}
}

// ValidateFormat normalizes and validates a size-report output format.
// An empty format defaults to FormatText.
func ValidateFormat(format string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", FormatText:
		return FormatText, nil
	case FormatJSON:
		return FormatJSON, nil
	default:
		return "", fmt.Errorf("unknown size format %q (valid: text,json)", format)
	}
}

// Analyze inspects a final ELF, PE, Mach-O, or WebAssembly binary artifact and
// returns its size breakdown report.
func Analyze(path string, opts Options) (*Report, error) {
	level, err := ValidateLevel(opts.Level)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("size report input %q is not a regular file", path)
	}
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return nil, fmt.Errorf("read binary header: %w", err)
	}
	var report *Report
	format := "native"
	switch {
	case string(magic[:]) == "\x00asm":
		format = "wasm"
		if _, err = f.Seek(0, io.SeekStart); err == nil {
			var raw []byte
			raw, err = readWasmSizeBytes(f, info.Size())
			if err == nil {
				report, err = collectWasmSizeWithDetails(path, raw, opts.Packages, level, opts.WasmNames, opts.IncludeDetails)
			}
		}
	case string(magic[:]) == "\x7fELF":
		format = "elf"
		report, err = collectELFSizeWithDetails(path, opts.Packages, level, opts.IncludeDetails)
	case string(magic[:2]) == "MZ":
		format = "pe"
		report, err = collectPESizeWithDetails(path, opts.Packages, level, opts.IncludeDetails)
	case isThinMachOMagic(magic):
		format = "macho"
		report, err = collectMachOSize(path, opts.Packages, level, opts.IncludeDetails)
	case isFatMachOMagic(magic):
		format = "macho"
		report, err = collectMachOFatSize(path, opts.Packages, level, opts.IncludeDetails)
	default:
		return nil, ErrUnsupportedFormat
	}
	if err != nil {
		return nil, err
	}
	report.Format = format
	report.Level = level
	report.FileSize = uint64(info.Size())
	if len(opts.Artifacts) > 0 {
		report.Artifacts = append(report.Artifacts, opts.Artifacts...)
	}
	if len(opts.Warnings) > 0 {
		report.Warnings = append(report.Warnings, opts.Warnings...)
	}
	return report, nil
}

// Collect measures a final ELF, PE, Mach-O, or WebAssembly artifact.
func Collect(path string, pkgs []Package, level string) (*Report, error) {
	return Analyze(path, Options{Packages: pkgs, Level: level})
}

// CollectWithWasmNames measures a final artifact, optionally supplying
// pre-strip WebAssembly function names indexed by function index.
func CollectWithWasmNames(path string, pkgs []Package, level string, names map[uint32]string) (*Report, error) {
	return Analyze(path, Options{Packages: pkgs, Level: level, WasmNames: names})
}

func isThinMachOMagic(magic [4]byte) bool {
	le := binary.LittleEndian.Uint32(magic[:])
	be := binary.BigEndian.Uint32(magic[:])
	return le == macho.Magic32 || le == macho.Magic64 || be == macho.Magic32 || be == macho.Magic64
}

func isFatMachOMagic(magic [4]byte) bool {
	return binary.BigEndian.Uint32(magic[:]) == macho.MagicFat
}

func classifySection(name, segment string) sectionKind {
	ln := strings.ToLower(name)
	ls := strings.ToLower(segment)
	switch {
	case strings.Contains(ln, "text"), strings.Contains(ln, "code"), strings.Contains(ln, "plt"):
		return sectionText
	case strings.Contains(ln, "rodata"), strings.Contains(ln, "const"), strings.Contains(ln, "literal"), strings.Contains(ln, "cstring"), strings.Contains(ln, "llgo_ro1"):
		return sectionROData
	case strings.Contains(ln, "bss"), strings.Contains(ln, "tbss"), strings.Contains(ln, "sbss"), strings.Contains(ln, "common"), strings.Contains(ln, "zerofill"):
		return sectionBSS
	case strings.Contains(ln, "data"), strings.Contains(ln, "got"), strings.Contains(ln, "init_array"), strings.Contains(ln, "cfstring"), strings.Contains(ln, "tdata"):
		return sectionData
	}
	switch {
	case strings.Contains(ls, "__text"):
		return sectionText
	case strings.Contains(ls, "data_const"):
		return sectionROData
	case strings.Contains(ls, "__data"):
		return sectionData
	}
	return sectionUnknown
}

func buildSizeReport(path string, data *readelfData, pkgs []Package, level string) *Report {
	return buildSizeReportWithDetails(path, data, pkgs, level, false)
}

func buildSizeReportWithDetails(path string, data *readelfData, pkgs []Package, level string, includeDetails bool) *Report {
	report := &Report{Binary: path, Modules: make(map[string]*Module)}
	if data == nil {
		return report
	}
	res := newNameResolver(level, pkgs)
	var symAcc *symAccumulator
	if includeDetails {
		symAcc = newSymAccumulator(res)
	}
	var recognized bool
	for idx, sec := range data.sections {
		if sec == nil || sec.Size == 0 {
			continue
		}
		if sec.Kind == sectionUnknown {
			continue
		}
		recognized = true
		cat := sec.Category
		if cat == "" {
			cat = classifySectionCategory(sec.Name, sec.Segment, sec.Kind, false)
		}
		end := sec.Address + sec.Size
		syms := data.symbols[idx]
		if len(syms) == 0 {
			report.add("(unknown "+sec.Name+")", sec.Kind, sec.Size)
			continue
		}
		// Sort symbols by address to calculate sizes based on address ranges.
		sort.Slice(syms, func(i, j int) bool {
			if syms[i].Address == syms[j].Address {
				return syms[i].Name < syms[j].Name
			}
			return syms[i].Address < syms[j].Address
		})
		cursor := sec.Address
		for i := 0; i < len(syms); {
			addr := syms[i].Address
			if addr >= end {
				break
			}
			if addr < sec.Address {
				addr = sec.Address
			}
			// Group aliases that share the same effective address and pick the
			// most informative symbol. Linkers insert mapping symbols like "$x"
			// (text) / "$d" (data), so prefer any real symbol over those.
			j := i + 1
			for j < len(syms) && syms[j].Address <= addr {
				j++
			}
			primary := syms[i]
			for k := i; k < j; k++ {
				name := syms[k].Name
				if !strings.HasPrefix(name, "$x") && !strings.HasPrefix(name, "$d") {
					primary = syms[k]
					break
				}
			}
			// Add padding bytes between cursor and current symbol.
			if addr > cursor {
				report.add("(padding "+sec.Name+")", sec.Kind, addr-cursor)
				cursor = addr
			}
			next := end
			if j < len(syms) && syms[j].Address > addr {
				next = syms[j].Address
			}
			if next > end {
				next = end
			}
			if next > addr {
				sz := next - addr
				mod := res.resolve(primary.Name)
				report.add(mod, sec.Kind, sz)
				if symAcc != nil {
					symAcc.add(primary.Name, sec.Name, cat, sz)
				}
				cursor = next
			}
			i = j
		}
		// Add any remaining padding at the end of the section.
		if cursor < end {
			report.add("(padding "+sec.Name+")", sec.Kind, end-cursor)
		}
	}
	if !recognized {
		return nil
	}
	if symAcc != nil {
		report.Symbols = symAcc.sorted()
	}
	return report
}
