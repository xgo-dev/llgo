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

// Package wasmpack implements pure-Go WebAssembly binary packaging and sidecar
// tooling with zero external dependencies:
//   - WebAssembly section parsing, validation, custom section read/write, and
//     metadata stripping (shared with internal/wasmworkers).
//   - DWARF stripping and externalization following WebAssembly tool-conventions
//     `build_id` and `external_debug_info` custom sections.
//   - Pure-Go DWARF `.debug_line` to Source Map v3 (`.wasm.map`) generation
//     and `sourceMappingURL` injection.
//   - External `.pclntab` sidecar extraction (`LLGOPCLN` v1 container format)
//     and ES module loader generation.
//   - Bundle packaging into a deployable output directory with optional browser
//     HTML/JS/worker/filesystem glue and a JSON manifest.
package wasmpack

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	// SectionIDCustom is the WebAssembly custom section identifier.
	SectionIDCustom byte = 0
	// SectionIDImport is the WebAssembly import section identifier.
	SectionIDImport byte = 2
	// SectionIDFunc is the WebAssembly function section identifier.
	SectionIDFunc byte = 3
	// SectionIDMemory is the WebAssembly memory section identifier.
	SectionIDMemory byte = 5
	// SectionIDCode is the WebAssembly code section identifier.
	SectionIDCode byte = 10

	// ExternalDebugInfoSection is the tool-conventions external DWARF URL section.
	ExternalDebugInfoSection = "external_debug_info"
	// BuildIDSection is the tool-conventions build identity custom section.
	BuildIDSection = "build_id"
	// SourceMappingURLSection is the WebAssembly source map URL custom section.
	SourceMappingURLSection = "sourceMappingURL"
	// PclntabCustomSection is the LLGo runtime PCLN custom section name.
	PclntabCustomSection = ".llgo_pcln"
	// LegacyPclntabCustomSection is the alternate LLGo Wasm PCLN custom section name.
	LegacyPclntabCustomSection = "llgo.pclntab"
	// CoroOwnersCustomSection stores link-concatenable sym\x00owner\x00 pairs for Wasm resume functions.
	CoroOwnersCustomSection = "llgo.coro_owners"
)

var wasmMagicHeader = []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}

// Section describes one parsed WebAssembly module section.
type Section struct {
	ID            byte
	Name          string // Populated when ID == SectionIDCustom.
	Offset        int    // Byte offset of the section header inside the module.
	PayloadOffset int    // Byte offset of Content inside the module.
	Raw           []byte // Complete encoded section bytes (id + size + payload).
	Content       []byte // Section payload bytes (after custom name for custom sections).
}

// FuncBodySpan describes one defined function body in the WebAssembly code section.
type FuncBodySpan struct {
	FuncIndex  uint32 // Global WebAssembly function index (importedFuncs + bodyIdx).
	CodeOffset uint64 // Byte offset of body contents from start of the Wasm module.
	Size       uint32 // Byte length of the function body contents.
}

// WasmCodeInfo summarizes function and address-width layout extracted from a module.
type WasmCodeInfo struct {
	CodePayloadOffset int
	ImportedFuncs     uint32
	Bodies            []FuncBodySpan
	Is64Bit           bool
}

func readULEB32(raw []byte, off *int) (uint32, error) {
	var val uint32
	for shift := uint(0); shift < 35; shift += 7 {
		if *off >= len(raw) {
			return 0, errors.New("wasmpack: truncated varuint32")
		}
		b := raw[*off]
		(*off)++
		if shift == 28 && b > 0x0f {
			return 0, errors.New("wasmpack: varuint32 overflow")
		}
		val |= uint32(b&0x7f) << shift
		if b&0x80 == 0 {
			return val, nil
		}
	}
	return 0, errors.New("wasmpack: invalid varuint32")
}

func readULEB64(raw []byte, off *int) (uint64, error) {
	var val uint64
	for shift := uint(0); shift < 70; shift += 7 {
		if *off >= len(raw) {
			return 0, errors.New("wasmpack: truncated varuint64")
		}
		b := raw[*off]
		(*off)++
		if shift == 63 && b > 0x01 {
			return 0, errors.New("wasmpack: varuint64 overflow")
		}
		val |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return val, nil
		}
	}
	return 0, errors.New("wasmpack: invalid varuint64")
}

func appendULEB32(dst []byte, val uint32) []byte {
	for {
		b := byte(val & 0x7f)
		val >>= 7
		if val != 0 {
			b |= 0x80
		}
		dst = append(dst, b)
		if val == 0 {
			return dst
		}
	}
}

func readWasmName(raw []byte, off *int) (string, error) {
	size, err := readULEB32(raw, off)
	if err != nil {
		return "", err
	}
	if uint64(size) > uint64(len(raw)-*off) {
		return "", errors.New("wasmpack: truncated name")
	}
	name := raw[*off : *off+int(size)]
	*off += int(size)
	if !utf8.Valid(name) {
		return "", errors.New("wasmpack: invalid UTF-8 name")
	}
	return string(name), nil
}

// ParseSections validates the WebAssembly binary header and parses all top-level sections.
func ParseSections(raw []byte) ([]Section, error) {
	if len(raw) < len(wasmMagicHeader) || !bytes.Equal(raw[:len(wasmMagicHeader)], wasmMagicHeader) {
		return nil, errors.New("wasmpack: invalid WebAssembly magic/version header")
	}
	var secs []Section
	for off := len(wasmMagicHeader); off < len(raw); {
		start := off
		id := raw[off]
		off++
		size, err := readULEB32(raw, &off)
		if err != nil {
			return nil, fmt.Errorf("wasmpack: section %d length: %w", id, err)
		}
		if uint64(size) > uint64(len(raw)-off) {
			return nil, fmt.Errorf("wasmpack: truncated section %d payload", id)
		}
		end := off + int(size)
		sec := Section{
			ID:            id,
			Offset:        start,
			PayloadOffset: off,
			Raw:           raw[start:end],
			Content:       raw[off:end],
		}
		if id == SectionIDCustom {
			pOff := off
			sec.Name, err = readWasmName(raw[:end], &pOff)
			if err != nil {
				return nil, fmt.Errorf("wasmpack: custom section header: %w", err)
			}
			sec.Content = raw[pOff:end]
			sec.PayloadOffset = pOff
		}
		secs = append(secs, sec)
		off = end
	}
	return secs, nil
}

// IsDWARFSection reports whether name identifies a WebAssembly DWARF custom section.
func IsDWARFSection(name string) bool {
	return strings.HasPrefix(name, ".debug_") ||
		strings.HasPrefix(name, ".zdebug_") ||
		strings.HasPrefix(name, "reloc..debug_") ||
		strings.HasPrefix(name, "reloc..zdebug_")
}

// AppendCustomSection appends a length-prefixed WebAssembly custom section to dst.
func AppendCustomSection(dst []byte, name string, content []byte) []byte {
	payload := appendULEB32(nil, uint32(len(name)))
	payload = append(payload, name...)
	payload = append(payload, content...)
	dst = append(dst, SectionIDCustom)
	dst = appendULEB32(dst, uint32(len(payload)))
	return append(dst, payload...)
}

func encodeStringContent(s string) []byte {
	out := appendULEB32(nil, uint32(len(s)))
	return append(out, s...)
}

func encodeBytesContent(b []byte) []byte {
	out := appendULEB32(nil, uint32(len(b)))
	return append(out, b...)
}

// CustomSection extracts the content of the named custom section, if present.
// It returns an error if multiple custom sections share the same name.
func CustomSection(module []byte, name string) ([]byte, bool, error) {
	secs, err := ParseSections(module)
	if err != nil {
		return nil, false, err
	}
	var out []byte
	found := false
	for _, s := range secs {
		if s.ID != SectionIDCustom || s.Name != name {
			continue
		}
		if found {
			return nil, false, fmt.Errorf("wasmpack: duplicate custom section %q", name)
		}
		out = bytes.Clone(s.Content)
		found = true
	}
	return out, found, nil
}

// SetCustomSection replaces any existing custom sections named name and appends
// a new custom section with content.
func SetCustomSection(module []byte, name string, content []byte) ([]byte, error) {
	if !utf8.ValidString(name) {
		return nil, errors.New("wasmpack: custom section name must be valid UTF-8")
	}
	secs, err := ParseSections(module)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(module)+len(name)+len(content)+16)
	out = append(out, wasmMagicHeader...)
	for _, s := range secs {
		if s.ID == SectionIDCustom && s.Name == name {
			continue
		}
		out = append(out, s.Raw...)
	}
	return AppendCustomSection(out, name, content), nil
}

// RemoveCustomSections removes all custom sections matching any of names.
func RemoveCustomSections(module []byte, names ...string) ([]byte, error) {
	secs, err := ParseSections(module)
	if err != nil {
		return nil, err
	}
	drop := make(map[string]bool, len(names))
	for _, n := range names {
		drop[n] = true
	}
	out := make([]byte, 0, len(module))
	out = append(out, wasmMagicHeader...)
	for _, s := range secs {
		if s.ID == SectionIDCustom && drop[s.Name] {
			continue
		}
		out = append(out, s.Raw...)
	}
	return out, nil
}

// StripMetadata removes optional debugger metadata custom sections from a
// WebAssembly binary while preserving code, data, build_id, external_debug_info,
// runtime PCLN custom sections, and target_features:
//   - Always removes "name", DWARF sections (".debug_*", ".zdebug_*", "reloc..debug_*",
//     "reloc..zdebug_*"), and "sourceMappingURL".
//   - When stripProducers is true, also removes "producers".
func StripMetadata(module []byte, stripProducers bool) ([]byte, error) {
	secs, err := ParseSections(module)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(module))
	out = append(out, wasmMagicHeader...)
	for _, s := range secs {
		if s.ID == SectionIDCustom && shouldStripMetadataSection(s.Name, stripProducers) {
			continue
		}
		out = append(out, s.Raw...)
	}
	return out, nil
}

func shouldStripMetadataSection(name string, stripProducers bool) bool {
	if name == "name" || name == SourceMappingURLSection || name == CoroOwnersCustomSection || IsDWARFSection(name) {
		return true
	}
	return stripProducers && name == "producers"
}

// HasDWARF reports whether module contains any WebAssembly DWARF custom section.
func HasDWARF(module []byte) (bool, error) {
	secs, err := ParseSections(module)
	if err != nil {
		return false, err
	}
	for _, s := range secs {
		if s.ID == SectionIDCustom && IsDWARFSection(s.Name) {
			return true, nil
		}
	}
	return false, nil
}

// BuildID extracts the WebAssembly tool-conventions `build_id` custom section if present.
func BuildID(module []byte) ([]byte, bool, error) {
	content, ok, err := CustomSection(module, BuildIDSection)
	if err != nil || !ok {
		return nil, ok, err
	}
	off := 0
	n, err := readULEB32(content, &off)
	if err != nil || int(n) != len(content)-off {
		return nil, false, errors.New("wasmpack: malformed build_id custom section")
	}
	return bytes.Clone(content[off:]), true, nil
}

// SetBuildID replaces or appends the tool-conventions `build_id` custom section.
func SetBuildID(module, id []byte) ([]byte, error) {
	if len(id) == 0 {
		return nil, errors.New("wasmpack: build_id must not be empty")
	}
	return SetCustomSection(module, BuildIDSection, encodeBytesContent(id))
}

// ExternalDebugURL extracts the URL stored in the `external_debug_info` custom section, if any.
func ExternalDebugURL(module []byte) (string, bool, error) {
	content, ok, err := CustomSection(module, ExternalDebugInfoSection)
	if err != nil || !ok {
		return "", ok, err
	}
	off := 0
	url, err := readWasmName(content, &off)
	if err != nil || off != len(content) {
		return "", false, errors.New("wasmpack: malformed external_debug_info custom section")
	}
	return url, true, nil
}

// SourceMapURL extracts the URL stored in the `sourceMappingURL` custom section, if any.
func SourceMapURL(module []byte) (string, bool, error) {
	content, ok, err := CustomSection(module, SourceMappingURLSection)
	if err != nil || !ok {
		return "", ok, err
	}
	off := 0
	url, err := readWasmName(content, &off)
	if err != nil || off != len(content) {
		return "", false, errors.New("wasmpack: malformed sourceMappingURL custom section")
	}
	return url, true, nil
}

// StripDWARF removes all DWARF, external_debug_info, and sourceMappingURL custom sections.
func StripDWARF(module []byte) ([]byte, error) {
	secs, err := ParseSections(module)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(module))
	out = append(out, wasmMagicHeader...)
	for _, s := range secs {
		if s.ID == SectionIDCustom &&
			(IsDWARFSection(s.Name) || s.Name == ExternalDebugInfoSection || s.Name == SourceMappingURLSection || s.Name == CoroOwnersCustomSection) {
			continue
		}
		out = append(out, s.Raw...)
	}
	return out, nil
}

// ExternalizeDWARF splits a WebAssembly module with DWARF into:
//   - deployed: stripped of `.debug_*` sections, tagged with `build_id` and
//     `external_debug_info` pointing to debugRef.
//   - debugMod: full debug module containing all sections and matching `build_id`
//     (suitable for Chrome DWARF ext, LLDB, or Wasmtime).
func ExternalizeDWARF(module []byte, debugRef string) (deployed []byte, debugMod []byte, err error) {
	if strings.TrimSpace(debugRef) == "" || !utf8.ValidString(debugRef) {
		return nil, nil, errors.New("wasmpack: external debug URL must be non-empty UTF-8")
	}
	secs, err := ParseSections(module)
	if err != nil {
		return nil, nil, err
	}
	id, hasID, err := BuildID(module)
	if err != nil {
		return nil, nil, err
	}

	foundDWARF := false
	for _, s := range secs {
		if s.ID == SectionIDCustom && IsDWARFSection(s.Name) {
			foundDWARF = true
			break
		}
	}
	if !foundDWARF {
		return nil, nil, errors.New("wasmpack: module contains no DWARF sections")
	}

	if !hasID {
		h := sha256.New()
		h.Write(wasmMagicHeader)
		for _, s := range secs {
			if s.ID == SectionIDCustom &&
				(IsDWARFSection(s.Name) || s.Name == ExternalDebugInfoSection ||
					s.Name == SourceMappingURLSection || s.Name == BuildIDSection) {
				continue
			}
			h.Write(s.Raw)
		}
		sum := h.Sum(nil)
		id = sum[:16]
	}

	deployed = make([]byte, 0, len(module))
	deployed = append(deployed, wasmMagicHeader...)
	debugMod = make([]byte, 0, len(module)+64)
	debugMod = append(debugMod, wasmMagicHeader...)

	for _, s := range secs {
		if s.ID == SectionIDCustom && s.Name == ExternalDebugInfoSection {
			continue
		}
		debugMod = append(debugMod, s.Raw...)
		if s.ID == SectionIDCustom && IsDWARFSection(s.Name) {
			continue
		}
		deployed = append(deployed, s.Raw...)
	}
	if !hasID {
		bidContent := encodeBytesContent(id)
		deployed = AppendCustomSection(deployed, BuildIDSection, bidContent)
		debugMod = AppendCustomSection(debugMod, BuildIDSection, bidContent)
	}
	deployed = AppendCustomSection(deployed, ExternalDebugInfoSection, encodeStringContent(debugRef))
	return deployed, debugMod, nil
}

// VerifyExternalDebug checks that debugMod matches deployed: matching build_id
// (when present on either), DWARF present in debugMod and absent from deployed,
// and identical non-DWARF sections.
func VerifyExternalDebug(deployed, debugMod []byte) error {
	dID, hasDID, err := BuildID(deployed)
	if err != nil {
		return err
	}
	sID, hasSID, err := BuildID(debugMod)
	if err != nil {
		return err
	}
	if hasDID != hasSID || (hasDID && !bytes.Equal(dID, sID)) {
		return errors.New("wasmpack: external debug module build_id mismatch")
	}
	if has, err := HasDWARF(deployed); err != nil {
		return err
	} else if has {
		return errors.New("wasmpack: deployed module still contains DWARF sections")
	}
	if has, err := HasDWARF(debugMod); err != nil {
		return err
	} else if !has {
		return errors.New("wasmpack: external debug module contains no DWARF sections")
	}
	a, err := StripDWARF(deployed)
	if err != nil {
		return err
	}
	b, err := StripDWARF(debugMod)
	if err != nil {
		return err
	}
	if !bytes.Equal(a, b) {
		return errors.New("wasmpack: external debug module code/data does not match deployed module")
	}
	return nil
}

// AttachSourceMapURL replaces or removes (when mapURL is empty) the WebAssembly
// `sourceMappingURL` custom section.
func AttachSourceMapURL(module []byte, mapURL string) ([]byte, error) {
	if !utf8.ValidString(mapURL) {
		return nil, errors.New("wasmpack: sourceMappingURL must be valid UTF-8")
	}
	secs, err := ParseSections(module)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(module)+len(mapURL)+32)
	out = append(out, wasmMagicHeader...)
	for _, s := range secs {
		if s.ID == SectionIDCustom && s.Name == SourceMappingURLSection {
			continue
		}
		out = append(out, s.Raw...)
	}
	if strings.TrimSpace(mapURL) != "" {
		out = AppendCustomSection(out, SourceMappingURLSection, encodeStringContent(mapURL))
	}
	return out, nil
}

// InspectCodeInfo parses the import, memory, and code sections to recover the
// code section offset, wasm64 flag, imported function count, and defined body spans.
func InspectCodeInfo(module []byte) (*WasmCodeInfo, error) {
	secs, err := ParseSections(module)
	if err != nil {
		return nil, err
	}
	info := &WasmCodeInfo{CodePayloadOffset: -1}
	for _, s := range secs {
		switch s.ID {
		case SectionIDImport:
			impFuncs, mem64 := parseImportSection(s.Content)
			info.ImportedFuncs += impFuncs
			if mem64 {
				info.Is64Bit = true
			}
		case SectionIDMemory:
			if parseMemoryIs64Bit(s.Content) {
				info.Is64Bit = true
			}
		case SectionIDCode:
			if info.CodePayloadOffset < 0 {
				info.CodePayloadOffset = s.PayloadOffset
				info.Bodies = parseCodeBodies(s.Content, s.PayloadOffset, info.ImportedFuncs)
			}
		}
	}
	return info, nil
}

func parseImportSection(raw []byte) (funcCount uint32, mem64 bool) {
	off := 0
	n, err := readULEB32(raw, &off)
	if err != nil {
		return 0, false
	}
	for range n {
		if _, err := readWasmName(raw, &off); err != nil {
			return funcCount, mem64
		}
		if _, err := readWasmName(raw, &off); err != nil {
			return funcCount, mem64
		}
		if off >= len(raw) {
			return funcCount, mem64
		}
		kind := raw[off]
		off++
		switch kind {
		case 0: // func
			if _, err := readULEB32(raw, &off); err != nil {
				return funcCount, mem64
			}
			funcCount++
		case 1: // table
			if off >= len(raw) {
				return funcCount, mem64
			}
			off++ // elem reftype
			if _, ok := skipWasmLimits(raw, &off); !ok {
				return funcCount, mem64
			}
		case 2: // memory
			is64, ok := skipWasmLimits(raw, &off)
			if !ok {
				return funcCount, mem64
			}
			if is64 {
				mem64 = true
			}
		case 3: // global
			if off+2 > len(raw) {
				return funcCount, mem64
			}
			off += 2
		case 4: // tag
			if off >= len(raw) {
				return funcCount, mem64
			}
			off++
			if _, err := readULEB32(raw, &off); err != nil {
				return funcCount, mem64
			}
		default:
			return funcCount, mem64
		}
	}
	return funcCount, mem64
}

func skipWasmLimits(raw []byte, off *int) (is64 bool, ok bool) {
	flags, err := readULEB32(raw, off)
	if err != nil {
		return false, false
	}
	is64 = flags&0x04 != 0
	if is64 {
		if _, err := readULEB64(raw, off); err != nil {
			return false, false
		}
		if flags&0x01 != 0 {
			if _, err := readULEB64(raw, off); err != nil {
				return false, false
			}
		}
	} else {
		if _, err := readULEB32(raw, off); err != nil {
			return false, false
		}
		if flags&0x01 != 0 {
			if _, err := readULEB32(raw, off); err != nil {
				return false, false
			}
		}
	}
	if flags&0x08 != 0 {
		if _, err := readULEB32(raw, off); err != nil {
			return false, false
		}
	}
	return is64, true
}

func parseMemoryIs64Bit(raw []byte) bool {
	off := 0
	n, err := readULEB32(raw, &off)
	if err != nil || n == 0 || off >= len(raw) {
		return false
	}
	flags, err := readULEB32(raw, &off)
	return err == nil && flags&0x04 != 0
}

func parseCodeBodies(raw []byte, codePayloadOff int, importedFuncs uint32) []FuncBodySpan {
	off := 0
	count, err := readULEB32(raw, &off)
	if err != nil || count == 0 {
		return nil
	}
	bodies := make([]FuncBodySpan, 0, min(int(count), len(raw)))
	for i := uint32(0); i < count && off < len(raw); i++ {
		bodySize, err := readULEB32(raw, &off)
		if err != nil || uint64(bodySize) > uint64(len(raw)-off) {
			break
		}
		bodies = append(bodies, FuncBodySpan{
			FuncIndex:  importedFuncs + i,
			CodeOffset: uint64(codePayloadOff + off),
			Size:       bodySize,
		})
		off += int(bodySize)
	}
	return bodies
}
