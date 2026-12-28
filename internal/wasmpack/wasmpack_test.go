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
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeSection(id byte, payload []byte) []byte {
	var out []byte
	out = append(out, id)
	out = appendULEB32(out, uint32(len(payload)))
	return append(out, payload...)
}

func makeNameSection(entries map[uint32]string, order []uint32) []byte {
	var fnSub []byte
	fnSub = appendULEB32(fnSub, uint32(len(order)))
	for _, idx := range order {
		name := entries[idx]
		fnSub = appendULEB32(fnSub, idx)
		fnSub = appendULEB32(fnSub, uint32(len(name)))
		fnSub = append(fnSub, name...)
	}
	var nameSec []byte
	nameSec = append(nameSec, 1) // subsection 1: function names
	nameSec = appendULEB32(nameSec, uint32(len(fnSub)))
	nameSec = append(nameSec, fnSub...)
	return nameSec
}

func makeMinimalTestWasm(withDWARF bool) []byte {
	var buf []byte
	buf = append(buf, wasmMagicHeader...)
	// Memory section: 1 memory, wasm32 limits (flags=0, min=1).
	buf = append(buf, makeSection(SectionIDMemory, []byte{0x01, 0x00, 0x01})...)
	// Code section: 2 function bodies:
	//   body 0 (size 2): [0x00, 0x0b]
	//   body 1 (size 4): [0x00, 0x41, 0x2a, 0x0b]
	codePayload := []byte{0x02, 0x02, 0x00, 0x0b, 0x04, 0x00, 0x41, 0x2a, 0x0b}
	buf = append(buf, makeSection(SectionIDCode, codePayload)...)
	buf = AppendCustomSection(buf, "name", makeNameSection(
		map[uint32]string{0: "main.main", 1: "main.helper$resume"},
		[]uint32{0, 1},
	))
	buf = AppendCustomSection(buf, "producers", []byte{0x00})
	buf = AppendCustomSection(buf, "target_features", []byte{0x01, '+', 0x04, 's', 'i', 'm', 'd'})
	if withDWARF {
		buf = AppendCustomSection(buf, ".debug_info", []byte{1, 2, 3, 4})
		buf = AppendCustomSection(buf, ".debug_line", []byte{5, 6, 7, 8})
	}
	return buf
}

// makeSyntheticDWARFWasm builds a valid WebAssembly module containing real
// DWARF v4 .debug_abbrev, .debug_info (TagCompileUnit + TagSubprogram +
// TagInlinedSubroutine), and .debug_line sections that Go's debug/dwarf reads.
func makeSyntheticDWARFWasm(t *testing.T, srcDir, srcFile string) ([]byte, uint64, uint64) {
	t.Helper()
	var buf []byte
	buf = append(buf, wasmMagicHeader...)
	buf = append(buf, makeSection(SectionIDMemory, []byte{0x01, 0x00, 0x01})...)

	// Code section payload:
	//   byte 0: func count = 2
	//   byte 1: body0 size = 10 -> body0 content at rel [2..12)
	//   byte 12: body1 size = 8 -> body1 content at rel [13..21)
	codePayload := []byte{
		0x02,
		0x0a, 0x00, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x0b,
		0x08, 0x00, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x0b,
	}
	codeSecOff := len(buf)
	buf = append(buf, makeSection(SectionIDCode, codePayload)...)
	codePayloadOff := uint64(codeSecOff + 2) // id (1B) + size<128 (1B)
	fn0PC := codePayloadOff + 2
	fn1PC := codePayloadOff + 13

	buf = AppendCustomSection(buf, "name", makeNameSection(
		map[uint32]string{0: "main.main", 1: "main.work"},
		[]uint32{0, 1},
	))

	// Build .debug_abbrev (DWARF v4):
	//   abbrev 1: DW_TAG_compile_unit (0x11), children=1
	//     DW_AT_name (0x03) / DW_FORM_string (0x08)
	//     DW_AT_comp_dir (0x1b) / DW_FORM_string (0x08)
	//     DW_AT_stmt_list (0x10) / DW_FORM_sec_offset (0x17)
	//   abbrev 2: DW_TAG_subprogram (0x2e), children=1
	//     DW_AT_name (0x03) / DW_FORM_string (0x08)
	//     DW_AT_low_pc (0x11) / DW_FORM_addr (0x01)
	//     DW_AT_high_pc (0x12) / DW_FORM_data4 (0x06)
	//   abbrev 3: DW_TAG_inlined_subroutine (0x1d), children=0
	//     DW_AT_abstract_origin (0x31) / DW_FORM_ref4 (0x13)
	//     DW_AT_low_pc (0x11) / DW_FORM_addr (0x01)
	//     DW_AT_high_pc (0x12) / DW_FORM_data4 (0x06)
	//     DW_AT_call_file (0x58) / DW_FORM_data1 (0x0b)
	//     DW_AT_call_line (0x59) / DW_FORM_data1 (0x0b)
	//   abbrev 4: DW_TAG_subprogram (0x2e), children=0 (abstract origin)
	//     DW_AT_name (0x03) / DW_FORM_string (0x08)
	var abbrev []byte
	abbrev = append(abbrev,
		1, 0x11, 1, 0x03, 0x08, 0x1b, 0x08, 0x10, 0x17, 0, 0,
		2, 0x2e, 1, 0x03, 0x08, 0x11, 0x01, 0x12, 0x06, 0, 0,
		3, 0x1d, 0, 0x31, 0x13, 0x11, 0x01, 0x12, 0x06, 0x58, 0x0b, 0x59, 0x0b, 0, 0,
		4, 0x2e, 0, 0x03, 0x08, 0, 0,
		0,
	)

	// Build .debug_info (DWARF v4, 4-byte address size).
	le := binary.LittleEndian
	var cuBody bytes.Buffer
	cuBody.WriteByte(1) // abbrev 1: compile_unit
	cuBody.WriteString(srcFile)
	cuBody.WriteByte(0)
	cuBody.WriteString(srcDir)
	cuBody.WriteByte(0)
	var u32 [4]byte
	le.PutUint32(u32[:], 0) // stmt_list = 0
	cuBody.Write(u32[:])

	// Abstract origin subprogram "main.inlinedAdd"
	absOriginOff := uint32(11 + cuBody.Len())
	cuBody.WriteByte(4)
	cuBody.WriteString("main.inlinedAdd")
	cuBody.WriteByte(0)

	// Subprogram 0: main.main at rel [2, 12) (len 10)
	cuBody.WriteByte(2)
	cuBody.WriteString("main.main")
	cuBody.WriteByte(0)
	le.PutUint32(u32[:], 2)
	cuBody.Write(u32[:])
	le.PutUint32(u32[:], 10)
	cuBody.Write(u32[:])
	// Child inlined subroutine at rel [5, 9) (len 4), call file=1, line=12
	cuBody.WriteByte(3)
	le.PutUint32(u32[:], absOriginOff)
	cuBody.Write(u32[:])
	le.PutUint32(u32[:], 5)
	cuBody.Write(u32[:])
	le.PutUint32(u32[:], 4)
	cuBody.Write(u32[:])
	cuBody.WriteByte(1)  // call_file = 1
	cuBody.WriteByte(12) // call_line = 12
	cuBody.WriteByte(0)  // end children of main.main

	// Subprogram 1: main.work at rel [13, 21) (len 8)
	cuBody.WriteByte(2)
	cuBody.WriteString("main.work")
	cuBody.WriteByte(0)
	le.PutUint32(u32[:], 13)
	cuBody.Write(u32[:])
	le.PutUint32(u32[:], 8)
	cuBody.Write(u32[:])
	cuBody.WriteByte(0) // end children of main.work

	cuBody.WriteByte(0) // end children of compile_unit

	var info bytes.Buffer
	unitLen := uint32(7 + cuBody.Len()) // version(2) + abbrevOff(4) + addrSize(1) + body
	le.PutUint32(u32[:], unitLen)
	info.Write(u32[:])
	info.Write([]byte{4, 0}) // DWARF version 4
	le.PutUint32(u32[:], 0)  // abbrev offset 0
	info.Write(u32[:])
	info.WriteByte(4) // address size 4
	info.Write(cuBody.Bytes())

	// Build .debug_line (DWARF v4).
	var lineHdr bytes.Buffer
	lineHdr.WriteByte(1)    // minimum_instruction_length
	lineHdr.WriteByte(1)    // maximum_operations_per_instruction (v4)
	lineHdr.WriteByte(1)    // default_is_stmt
	lineHdr.WriteByte(0xfb) // line_base = -5
	lineHdr.WriteByte(14)   // line_range = 14
	lineHdr.WriteByte(13)   // opcode_base = 13
	lineHdr.Write([]byte{0, 1, 1, 1, 1, 0, 0, 0, 1, 0, 0, 1})
	lineHdr.WriteByte(0) // include_directories terminator
	// File table entry 1: srcFile, dirIdx=0, mtime=0, size=0
	lineHdr.WriteString(srcFile)
	lineHdr.WriteByte(0)
	lineHdr.Write([]byte{0, 0, 0})
	lineHdr.WriteByte(0) // file_names terminator

	var lineProg bytes.Buffer
	emitLine := func(addr uint32, lineDelta int8, col byte) {
		// DW_LNE_set_address (extended opcode 2, len 5: 1 + 4-byte addr)
		lineProg.Write([]byte{0, 5, 2})
		le.PutUint32(u32[:], addr)
		lineProg.Write(u32[:])
		// DW_LNS_set_column (opcode 5)
		lineProg.Write([]byte{5, col})
		// DW_LNS_advance_line (opcode 3, signed LEB128 1-byte)
		lineProg.Write([]byte{3, byte(lineDelta & 0x7f)})
		// DW_LNS_copy (opcode 1)
		lineProg.WriteByte(1)
	}
	// Initial line register is 1.
	emitLine(2, 9, 2)  // addr 2 -> line 10, col 2 (in main.main)
	emitLine(6, 15, 5) // addr 6 -> line 25, col 5 (inside inlinedAdd in main.main)
	emitLine(13, 5, 3) // addr 13 -> line 30, col 3 (in main.work)
	// DW_LNE_end_sequence (extended opcode 1, len 1)
	lineProg.Write([]byte{0, 1, 1})

	var lineSec bytes.Buffer
	lineUnitLen := uint32(2 + 4 + lineHdr.Len() + lineProg.Len())
	le.PutUint32(u32[:], lineUnitLen)
	lineSec.Write(u32[:])
	lineSec.Write([]byte{4, 0}) // version 4
	le.PutUint32(u32[:], uint32(lineHdr.Len()))
	lineSec.Write(u32[:])
	lineSec.Write(lineHdr.Bytes())
	lineSec.Write(lineProg.Bytes())

	buf = AppendCustomSection(buf, ".debug_abbrev", abbrev)
	buf = AppendCustomSection(buf, ".debug_info", info.Bytes())
	buf = AppendCustomSection(buf, ".debug_line", lineSec.Bytes())
	return buf, fn0PC, fn1PC
}

func TestParseSectionsAndMalformedInputs(t *testing.T) {
	raw := makeMinimalTestWasm(true)
	secs, err := ParseSections(raw)
	if err != nil {
		t.Fatalf("ParseSections(valid): %v", err)
	}
	if len(secs) != 7 {
		t.Fatalf("expected 7 sections, got %d", len(secs))
	}

	// Custom section round-trip: set, replace, read, remove.
	withCustom, err := SetCustomSection(raw, "llgo.meta", []byte("v1"))
	if err != nil {
		t.Fatal(err)
	}
	withCustom, err = SetCustomSection(withCustom, "llgo.meta", []byte("v2"))
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err := CustomSection(withCustom, "llgo.meta")
	if err != nil || !ok || string(got) != "v2" {
		t.Fatalf("CustomSection(llgo.meta) = (%q, %v, %v)", got, ok, err)
	}
	removed, err := RemoveCustomSections(withCustom, "llgo.meta")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := CustomSection(removed, "llgo.meta"); err != nil || ok {
		t.Fatalf("expected llgo.meta removed, got ok=%v err=%v", ok, err)
	}

	// Malformed binaries must all be rejected cleanly.
	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"bad_magic", []byte("not-wasm-data")},
		{"truncated_varuint", append(bytes.Clone(wasmMagicHeader), 0x00, 0x80)},
		{"overflow_varuint", append(bytes.Clone(wasmMagicHeader), 0x00, 0x80, 0x80, 0x80, 0x80, 0x10)},
		{"truncated_section", append(bytes.Clone(wasmMagicHeader), 0x01, 0x0a, 0x01, 0x02)},
		{"truncated_custom_name", append(bytes.Clone(wasmMagicHeader), 0x00, 0x02, 0x05, 'a')},
		{"invalid_utf8_name", append(bytes.Clone(wasmMagicHeader), 0x00, 0x03, 0x02, 0xff, 0xfe)},
	}
	for _, tc := range cases {
		if _, err := ParseSections(tc.data); err == nil {
			t.Errorf("%s: ParseSections unexpectedly succeeded", tc.name)
		}
	}

	// Duplicate build_id or malformed external_debug_info / sourceMappingURL rejected.
	dupBuildID := AppendCustomSection(AppendCustomSection(bytes.Clone(wasmMagicHeader), BuildIDSection, encodeBytesContent([]byte{1})), BuildIDSection, encodeBytesContent([]byte{2}))
	if _, _, err := BuildID(dupBuildID); err == nil {
		t.Fatal("expected duplicate build_id error")
	}
	badExt := AppendCustomSection(bytes.Clone(wasmMagicHeader), ExternalDebugInfoSection, []byte{0x01, 'a', 'b'})
	if _, _, err := ExternalDebugURL(badExt); err == nil {
		t.Fatal("expected malformed external_debug_info error")
	}
	badMap := AppendCustomSection(bytes.Clone(wasmMagicHeader), SourceMappingURLSection, []byte{0x01, 'a', 'b'})
	if _, _, err := SourceMapURL(badMap); err == nil {
		t.Fatal("expected malformed sourceMappingURL error")
	}
}

func TestExternalizeStripAndVerifyDWARF(t *testing.T) {
	raw := makeMinimalTestWasm(true)
	has, err := HasDWARF(raw)
	if err != nil || !has {
		t.Fatalf("HasDWARF = (%v, %v), want (true, nil)", has, err)
	}

	deployed, debugMod, err := ExternalizeDWARF(raw, "app.debug.wasm")
	if err != nil {
		t.Fatalf("ExternalizeDWARF: %v", err)
	}
	if hasD, _ := HasDWARF(deployed); hasD {
		t.Fatal("deployed module must not contain DWARF sections")
	}
	if hasS, _ := HasDWARF(debugMod); !hasS {
		t.Fatal("debug module must retain DWARF sections")
	}
	url, ok, err := ExternalDebugURL(deployed)
	if err != nil || !ok || url != "app.debug.wasm" {
		t.Fatalf("ExternalDebugURL = (%q, %v, %v)", url, ok, err)
	}
	dID, okD, _ := BuildID(deployed)
	sID, okS, _ := BuildID(debugMod)
	if !okD || !okS || len(dID) == 0 || !bytes.Equal(dID, sID) {
		t.Fatalf("build_id mismatch: deployed=%x(%v) debug=%x(%v)", dID, okD, sID, okS)
	}
	if err := VerifyExternalDebug(deployed, debugMod); err != nil {
		t.Fatalf("VerifyExternalDebug: %v", err)
	}

	// Preserves an existing build_id when already present.
	customID := []byte{0xde, 0xad, 0xbe, 0xef}
	withID, err := SetBuildID(raw, customID)
	if err != nil {
		t.Fatal(err)
	}
	dep2, dbg2, err := ExternalizeDWARF(withID, "custom.debug.wasm")
	if err != nil {
		t.Fatal(err)
	}
	gotID, ok, err := BuildID(dep2)
	if err != nil || !ok || !bytes.Equal(gotID, customID) {
		t.Fatalf("expected preserved custom build_id %x, got %x (%v, %v)", customID, gotID, ok, err)
	}
	if err := VerifyExternalDebug(dep2, dbg2); err != nil {
		t.Fatalf("VerifyExternalDebug(customID): %v", err)
	}

	// Mismatched build_id fails VerifyExternalDebug.
	tamperedDbg, err := SetBuildID(dbg2, []byte{0x01, 0x02, 0x03, 0x04})
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyExternalDebug(dep2, tamperedDbg); err == nil {
		t.Fatal("expected VerifyExternalDebug to reject mismatched build_id")
	}

	// ExternalizeDWARF rejects modules without DWARF or empty URL.
	noDWARF := makeMinimalTestWasm(false)
	if _, _, err := ExternalizeDWARF(noDWARF, "app.debug.wasm"); err == nil {
		t.Fatal("expected ExternalizeDWARF to fail on module without DWARF")
	}
	if _, _, err := ExternalizeDWARF(raw, "  "); err == nil {
		t.Fatal("expected ExternalizeDWARF to fail on empty URL")
	}

	// StripDWARF and StripMetadata.
	stripped, err := StripDWARF(raw)
	if err != nil {
		t.Fatal(err)
	}
	if hasD, _ := HasDWARF(stripped); hasD {
		t.Fatal("StripDWARF left DWARF sections")
	}
	stripAll, err := StripMetadata(raw, true)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stripAll, []byte("producers")) {
		t.Fatal("StripMetadata(all) left producers section")
	}
	if !bytes.Contains(stripAll, []byte("target_features")) {
		t.Fatal("StripMetadata(all) removed target_features")
	}
}

func TestSourceMapGenerationVLQAndPathMappings(t *testing.T) {
	srcDir := t.TempDir()
	srcFile := "main.go"
	srcContent := "package main\nfunc main() {}\n"
	if err := os.WriteFile(filepath.Join(srcDir, srcFile), []byte(srcContent), 0o644); err != nil {
		t.Fatal(err)
	}

	raw, fn0PC, fn1PC := makeSyntheticDWARFWasm(t, srcDir, srcFile)

	// Path mapping longest-prefix selection.
	pm, err := ParsePathMapping("/build/src=/local")
	if err != nil {
		t.Fatal(err)
	}
	pmLong, err := ParsePathMapping("/build/src/app=/override")
	if err != nil {
		t.Fatal(err)
	}
	if got := ApplyPathMappings("/build/src/app/main.go", []PathMapping{pm, pmLong}); got != "/override/main.go" {
		t.Fatalf("ApplyPathMappings longest-prefix got %q", got)
	}
	if _, err := ParsePathMapping("no-equals"); err == nil {
		t.Fatal("expected ParsePathMapping error")
	}

	// Generate Source Map v3 with embedded source content and attach URL.
	updated, mapJSON, localSources, err := AttachSourceMap(raw, "app.wasm.map", SourceMapOptions{
		WasmFile:     "app.wasm",
		EmbedSources: true,
	})
	if err != nil {
		t.Fatalf("AttachSourceMap: %v", err)
	}
	gotURL, ok, err := SourceMapURL(updated)
	if err != nil || !ok || gotURL != "app.wasm.map" {
		t.Fatalf("SourceMapURL = (%q, %v, %v)", gotURL, ok, err)
	}
	if len(localSources) != 1 || !strings.HasSuffix(localSources[0], "main.go") {
		t.Fatalf("unexpected localSources: %v", localSources)
	}

	var sm sourceMapV3
	if err := json.Unmarshal(mapJSON, &sm); err != nil {
		t.Fatalf("json.Unmarshal source map: %v", err)
	}
	if sm.Version != 3 || sm.File != "app.wasm" || len(sm.Sources) != 1 {
		t.Fatalf("unexpected source map header: %+v", sm)
	}
	if len(sm.SourcesContent) != 1 || sm.SourcesContent[0] == nil || *sm.SourcesContent[0] != srcContent {
		t.Fatalf("expected embedded sourcesContent, got %+v", sm.SourcesContent)
	}

	// Decode VLQ mappings and verify exact Wasm byte offsets and 0-based lines/cols.
	segs := strings.Split(sm.Mappings, ",")
	if len(segs) != 3 {
		t.Fatalf("expected 3 VLQ segments, got %d (%q)", len(segs), sm.Mappings)
	}
	wantOffsets := []int{int(fn0PC), int(fn0PC) + 4, int(fn1PC)}
	wantLines := []int{9, 24, 29} // 0-based (10, 25, 30)
	wantCols := []int{1, 4, 2}    // 0-based (2, 5, 3)
	var curCol, curSrc, curLine, curOrigCol int
	for i, seg := range segs {
		vals, err := decodeVLQSegment(seg)
		if err != nil || len(vals) != 4 {
			t.Fatalf("decodeVLQSegment[%d](%q) = (%v, %v)", i, seg, vals, err)
		}
		curCol += vals[0]
		curSrc += vals[1]
		curLine += vals[2]
		curOrigCol += vals[3]
		if curCol != wantOffsets[i] || curSrc != 0 || curLine != wantLines[i] || curOrigCol != wantCols[i] {
			t.Fatalf("segment %d = (off=%d src=%d line=%d col=%d), want (off=%d src=0 line=%d col=%d)",
				i, curCol, curSrc, curLine, curOrigCol, wantOffsets[i], wantLines[i], wantCols[i])
		}
	}
}

func TestPclntabSidecarDWARFNameAndEmbeddedRoundTrip(t *testing.T) {
	srcDir := t.TempDir()
	raw, fn0PC, fn1PC := makeSyntheticDWARFWasm(t, srcDir, "main.go")

	sc, err := BuildPclntabSidecar(raw, "background")
	if err != nil {
		t.Fatalf("BuildPclntabSidecar(DWARF): %v", err)
	}
	if sc.Load != "background" || len(sc.Entries) != 2 {
		t.Fatalf("unexpected sidecar: load=%q entries=%+v", sc.Load, sc.Entries)
	}
	if err := sc.VerifyModule(raw); err != nil {
		t.Fatalf("VerifyModule: %v", err)
	}

	encoded, err := sc.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	decoded, err := DecodePclntabSidecar(encoded)
	if err != nil {
		t.Fatalf("DecodePclntabSidecar: %v", err)
	}
	if err := decoded.VerifyModule(raw); err != nil {
		t.Fatalf("decoded VerifyModule: %v", err)
	}
	if len(decoded.Entries) != 2 {
		t.Fatalf("decoded entry count = %d, want 2", len(decoded.Entries))
	}

	// LookupPC resolves function name, exact line at mid-function PC, and inlined sites.
	e0, ok := decoded.LookupPC(fn0PC + 4)
	if !ok || e0.FuncName != "main.main" || e0.Line != 25 || !strings.HasSuffix(e0.File, "main.go") {
		t.Fatalf("LookupPC(fn0+4) = (%+v, %v)", e0, ok)
	}
	if len(e0.InlNames) != 1 || e0.InlNames[0] != "main.inlinedAdd" || len(e0.InlRanges) != 1 || e0.InlRanges[0].CallLine != 12 {
		t.Fatalf("expected inlined subroutine metadata, got names=%v ranges=%+v", e0.InlNames, e0.InlRanges)
	}
	e1, ok := decoded.LookupPC(fn1PC)
	if !ok || e1.FuncName != "main.work" || e1.Line != 30 {
		t.Fatalf("LookupPC(fn1) = (%+v, %v)", e1, ok)
	}
	if _, ok := decoded.LookupPC(fn1PC + 100); ok {
		t.Fatal("expected out-of-range PC lookup to return false")
	}

	// Tampered sidecar checksum fails decode.
	corrupt := bytes.Clone(encoded)
	corrupt[len(corrupt)-1] ^= 0xff
	if _, err := DecodePclntabSidecar(corrupt); err == nil {
		t.Fatal("expected checksum error for tampered sidecar")
	}

	// Fallback without DWARF uses Wasm code+name sections and formats $resume suffix.
	noDWARF := makeMinimalTestWasm(false)
	scName, err := BuildPclntabSidecar(noDWARF, "required")
	if err != nil {
		t.Fatalf("BuildPclntabSidecar(noDWARF): %v", err)
	}
	if len(scName.Entries) != 2 || scName.Entries[0].FuncName != "main.main" || scName.Entries[1].FuncName != "main.helper" {
		t.Fatalf("unexpected fallback entries: %+v", scName.Entries)
	}

	// Embedded .llgo_pcln custom section is picked up and stripped cleanly.
	withEmbedded, err := SetCustomSection(noDWARF, PclntabCustomSection, encoded)
	if err != nil {
		t.Fatal(err)
	}
	scEmb, err := BuildPclntabSidecar(withEmbedded, "lazy")
	if err != nil {
		t.Fatalf("BuildPclntabSidecar(embedded .llgo_pcln): %v", err)
	}
	if len(scEmb.Entries) != 2 || scEmb.Entries[1].FuncName != "main.work" {
		t.Fatalf("embedded .llgo_pcln entries mismatch: %+v", scEmb.Entries)
	}
	strippedPCLN, err := StripPclntabSections(withEmbedded)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := CustomSection(strippedPCLN, PclntabCustomSection); ok {
		t.Fatal("StripPclntabSections left .llgo_pcln section")
	}

	// JS loader covers all 4 policies.
	for _, policy := range []string{"lazy", "required", "background", "none"} {
		js := RenderPclntabJSLoader("app.wasm.pclntab", policy)
		if !strings.Contains(js, `LLGO_PCLNTAB_LOAD = "`+policy+`"`) {
			t.Errorf("JS loader missing policy %q:\n%s", policy, js)
		}
	}
}

func TestPackFullBundleOutput(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, fn0PC, _ := makeSyntheticDWARFWasm(t, srcDir, "main.go")

	inDir := t.TempDir()
	inWasm := filepath.Join(inDir, "demo.wasm")
	if err := os.WriteFile(inWasm, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	// Companion Emscripten JS glue file alongside input.
	if err := os.WriteFile(filepath.Join(inDir, "demo.mjs"), []byte("export default function() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Fake LLGoRoot with wasm_fs.js and worker_pre.js assets.
	fakeRoot := t.TempDir()
	for rel, body := range map[string]string{
		filepath.Join("targets", "wasm_fs.js"):                             "// wasm_fs\n",
		filepath.Join("internal", "wasmworkers", "worker_pre.js"):          "// worker_pre\n",
		filepath.Join("internal", "wasmworkers", "browser_fs.js"):          "// browser_fs\n",
		filepath.Join("internal", "wasmworkers", "browser_fs_snapshot.js"): "// browser_fs_snapshot\n",
	} {
		full := filepath.Join(fakeRoot, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	outDir := filepath.Join(t.TempDir(), "dist")
	res, err := Pack(PackOptions{
		InputWasm:        inWasm,
		OutputDir:        outDir,
		StripMode:        "none",
		DebugExternal:    true,
		SourceMap:        true,
		EmbedSources:     true,
		PclntabSidecar:   true,
		PclntabLoad:      "required",
		BrowserGlue:      true,
		IncludeBrowserFS: true,
		Workers:          4,
		LLGoRoot:         fakeRoot,
		EmitManifest:     true,
	})
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}

	// Verify deployed .wasm, .debug.wasm, .wasm.map, .wasm.pclntab, .wasm.pclntab.js, glue, and manifest.
	deployedBytes, err := os.ReadFile(res.WasmPath)
	if err != nil {
		t.Fatal(err)
	}
	debugBytes, err := os.ReadFile(res.DebugWasmPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyExternalDebug(deployedBytes, debugBytes); err != nil {
		t.Fatalf("Pack external debug verification failed: %v", err)
	}
	if url, ok, err := SourceMapURL(deployedBytes); err != nil || !ok || url != "demo.wasm.map" {
		t.Fatalf("deployed sourceMappingURL = (%q, %v, %v)", url, ok, err)
	}

	pclnBytes, err := os.ReadFile(res.PclntabPath)
	if err != nil {
		t.Fatal(err)
	}
	sc, err := DecodePclntabSidecar(pclnBytes)
	if err != nil {
		t.Fatalf("DecodePclntabSidecar(packed): %v", err)
	}
	// Fingerprint MUST match the FINAL deployed .wasm (after externalization + sourceMappingURL)!
	if err := sc.VerifyModule(deployedBytes); err != nil {
		t.Fatalf("packed pclntab fingerprint mismatch against deployed wasm: %v", err)
	}
	if e, ok := sc.LookupPC(fn0PC); !ok || e.FuncName != "main.main" {
		t.Fatalf("packed pclntab LookupPC failed: (%+v, %v)", e, ok)
	}

	for _, name := range []string{
		"demo.wasm", "demo.debug.wasm", "demo.wasm.map",
		"demo.wasm.pclntab", "demo.wasm.pclntab.js",
		"demo.mjs", "wasm_fs.js", "browser_fs.js", "browser_fs_snapshot.js", "worker_pre.js",
		"wasm_loader.mjs", "index.html", "wasmpack.json",
	} {
		if _, err := os.Stat(filepath.Join(outDir, name)); err != nil {
			t.Errorf("missing expected packaged file %q: %v", name, err)
		}
	}

	manifestRaw, err := os.ReadFile(res.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var manifest PackManifest
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatalf("invalid wasmpack.json: %v", err)
	}
	if !manifest.COOPCOEPRequired || manifest.Workers != 4 || manifest.PclntabLoad != "required" || manifest.ExternalDebug != "demo.debug.wasm" {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}

	// Test Pack combining -strip=all + -debug-external + -sourcemap + -pclntab-sidecar
	// when invoked with the companion .mjs wrapper path.
	stripDir := filepath.Join(t.TempDir(), "dist-stripped")
	stripRes, err := Pack(PackOptions{
		InputWasm:      filepath.Join(inDir, "demo.mjs"),
		OutputDir:      stripDir,
		StripMode:      "all",
		DebugExternal:  true,
		SourceMap:      true,
		PclntabSidecar: true,
		PclntabLoad:    "none",
		EmitManifest:   true,
	})
	if err != nil {
		t.Fatalf("Pack(strip=all + external + sourcemap + pclntab): %v", err)
	}
	stripWasm, err := os.ReadFile(stripRes.WasmPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := CustomSection(stripWasm, "name"); ok {
		t.Fatal("strip=all left name section")
	}
	if _, ok, _ := CustomSection(stripWasm, "producers"); ok {
		t.Fatal("strip=all left producers section")
	}
	if u, ok, err := ExternalDebugURL(stripWasm); err != nil || !ok || u != "demo.debug.wasm" {
		t.Fatalf("strip=all lost external_debug_info: (%q, %v, %v)", u, ok, err)
	}
	if u, ok, err := SourceMapURL(stripWasm); err != nil || !ok || u != "demo.wasm.map" {
		t.Fatalf("strip=all lost sourceMappingURL: (%q, %v, %v)", u, ok, err)
	}
	if id, ok, err := BuildID(stripWasm); err != nil || !ok || len(id) == 0 {
		t.Fatalf("strip=all lost build_id: (%x, %v, %v)", id, ok, err)
	}
	stripPCLN, err := os.ReadFile(stripRes.PclntabPath)
	if err != nil {
		t.Fatal(err)
	}
	stripSC, err := DecodePclntabSidecar(stripPCLN)
	if err != nil {
		t.Fatal(err)
	}
	if err := stripSC.VerifyModule(stripWasm); err != nil {
		t.Fatalf("stripped pclntab fingerprint mismatch: %v", err)
	}
}
