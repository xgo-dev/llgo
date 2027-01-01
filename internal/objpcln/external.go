package objpcln

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
)

// AnchorSymbol is the runtime function symbol used to compute the ASLR load
// slide at runtime without platform-specific dyld/dl_iterate_phdr calls.
const AnchorSymbol = "runtime.rtPCLNAnchor"

// PatchObject extracts PCLN metadata from rawObj, optionally strips DWARF
// sections, and appends dead-strippable read-only embedded .llgo_pcln sections.
func PatchObject(rawObj []byte, format ObjectFormat, ptrSize int64, cgu *lir.CGU, stripDWARF bool) ([]byte, error) {
	funcs, err := ExtractFromBytes(rawObj, format, ptrSize, cgu)
	if err != nil {
		return nil, err
	}
	if len(funcs) == 0 && !stripDWARF {
		return rawObj, nil
	}
	return patchByFormat(rawObj, format, funcs, stripDWARF)
}

// StripObjectDWARF removes DWARF debug sections from rawObj without injecting
// any .llgo_pcln sections (used in external PCLN mode when DWARF is omitted).
func StripObjectDWARF(rawObj []byte, format ObjectFormat) ([]byte, error) {
	return patchByFormat(rawObj, format, nil, true)
}

func patchByFormat(rawObj []byte, format ObjectFormat, funcs []*FuncRecord, stripDWARF bool) ([]byte, error) {
	switch format {
	case FormatMachO:
		return PatchMachO64(rawObj, funcs, stripDWARF)
	case FormatELF:
		return PatchELF(rawObj, funcs, stripDWARF)
	case FormatCOFF:
		return PatchCOFF(rawObj, funcs, stripDWARF)
	default:
		return rawObj, fmt.Errorf("objpcln: unsupported object format %d", format)
	}
}

// LinkedSymbol records the final linked virtual address and byte size of one
// executable symbol inside a linked binary.
type LinkedSymbol struct {
	Addr uint64
	Size uint32
}

// ReadLinkedSymbolsFromMachO extracts all defined __TEXT,__text symbols and
// their final linked virtual addresses and sizes from a Mach-O executable.
func ReadLinkedSymbolsFromMachO(binPath string) (map[string]LinkedSymbol, error) {
	mf, err := macho.Open(binPath)
	if err != nil {
		return nil, fmt.Errorf("objpcln: open Mach-O %s: %w", binPath, err)
	}
	defer mf.Close()

	if mf.Symtab == nil {
		return nil, nil
	}
	textSecIdx := uint8(0)
	var textEnd uint64
	for i, sec := range mf.Sections {
		if sec.Seg == "__TEXT" && sec.Name == "__text" {
			textSecIdx = uint8(i + 1)
			textEnd = sec.Addr + sec.Size
			break
		}
	}
	if textSecIdx == 0 {
		return nil, nil
	}

	type rawSym struct {
		name  string
		value uint64
	}
	var all []rawSym
	for _, s := range mf.Symtab.Syms {
		if s.Sect != textSecIdx || s.Type&0xe0 != 0 || s.Name == "" {
			continue
		}
		if strings.HasPrefix(s.Name, "ltmp") || strings.HasPrefix(s.Name, "L") {
			continue
		}
		all = append(all, rawSym{name: s.Name, value: s.Value})
	}
	slices.SortFunc(all, func(a, b rawSym) int {
		if a.value != b.value {
			if a.value < b.value {
				return -1
			}
			return 1
		}
		return strings.Compare(a.name, b.name)
	})

	nextAddr := computeNextGreaterAddrs(all, textEnd, func(s rawSym) uint64 { return s.value })
	out := make(map[string]LinkedSymbol, len(all))
	for i, rs := range all {
		var sz uint32
		if nextAddr[i] > rs.value {
			sz = uint32(nextAddr[i] - rs.value)
		}
		out[rs.name] = LinkedSymbol{Addr: rs.value, Size: sz}
	}
	return out, nil
}

// ReadLinkedSymbolsFromDarwinMap parses an Apple ld64 / ld64.lld `-map` output
// file and returns all live __TEXT,__text symbols with their exact final linked
// addresses and sizes (even when -S -x stripped them from LC_SYMTAB).
func ReadLinkedSymbolsFromDarwinMap(mapPath string) (map[string]LinkedSymbol, error) {
	f, err := os.Open(mapPath)
	if err != nil {
		return nil, fmt.Errorf("objpcln: open Darwin map %s: %w", mapPath, err)
	}
	defer f.Close()

	var (
		inSections bool
		inSymbols  bool
		textStart  uint64
		textEnd    uint64
		hasText    bool
	)
	out := make(map[string]LinkedSymbol)

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") {
			trimmed := strings.TrimSpace(line)
			switch {
			case trimmed == "# Sections:":
				inSections = true
				inSymbols = false
			case trimmed == "# Symbols:":
				inSections = false
				inSymbols = true
			case strings.HasPrefix(trimmed, "# Dead Stripped"):
				inSections = false
				inSymbols = false
			case strings.HasPrefix(trimmed, "# Address"):
				// Column header line inside # Sections: or # Symbols:.
			default:
				if inSections || inSymbols {
					inSections = false
					inSymbols = false
				}
			}
			continue
		}
		if inSections {
			fields := strings.Split(line, "\t")
			if len(fields) >= 4 && strings.TrimSpace(fields[2]) == "__TEXT" && strings.TrimSpace(fields[3]) == "__text" {
				addr, err1 := parseHexUint64(fields[0])
				size, err2 := parseHexUint64(fields[1])
				if err1 == nil && err2 == nil {
					textStart = addr
					textEnd = addr + size
					hasText = true
				}
			}
			continue
		}
		if !inSymbols {
			continue
		}
		// Format: 0x100000328\t0x00000018\t[  1] _sym_name
		t1 := strings.IndexByte(line, '\t')
		if t1 < 0 {
			continue
		}
		rest := line[t1+1:]
		t2 := strings.IndexByte(rest, '\t')
		if t2 < 0 {
			continue
		}
		addr, err1 := parseHexUint64(line[:t1])
		size, err2 := parseHexUint64(rest[:t2])
		if err1 != nil || err2 != nil {
			continue
		}
		if hasText && (addr < textStart || addr >= textEnd) {
			continue
		}
		tail := rest[t2+1:]
		rb := strings.IndexByte(tail, ']')
		if rb < 0 || rb+2 > len(tail) {
			continue
		}
		symName := strings.TrimSpace(tail[rb+1:])
		if symName == "" || strings.HasPrefix(symName, "ltmp") {
			continue
		}
		out[symName] = LinkedSymbol{Addr: addr, Size: uint32(size)}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("objpcln: scan Darwin map %s: %w", mapPath, err)
	}
	return out, nil
}

func parseHexUint64(s string) (uint64, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "0x")
	s = strings.TrimPrefix(s, "0X")
	return strconv.ParseUint(s, 16, 64)
}

// ReadLinkedSymbolsFromELF extracts all defined executable-section symbols and
// their final linked virtual addresses and sizes from an ELF executable.
func ReadLinkedSymbolsFromELF(binPath string) (map[string]LinkedSymbol, error) {
	ef, err := elf.Open(binPath)
	if err != nil {
		return nil, fmt.Errorf("objpcln: open ELF %s: %w", binPath, err)
	}
	defer ef.Close()

	syms, err := ef.Symbols()
	if err != nil {
		if errors.Is(err, elf.ErrNoSymbols) {
			return nil, nil
		}
		return nil, fmt.Errorf("objpcln: read ELF symbols %s: %w", binPath, err)
	}

	type rawSym struct {
		name  string
		value uint64
		size  uint64
		sec   elf.SectionIndex
	}
	bySec := make(map[elf.SectionIndex][]rawSym)
	for _, s := range syms {
		if int(s.Section) <= 0 || int(s.Section) >= len(ef.Sections) || s.Name == "" {
			continue
		}
		if ef.Sections[s.Section].Flags&elf.SHF_EXECINSTR == 0 {
			continue
		}
		bySec[s.Section] = append(bySec[s.Section], rawSym{name: s.Name, value: s.Value, size: s.Size, sec: s.Section})
	}

	out := make(map[string]LinkedSymbol)
	for secIdx, list := range bySec {
		slices.SortFunc(list, func(a, b rawSym) int {
			if a.value != b.value {
				if a.value < b.value {
					return -1
				}
				return 1
			}
			return strings.Compare(a.name, b.name)
		})
		sec := ef.Sections[secIdx]
		secEnd := sec.Addr + sec.Size
		nextAddr := computeNextGreaterAddrs(list, secEnd, func(s rawSym) uint64 { return s.value })
		for i, rs := range list {
			sz := rs.size
			if sz == 0 && nextAddr[i] > rs.value {
				sz = nextAddr[i] - rs.value
			}
			out[rs.name] = LinkedSymbol{Addr: rs.value, Size: uint32(sz)}
		}
	}
	return out, nil
}

// ExternalOptions supplies target metadata stamped into an external .pclntab header.
type ExternalOptions struct {
	GOOS            string
	GOARCH          string
	PtrSize         int
	FingerprintKind uint32
}

func lookupLinkedSymbol(syms map[string]LinkedSymbol, asmSym, origSym string) (LinkedSymbol, bool) {
	if len(syms) == 0 {
		return LinkedSymbol{}, false
	}
	if ls, ok := syms[asmSym]; ok {
		return ls, true
	}
	if trimmed := strings.TrimPrefix(asmSym, "_"); trimmed != asmSym {
		if ls, ok := syms[trimmed]; ok {
			return ls, true
		}
	}
	if origSym != "" {
		if ls, ok := syms[origSym]; ok {
			return ls, true
		}
		if ls, ok := syms["_"+origSym]; ok {
			return ls, true
		}
	}
	return LinkedSymbol{}, false
}

// BuildExternalPCLN assembles the external <output>.pclntab sidecar by
// joining per-CGU encoded PCLN units against linkedSyms and recording a
// binary pairing identifier (Mach-O LC_UUID or ELF NT_GNU_BUILD_ID when
// present, falling back to executable SHA-256) plus a trailer SHA-256 checksum
// for staleness and corruption detection.
func BuildExternalPCLN(binPath string, linkedSyms map[string]LinkedSymbol, units [][]byte, opts ExternalOptions) ([]byte, error) {
	fp, fpKind, err := ReadBinaryFingerprint(binPath)
	if err != nil {
		return nil, fmt.Errorf("objpcln: fingerprint binary %s: %w", binPath, err)
	}
	opts.FingerprintKind = fpKind
	return BuildExternalPCLNWithFingerprint(fp, linkedSyms, units, opts)
}

// BuildExternalPCLNWithFingerprint builds the external .pclntab binary image
// using a caller-supplied binary pairing fingerprint.
func BuildExternalPCLNWithFingerprint(fingerprint [32]byte, linkedSyms map[string]LinkedSymbol, units [][]byte, opts ExternalOptions) ([]byte, error) {
	var anchorPC uint64
	if ls, ok := lookupLinkedSymbol(linkedSyms, "_"+AnchorSymbol, AnchorSymbol); ok {
		anchorPC = ls.Addr
	}

	type joinedFunc struct {
		linkedPC uint64
		fnSize   uint32
		flags    uint32
		payload  []byte
	}
	var joined []joinedFunc
	for _, rawUnit := range units {
		if len(rawUnit) == 0 {
			continue
		}
		funcs, err := DecodeUnit(rawUnit)
		if err != nil {
			return nil, err
		}
		for _, uf := range funcs {
			ls, ok := lookupLinkedSymbol(linkedSyms, uf.AsmSym, uf.OrigSym)
			if !ok || ls.Addr == 0 {
				continue
			}
			sz := ls.Size
			if sz == 0 {
				sz = uf.FnSize
			}
			joined = append(joined, joinedFunc{
				linkedPC: ls.Addr,
				fnSize:   sz,
				flags:    uf.Flags,
				payload:  uf.Payload,
			})
		}
	}

	slices.SortFunc(joined, func(a, b joinedFunc) int {
		if a.linkedPC != b.linkedPC {
			if a.linkedPC < b.linkedPC {
				return -1
			}
			return 1
		}
		if a.fnSize != b.fnSize {
			if a.fnSize > b.fnSize {
				return -1
			}
			return 1
		}
		return bytes.Compare(a.payload, b.payload)
	})
	dedup := joined[:0]
	for _, jf := range joined {
		if len(dedup) > 0 && dedup[len(dedup)-1].linkedPC == jf.linkedPC {
			continue
		}
		dedup = append(dedup, jf)
	}

	recs := make([]*FuncRecord, len(dedup))
	for i, jf := range dedup {
		pl, _, err := DecodePayload(jf.payload)
		if err != nil {
			return nil, fmt.Errorf("objpcln: decode unit payload for external pclntab: %w", err)
		}
		recs[i] = &FuncRecord{
			GoName:    pl.GoName,
			FnSize:    jf.fnSize,
			Flags:     jf.flags,
			Files:     pl.Files,
			Lines:     pl.Lines,
			InlNames:  pl.InlNames,
			InlRanges: pl.InlRanges,
		}
	}
	batch := EncodeCompactBatchForExternal(recs)

	var payloadBuf bytes.Buffer
	hasRoot := batch.Pool != nil && batch.Pool.Root != ""
	if hasRoot {
		payloadBuf.WriteString(batch.Pool.Root)
		payloadBuf.WriteByte(0)
	}
	poolOff := int64(payloadBuf.Len())
	if batch.Pool != nil && len(batch.Pool.Bytes) > 0 {
		poolBytes := slices.Clone(batch.Pool.Bytes)
		if hasRoot {
			binary.LittleEndian.PutUint32(poolBytes[0:4], uint32(int32(0-poolOff)))
		}
		payloadBuf.Write(poolBytes)
	}

	entries := make([]ExternalEntry, len(dedup))
	for i, jf := range dedup {
		cp := batch.Payloads[i]
		payOff := int64(payloadBuf.Len())
		pBytes := slices.Clone(cp.Bytes)
		if cp.HasPoolRel {
			binary.LittleEndian.PutUint32(pBytes[1:5], uint32(int32(poolOff-(payOff+1))))
		}
		payloadBuf.Write(pBytes)
		entries[i] = ExternalEntry{
			LinkedPC:      jf.linkedPC,
			FnSize:        jf.fnSize,
			Flags:         cp.Flags,
			PayloadOffset: uint32(payOff),
			PayloadLen:    uint32(len(pBytes)),
		}
	}

	totalLen := ExternalHeaderSize + len(entries)*ExternalEntrySize + payloadBuf.Len() + ExternalTrailerSize
	if totalLen > ExternalMaxSize {
		return nil, fmt.Errorf("objpcln: external pclntab size %d exceeds maximum %d", totalLen, ExternalMaxSize)
	}

	var hdr ExternalHeader
	copy(hdr.Magic[:], ExternalMagic)
	hdr.Version = ExternalVersion
	hdr.Flags = EncodeExternalFlagsWithFP(opts.GOOS, opts.GOARCH, opts.PtrSize, opts.FingerprintKind)
	hdr.Fingerprint = fingerprint
	hdr.AnchorPC = anchorPC
	hdr.EntryCount = uint32(len(entries))
	hdr.PayloadBytes = uint32(payloadBuf.Len())

	out := make([]byte, 0, totalLen)
	var hb bytes.Buffer
	hb.Grow(totalLen - ExternalTrailerSize)
	le := binary.LittleEndian
	_ = binary.Write(&hb, le, hdr)
	for _, ent := range entries {
		_ = binary.Write(&hb, le, ent)
	}
	hb.Write(payloadBuf.Bytes())

	body := hb.Bytes()
	sum := sha256.Sum256(body)
	out = append(out, body...)
	out = append(out, sum[:]...)
	return out, nil
}

// WriteExternalPCLN writes sidecarData atomically to sidecarPath.
func WriteExternalPCLN(sidecarPath string, sidecarData []byte) error {
	dir := filepath.Dir(sidecarPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("objpcln: create sidecar dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".llgo-pclntab-*")
	if err != nil {
		return fmt.Errorf("objpcln: create temp sidecar: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(sidecarData); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("objpcln: write sidecar: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("objpcln: chmod sidecar: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("objpcln: close sidecar: %w", err)
	}
	if err := os.Rename(tmpPath, sidecarPath); err != nil {
		return fmt.Errorf("objpcln: publish sidecar %s: %w", sidecarPath, err)
	}
	cleanup = false
	return nil
}

// ParseAndVerifyExternalPCLN parses and validates an external .pclntab
// image (magic, version, file bounds, trailer SHA-256, optional binary pairing
// fingerprint when binData is non-nil, sorted entries, and every payload's
// ULEB128 framing). Note that the sidecar is untrusted local input: these
// checks detect corruption and stale sidecars rather than cryptographic
// authenticity against a local writer who owns the executable.
func ParseAndVerifyExternalPCLN(sidecarData, binData []byte) (*ExternalHeader, []ExternalEntry, []byte, error) {
	if len(sidecarData) < ExternalHeaderSize+ExternalTrailerSize || len(sidecarData) > ExternalMaxSize {
		return nil, nil, nil, fmt.Errorf("objpcln: invalid external pclntab size %d", len(sidecarData))
	}
	bodyLen := len(sidecarData) - ExternalTrailerSize
	wantSum := sha256.Sum256(sidecarData[:bodyLen])
	if !bytes.Equal(wantSum[:], sidecarData[bodyLen:]) {
		return nil, nil, nil, errors.New("objpcln: external pclntab checksum mismatch")
	}

	var hdr ExternalHeader
	le := binary.LittleEndian
	if err := binary.Read(bytes.NewReader(sidecarData[:ExternalHeaderSize]), le, &hdr); err != nil {
		return nil, nil, nil, err
	}
	if string(hdr.Magic[:]) != ExternalMagic {
		return nil, nil, nil, fmt.Errorf("objpcln: bad magic %q", string(hdr.Magic[:]))
	}
	if hdr.Version != ExternalVersion {
		return nil, nil, nil, fmt.Errorf("objpcln: unsupported version %d", hdr.Version)
	}
	fpKind := ExternalFingerprintKind(hdr.Flags)
	if fpKind > ExternalFPELFBuildID {
		return nil, nil, nil, fmt.Errorf("objpcln: unsupported fingerprint kind %d", fpKind)
	}
	if binData != nil {
		binFP, ok := computeBinaryFingerprintBytes(binData, fpKind)
		if !ok || binFP != hdr.Fingerprint {
			return nil, nil, nil, errors.New("objpcln: binary fingerprint mismatch (stale sidecar)")
		}
	}

	entBytes := uint64(hdr.EntryCount) * ExternalEntrySize
	expectedBody := uint64(ExternalHeaderSize) + entBytes + uint64(hdr.PayloadBytes)
	if expectedBody != uint64(bodyLen) {
		return nil, nil, nil, fmt.Errorf("objpcln: section sizes mismatch (%d != %d)", expectedBody, bodyLen)
	}

	entries := make([]ExternalEntry, hdr.EntryCount)
	entStart := ExternalHeaderSize
	for i := range entries {
		off := entStart + i*ExternalEntrySize
		entries[i] = ExternalEntry{
			LinkedPC:      le.Uint64(sidecarData[off : off+8]),
			FnSize:        le.Uint32(sidecarData[off+8 : off+12]),
			Flags:         le.Uint32(sidecarData[off+12 : off+16]),
			PayloadOffset: le.Uint32(sidecarData[off+16 : off+20]),
			PayloadLen:    le.Uint32(sidecarData[off+20 : off+24]),
		}
		if i > 0 && entries[i].LinkedPC <= entries[i-1].LinkedPC {
			return nil, nil, nil, errors.New("objpcln: external entries not strictly sorted by PC")
		}
		if uint64(entries[i].PayloadOffset)+uint64(entries[i].PayloadLen) > uint64(hdr.PayloadBytes) {
			return nil, nil, nil, errors.New("objpcln: entry payload out of bounds")
		}
	}

	payloadStart := entStart + int(entBytes)
	payloads := sidecarData[payloadStart : payloadStart+int(hdr.PayloadBytes)]
	validatedPools := make(map[uint64]uint64, 1)
	for i, e := range entries {
		if e.Flags&FlagCompact != 0 {
			if err := ValidateCompactPayload(payloads, uint64(e.PayloadOffset), uint64(e.PayloadLen), e.Flags, validatedPools); err != nil {
				return nil, nil, nil, fmt.Errorf("objpcln: invalid compact payload for entry %d: %w", i, err)
			}
			continue
		}
		if err := ValidatePayload(payloads[e.PayloadOffset : e.PayloadOffset+e.PayloadLen]); err != nil {
			return nil, nil, nil, fmt.Errorf("objpcln: invalid payload for entry %d: %w", i, err)
		}
	}
	return &hdr, entries, payloads, nil
}
