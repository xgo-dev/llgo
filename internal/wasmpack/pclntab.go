/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package wasmpack

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
)

// External .pclntab binary container constants kept in lockstep with
// internal/objpcln/format.go and internal/runtime/overlay/_files/runtime/pclntab_external.go.
const (
	PclntabMagicString  = "LLGOPCLN"
	PclntabVersion      = uint32(1)
	PclntabHeaderSize   = 64
	PclntabEntrySize    = 24
	PclntabTrailerSize  = 32
	PclntabMaxSize      = 64 << 20
	PclntabFlag64Bit    = uint32(1 << 0)
	PclntabOSWasm       = uint32(3)
	PclntabArchWasm     = uint32(3)
	PclntabFPShift      = uint32(7)
	PclntabFPMask       = uint32(3 << PclntabFPShift)
	PclntabFPFileSHA256 = uint32(0)
)

// PclntabSidecarMagic identifies an external LLGo `.pclntab` sidecar container.
var PclntabSidecarMagic = [8]byte{'L', 'L', 'G', 'O', 'P', 'C', 'L', 'N'}

// PclntabLine maps a PC offset inside a function to a file table index and line number.
type PclntabLine struct {
	PCOff   uint32
	FileIdx uint32
	Line    uint32
}

// PclntabInlinedSite describes one inlined subroutine PC range inside a function.
type PclntabInlinedSite struct {
	StartOff    uint32
	EndOff      uint32
	NameIdx     uint32
	CallFileIdx uint32
	CallLine    uint32
	ParentIdx   int32
}

// PclntabEntry maps a WebAssembly code offset to a Go symbol, line table, and inline tree.
type PclntabEntry struct {
	PC        uint64
	FnSize    uint32
	Flags     uint32
	FuncName  string
	File      string
	Line      uint32
	Files     []string
	Lines     []PclntabLine
	InlNames  []string
	InlRanges []PclntabInlinedSite
}

// PclntabSidecar is a read-only external PC-line symbol table in LLGo's
// `LLGOPCLN` v1 container format for WebAssembly targets.
type PclntabSidecar struct {
	Version     uint32
	Load        string // "lazy", "required", "background", or "none"
	Is64Bit     bool
	Fingerprint [32]byte
	AnchorPC    uint64
	Entries     []PclntabEntry
}

// ValidatePclntabLoadMode validates a -pclntab-load policy value.
func ValidatePclntabLoadMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "lazy":
		return "lazy", nil
	case "required":
		return "required", nil
	case "background":
		return "background", nil
	case "none":
		return "none", nil
	default:
		return "", fmt.Errorf("wasmpack: invalid pclntab load policy %q (valid: lazy, required, background, none)", mode)
	}
}

// NormalizePclntabLoadMode returns a normalized policy ("lazy" when empty/unknown).
func NormalizePclntabLoadMode(mode string) string {
	norm, err := ValidatePclntabLoadMode(mode)
	if err != nil {
		return "lazy"
	}
	return norm
}

// ExtractWasmFuncNames parses the WebAssembly `name` custom section (subsection 1: function names).
func ExtractWasmFuncNames(module []byte) map[uint32]string {
	secs, err := ParseSections(module)
	if err != nil {
		return nil
	}
	names := make(map[uint32]string)
	for _, s := range secs {
		if s.ID != SectionIDCustom || s.Name != "name" {
			continue
		}
		off := 0
		for off < len(s.Content) {
			subID := s.Content[off]
			off++
			subLen, err := readULEB32(s.Content, &off)
			if err != nil || int(subLen) > len(s.Content)-off {
				break
			}
			subEnd := off + int(subLen)
			if subID == 1 {
				count, err := readULEB32(s.Content, &off)
				if err == nil {
					for i := uint32(0); i < count && off < subEnd; i++ {
						idx, err := readULEB32(s.Content, &off)
						if err != nil {
							break
						}
						fnName, err := readWasmName(s.Content[:subEnd], &off)
						if err != nil {
							break
						}
						names[idx] = fnName
					}
				}
			}
			off = subEnd
		}
	}
	return names
}

// StripPclntabSections removes embedded `.llgo_pcln` and `llgo.pclntab` custom sections.
func StripPclntabSections(module []byte) ([]byte, error) {
	return RemoveCustomSections(module, PclntabCustomSection, LegacyPclntabCustomSection)
}

// BuildPclntabSidecar extracts function, line, and inline metadata from module
// into a compact LLGo external `.pclntab` sidecar (`LLGOPCLN` v1 format).
//
// Extraction checks:
//  1. An embedded `.llgo_pcln` or `llgo.pclntab` custom section carrying an
//     `LLGOPCLN` payload, if present.
//  2. DWARF `.debug_info` / `.debug_line` subprograms, line entries, and inline
//     call sites paired with WebAssembly `code` and `name` sections.
//  3. WebAssembly `code` section body spans paired with `name` section function
//     names when DWARF is absent.
//
// BuildPclntabSidecar extracts function, line, and inline metadata from module.
func BuildPclntabSidecar(module []byte, loadMode string) (*PclntabSidecar, error) {
	return BuildPclntabSidecarWithOwners(module, loadMode, nil)
}

// BuildPclntabSidecarWithOwners extracts function, line, and inline metadata
// from module, honoring both embedded "llgo.coro_owners" custom section pairs
// and any explicit origOwners overrides when formatting resume symbol names.
func BuildPclntabSidecarWithOwners(module []byte, loadMode string, origOwners map[string]string) (*PclntabSidecar, error) {
	load := NormalizePclntabLoadMode(loadMode)
	info, err := InspectCodeInfo(module)
	if err != nil {
		return nil, err
	}
	fp := sha256.Sum256(module)
	anchor := uint64(0)
	if info.CodePayloadOffset > 0 {
		anchor = uint64(info.CodePayloadOffset)
	}

	// 1. Honor embedded .llgo_pcln / llgo.pclntab custom section when already encoded.
	for _, secName := range []string{PclntabCustomSection, LegacyPclntabCustomSection} {
		data, ok, serr := CustomSection(module, secName)
		if serr == nil && ok && len(data) >= len(PclntabSidecarMagic) && bytes.Equal(data[:8], PclntabSidecarMagic[:]) {
			sc, derr := DecodePclntabSidecar(data)
			if derr != nil {
				return nil, fmt.Errorf("wasmpack: decode embedded %s section: %w", secName, derr)
			}
			sc.Load = load
			sc.Fingerprint = fp
			if sc.AnchorPC == 0 {
				sc.AnchorPC = anchor
			}
			if info.Is64Bit {
				sc.Is64Bit = true
			}
			return sc, nil
		}
	}

	sc := &PclntabSidecar{
		Version:     PclntabVersion,
		Load:        load,
		Is64Bit:     info.Is64Bit,
		Fingerprint: fp,
		AnchorPC:    anchor,
	}

	mergedOwners := ExtractWasmCoroOwners(module)
	if len(origOwners) > 0 {
		if mergedOwners == nil {
			mergedOwners = make(map[string]string, len(origOwners))
		}
		for k, v := range origOwners {
			mergedOwners[k] = v
		}
	}
	funcNames := ExtractWasmFuncNames(module)
	entries := extractDWARFPclntabEntries(module, info, funcNames, mergedOwners)
	if len(entries) == 0 {
		entries = extractCodeAndNameEntries(info, funcNames, mergedOwners)
	}
	sc.Entries = sortAndDedupPclntabEntries(entries)
	return sc, nil
}

// ExtractWasmCoroOwners decodes all NUL-delimited (sym, owner) pairs from
// every "llgo.coro_owners" custom section in module.
func ExtractWasmCoroOwners(module []byte) map[string]string {
	secs, err := ParseSections(module)
	if err != nil {
		return nil
	}
	var out map[string]string
	for _, s := range secs {
		if s.ID != SectionIDCustom || s.Name != CoroOwnersCustomSection {
			continue
		}
		data := s.Content
		for len(data) > 0 {
			i := bytes.IndexByte(data, 0)
			if i < 0 {
				break
			}
			sym := string(data[:i])
			data = data[i+1:]
			j := bytes.IndexByte(data, 0)
			if j < 0 {
				break
			}
			owner := string(data[:j])
			data = data[j+1:]
			if sym != "" && owner != "" {
				if out == nil {
					out = make(map[string]string)
				}
				out[sym] = owner
			}
		}
	}
	return out
}

// SetFingerprint re-binds the sidecar's pairing SHA-256 fingerprint to module.
// Call this after stripping or attaching custom sections to the deployed module.
func (s *PclntabSidecar) SetFingerprint(module []byte) {
	if s == nil {
		return
	}
	s.Fingerprint = sha256.Sum256(module)
}

// VerifyModule verifies that s matches the SHA-256 fingerprint of module.
func (s *PclntabSidecar) VerifyModule(module []byte) error {
	if s == nil {
		return errors.New("wasmpack: nil pclntab sidecar")
	}
	if sha256.Sum256(module) != s.Fingerprint {
		return errors.New("wasmpack: pclntab fingerprint mismatch (stale sidecar)")
	}
	return nil
}

// Encode serializes s into LLGo's standard external `.pclntab` container format
// (`LLGOPCLN` v1: 64B header, sorted 24B entries, ULEB128 payloads, 32B SHA-256 trailer).
func (s *PclntabSidecar) Encode() ([]byte, error) {
	if s == nil {
		return nil, errors.New("wasmpack: nil pclntab sidecar")
	}
	entries := sortAndDedupPclntabEntries(s.Entries)

	var payloadBuf bytes.Buffer
	type rawEnt struct {
		linkedPC uint64
		fnSize   uint32
		flags    uint32
		payOff   uint32
		payLen   uint32
	}
	rawEnts := make([]rawEnt, len(entries))
	for i := range entries {
		p := encodePclntabEntryPayload(&entries[i])
		off := uint32(payloadBuf.Len())
		payloadBuf.Write(p)
		rawEnts[i] = rawEnt{
			linkedPC: entries[i].PC,
			fnSize:   entries[i].FnSize,
			flags:    entries[i].Flags,
			payOff:   off,
			payLen:   uint32(len(p)),
		}
	}

	totalLen := PclntabHeaderSize + len(rawEnts)*PclntabEntrySize + payloadBuf.Len() + PclntabTrailerSize
	if totalLen > PclntabMaxSize {
		return nil, fmt.Errorf("wasmpack: pclntab size %d exceeds maximum %d", totalLen, PclntabMaxSize)
	}

	var flags uint32
	if s.Is64Bit {
		flags |= PclntabFlag64Bit
	}
	flags |= (PclntabOSWasm << 1) | (PclntabArchWasm << 4) | ((PclntabFPFileSHA256 << PclntabFPShift) & PclntabFPMask)

	ver := s.Version
	if ver == 0 {
		ver = PclntabVersion
	}

	var body bytes.Buffer
	body.Grow(totalLen - PclntabTrailerSize)
	le := binary.LittleEndian

	// 64-byte ExternalHeader
	body.Write(PclntabSidecarMagic[:])
	var u32 [4]byte
	var u64 [8]byte
	le.PutUint32(u32[:], ver)
	body.Write(u32[:])
	le.PutUint32(u32[:], flags)
	body.Write(u32[:])
	body.Write(s.Fingerprint[:])
	le.PutUint64(u64[:], s.AnchorPC)
	body.Write(u64[:])
	le.PutUint32(u32[:], uint32(len(rawEnts)))
	body.Write(u32[:])
	le.PutUint32(u32[:], uint32(payloadBuf.Len()))
	body.Write(u32[:])

	// 24-byte ExternalEntry records
	var eb [PclntabEntrySize]byte
	for _, re := range rawEnts {
		le.PutUint64(eb[0:8], re.linkedPC)
		le.PutUint32(eb[8:12], re.fnSize)
		le.PutUint32(eb[12:16], re.flags)
		le.PutUint32(eb[16:20], re.payOff)
		le.PutUint32(eb[20:24], re.payLen)
		body.Write(eb[:])
	}

	body.Write(payloadBuf.Bytes())
	bodyBytes := body.Bytes()
	sum := sha256.Sum256(bodyBytes)

	out := make([]byte, 0, totalLen)
	out = append(out, bodyBytes...)
	out = append(out, sum[:]...)
	return out, nil
}

// DecodePclntabSidecar parses and validates an `LLGOPCLN` v1 binary sidecar.
func DecodePclntabSidecar(data []byte) (*PclntabSidecar, error) {
	if len(data) < PclntabHeaderSize+PclntabTrailerSize || len(data) > PclntabMaxSize {
		return nil, fmt.Errorf("wasmpack: invalid .pclntab size %d", len(data))
	}
	if !bytes.Equal(data[:8], PclntabSidecarMagic[:]) {
		return nil, errors.New("wasmpack: invalid .pclntab sidecar magic")
	}
	bodyLen := len(data) - PclntabTrailerSize
	wantSum := sha256.Sum256(data[:bodyLen])
	if !bytes.Equal(wantSum[:], data[bodyLen:]) {
		return nil, errors.New("wasmpack: .pclntab checksum mismatch")
	}

	le := binary.LittleEndian
	ver := le.Uint32(data[8:12])
	if ver != PclntabVersion {
		return nil, fmt.Errorf("wasmpack: unsupported .pclntab version %d", ver)
	}
	flags := le.Uint32(data[12:16])
	var fp [32]byte
	copy(fp[:], data[16:48])
	anchorPC := le.Uint64(data[48:56])
	entryCount := le.Uint32(data[56:60])
	payloadBytes := le.Uint32(data[60:64])

	entBytes := uint64(entryCount) * PclntabEntrySize
	expectedBody := uint64(PclntabHeaderSize) + entBytes + uint64(payloadBytes)
	if expectedBody != uint64(bodyLen) {
		return nil, fmt.Errorf("wasmpack: .pclntab section sizes mismatch (%d != %d)", expectedBody, bodyLen)
	}

	sc := &PclntabSidecar{
		Version:     ver,
		Load:        "lazy",
		Is64Bit:     flags&PclntabFlag64Bit != 0,
		Fingerprint: fp,
		AnchorPC:    anchorPC,
		Entries:     make([]PclntabEntry, 0, entryCount),
	}

	payStart := PclntabHeaderSize + int(entBytes)
	payloads := data[payStart : payStart+int(payloadBytes)]
	var prevPC uint64
	for i := uint32(0); i < entryCount; i++ {
		off := PclntabHeaderSize + int(i)*PclntabEntrySize
		linkedPC := le.Uint64(data[off : off+8])
		fnSize := le.Uint32(data[off+8 : off+12])
		eFlags := le.Uint32(data[off+12 : off+16])
		payOff := le.Uint32(data[off+16 : off+20])
		payLen := le.Uint32(data[off+20 : off+24])
		if i > 0 && linkedPC <= prevPC {
			return nil, errors.New("wasmpack: .pclntab entries not strictly sorted by PC")
		}
		if uint64(payOff)+uint64(payLen) > uint64(len(payloads)) {
			return nil, errors.New("wasmpack: .pclntab entry payload out of bounds")
		}
		ent, err := decodePclntabEntryPayload(payloads[payOff : payOff+payLen])
		if err != nil {
			return nil, fmt.Errorf("wasmpack: decode .pclntab entry %d: %w", i, err)
		}
		ent.PC = linkedPC
		ent.FnSize = fnSize
		ent.Flags = eFlags
		sc.Entries = append(sc.Entries, ent)
		prevPC = linkedPC
	}
	return sc, nil
}

// RebindPclntabFile updates the pairing SHA-256 fingerprint of an existing
// `.pclntab` file on disk to match module. If pclntabPath does not exist, it returns nil.
func RebindPclntabFile(pclntabPath string, module []byte) error {
	raw, err := os.ReadFile(pclntabPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	sc, err := DecodePclntabSidecar(raw)
	if err != nil {
		return err
	}
	sc.SetFingerprint(module)
	encoded, err := sc.Encode()
	if err != nil {
		return err
	}
	return writeFileAtomic(pclntabPath, encoded, 0o644)
}

// LookupPC finds the entry covering pc and resolves its source file and line.
func (s *PclntabSidecar) LookupPC(pc uint64) (PclntabEntry, bool) {
	if s == nil || len(s.Entries) == 0 {
		return PclntabEntry{}, false
	}
	i := sort.Search(len(s.Entries), func(i int) bool {
		return s.Entries[i].PC > pc
	})
	if i == 0 {
		return PclntabEntry{}, false
	}
	ent := s.Entries[i-1]
	if ent.FnSize > 0 && pc >= ent.PC+uint64(ent.FnSize) {
		return PclntabEntry{}, false
	}
	if len(ent.Lines) > 0 {
		pcOff := uint32(pc - ent.PC)
		best := 0
		for j, le := range ent.Lines {
			if le.PCOff <= pcOff {
				best = j
			} else {
				break
			}
		}
		if int(ent.Lines[best].FileIdx) < len(ent.Files) {
			ent.File = ent.Files[ent.Lines[best].FileIdx]
		}
		ent.Line = ent.Lines[best].Line
	}
	return ent, true
}

// RenderPclntabJSLoader returns an ES module helper that fetches and caches the
// external `.pclntab` sidecar according to -pclntab-load (lazy, required, background, or none).
func RenderPclntabJSLoader(sidecarURL, loadMode string) string {
	mode := NormalizePclntabLoadMode(loadMode)
	return fmt.Sprintf(`// Generated by llgo wasmpack (-pclntab=external -pclntab-load=%s)
export const LLGO_PCLNTAB_URL = %q;
export const LLGO_PCLNTAB_LOAD = %q;

let _pclntabPromise = null;

export function loadLLGoPclntab(url = LLGO_PCLNTAB_URL) {
  if (LLGO_PCLNTAB_LOAD === "none") {
    return Promise.resolve(null);
  }
  if (!_pclntabPromise) {
    _pclntabPromise = fetch(url).then((resp) => {
      if (!resp.ok) {
        throw new Error("llgo: fetch pclntab failed: " + resp.status);
      }
      return resp.arrayBuffer();
    });
  }
  return _pclntabPromise;
}

export function readyLLGoPclntab() {
  if (LLGO_PCLNTAB_LOAD === "required") {
    return loadLLGoPclntab();
  }
  if (LLGO_PCLNTAB_LOAD === "background") {
    return loadLLGoPclntab().catch(() => null);
  }
  return Promise.resolve(null);
}

if (typeof fetch === "function") {
  if (LLGO_PCLNTAB_LOAD === "required") {
    void loadLLGoPclntab();
  } else if (LLGO_PCLNTAB_LOAD === "background") {
    void loadLLGoPclntab().catch(() => null);
  }
}
`, mode, sidecarURL, mode)
}
