package main

import (
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"fmt"
	"os"
	"strings"
)

// BinaryBreakdown captures stripped file size and section-level breakdown across
// Mach-O, ELF, and PE executables using only the Go standard library.
type BinaryBreakdown struct {
	Format        string `json:"format"`
	FileBytes     uint64 `json:"file_bytes"`
	TextBytes     uint64 `json:"text_bytes"`
	RODataBytes   uint64 `json:"rodata_bytes"`
	DataBytes     uint64 `json:"data_bytes"`
	PCLNMetaBytes uint64 `json:"pcln_meta_bytes"`
	BSSBytes      uint64 `json:"bss_bytes"`
}

type sectionBucket int

const (
	bucketIgnore sectionBucket = iota
	bucketText
	bucketROData
	bucketData
	bucketPCLNMeta
	bucketBSS
)

func (b *BinaryBreakdown) add(kind sectionBucket, size uint64) {
	switch kind {
	case bucketText:
		b.TextBytes += size
	case bucketROData:
		b.RODataBytes += size
	case bucketData:
		b.DataBytes += size
	case bucketPCLNMeta:
		b.PCLNMetaBytes += size
	case bucketBSS:
		b.BSSBytes += size
	}
}

// InspectBinary reads the executable at path and returns its file size plus
// Mach-O/ELF/PE section breakdown.
func InspectBinary(path string) (BinaryBreakdown, error) {
	info, err := os.Stat(path)
	if err != nil {
		return BinaryBreakdown{}, err
	}
	out := BinaryBreakdown{FileBytes: uint64(info.Size())}

	if f, err := macho.Open(path); err == nil {
		defer f.Close()
		out.Format = "macho"
		for _, sec := range f.Sections {
			out.add(classifyMachOSection(sec.Seg, sec.Name), sec.Size)
		}
		return out, nil
	}

	if f, err := elf.Open(path); err == nil {
		defer f.Close()
		out.Format = "elf"
		for _, sec := range f.Sections {
			out.add(classifyELFSection(sec.Name, sec.Flags, sec.Type), sec.Size)
		}
		return out, nil
	}

	if f, err := pe.Open(path); err == nil {
		defer f.Close()
		out.Format = "pe"
		for _, sec := range f.Sections {
			size := uint64(sec.VirtualSize)
			if size == 0 {
				size = uint64(sec.Size)
			}
			out.add(classifyPESection(sec.Name, sec.Characteristics), size)
		}
		return out, nil
	}

	return BinaryBreakdown{}, fmt.Errorf("unsupported executable format: %s", path)
}

func classifyMachOSection(seg, name string) sectionBucket {
	ls := strings.ToLower(seg)
	ln := strings.ToLower(name)

	if strings.HasPrefix(ls, "__dwarf") || strings.HasPrefix(ln, "__debug") {
		return bucketIgnore
	}

	// PCLN, unwind/exception tables, and Go runtime/build metadata.
	switch {
	case strings.HasPrefix(ln, "__llgo_pcln"),
		ln == "__gopclntab",
		ln == "__unwind_info",
		ln == "__eh_frame",
		ln == "__gcc_except_tab",
		ln == "__go_buildinfo",
		ln == "__go_fipsinfo",
		ln == "__go_module",
		ln == "__go_func",
		ln == "__typelink",
		ln == "__itablink":
		return bucketPCLNMeta
	}

	// Zero-fill BSS/common sections (no file bytes, tracked separately).
	if ln == "__bss" || ln == "__noptrbss" || ln == "__common" || strings.HasSuffix(ln, "_bss") {
		return bucketBSS
	}

	// Executable code sections.
	if ls == "__text" {
		switch {
		case ln == "__text",
			ln == "__stubs",
			ln == "__stub_helper",
			strings.HasPrefix(ln, "__symbol_stub"),
			strings.HasPrefix(ln, "__picsymbolstub"):
			return bucketText
		default:
			// Read-only constants inside __TEXT (__const, __cstring, __rodata, __literal*).
			return bucketROData
		}
	}

	if ls == "__data_const" {
		return bucketROData
	}

	if strings.HasPrefix(ls, "__data") {
		return bucketData
	}

	return bucketIgnore
}

func classifyELFSection(name string, flags elf.SectionFlag, typ elf.SectionType) sectionBucket {
	if flags&elf.SHF_ALLOC == 0 {
		return bucketIgnore
	}
	ln := strings.ToLower(name)

	if typ == elf.SHT_NOBITS {
		return bucketBSS
	}

	switch {
	case strings.HasPrefix(ln, ".llgo_pcln"),
		ln == ".gopclntab",
		ln == ".go.buildinfo",
		ln == ".go.fipsinfo",
		ln == ".typelink",
		ln == ".itablink",
		ln == ".eh_frame",
		ln == ".eh_frame_hdr",
		ln == ".gcc_except_tab":
		return bucketPCLNMeta
	}

	if flags&elf.SHF_EXECINSTR != 0 {
		return bucketText
	}
	if flags&elf.SHF_WRITE == 0 || strings.HasPrefix(ln, ".rodata") || strings.HasPrefix(ln, ".data.rel.ro") {
		return bucketROData
	}
	return bucketData
}

func classifyPESection(name string, ch uint32) sectionBucket {
	ln := strings.ToLower(name)
	switch {
	case strings.Contains(ln, "pcln"), ln == ".pdata", ln == ".xdata":
		return bucketPCLNMeta
	case ch&pe.IMAGE_SCN_CNT_UNINITIALIZED_DATA != 0:
		return bucketBSS
	case ch&(pe.IMAGE_SCN_CNT_CODE|pe.IMAGE_SCN_MEM_EXECUTE) != 0:
		return bucketText
	case ch&pe.IMAGE_SCN_MEM_WRITE == 0 && ch&pe.IMAGE_SCN_CNT_INITIALIZED_DATA != 0:
		return bucketROData
	case ch&pe.IMAGE_SCN_CNT_INITIALIZED_DATA != 0:
		return bucketData
	default:
		return bucketIgnore
	}
}
