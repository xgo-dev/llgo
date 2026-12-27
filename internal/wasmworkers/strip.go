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

package wasmworkers

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

var wasmMagicHeader = []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}

type wasmSection struct {
	id   byte
	name string
	raw  []byte
}

// StripMetadata removes optional custom metadata sections from a WebAssembly
// binary according to mode while preserving code, data, runtime custom sections,
// and target_features:
//   - StripNone / "": returns a validated copy unchanged.
//   - StripDebug: removes "name", ".debug_*", and "sourceMappingURL".
//   - StripAll: removes StripDebug sections plus "producers".
func StripMetadata(module []byte, mode StripMode) ([]byte, error) {
	if !mode.IsValid() {
		return nil, fmt.Errorf("invalid wasm-strip mode %q (valid: [none debug all])", mode)
	}
	sections, err := parseWasmSections(module)
	if err != nil {
		return nil, err
	}
	if !mode.NeedsStrip() {
		return slices.Clone(module), nil
	}
	stripProducers := mode == StripAll
	out := make([]byte, 0, len(module))
	out = append(out, wasmMagicHeader...)
	for _, s := range sections {
		if s.id == 0 && shouldStripCustomSection(s.name, stripProducers) {
			continue
		}
		out = append(out, s.raw...)
	}
	return out, nil
}

func shouldStripCustomSection(name string, stripProducers bool) bool {
	if name == "name" || name == "sourceMappingURL" || strings.HasPrefix(name, ".debug_") {
		return true
	}
	return stripProducers && name == "producers"
}

func parseWasmSections(module []byte) ([]wasmSection, error) {
	if len(module) < len(wasmMagicHeader) || !bytes.Equal(module[:len(wasmMagicHeader)], wasmMagicHeader) {
		return nil, fmt.Errorf("invalid WebAssembly module header")
	}
	off := len(wasmMagicHeader)
	var sections []wasmSection
	for off < len(module) {
		start := off
		id := module[off]
		off++
		size, err := readULEB32(module, &off)
		if err != nil {
			return nil, fmt.Errorf("invalid WebAssembly section length: %w", err)
		}
		if int(size) < 0 || int(size) > len(module)-off {
			return nil, fmt.Errorf("truncated WebAssembly section %d", id)
		}
		payload := module[off : off+int(size)]
		off += int(size)

		sec := wasmSection{id: id, raw: module[start:off]}
		if id == 0 {
			nameOff := 0
			nameLen, err := readULEB32(payload, &nameOff)
			if err != nil {
				return nil, fmt.Errorf("invalid WebAssembly custom section name length: %w", err)
			}
			if int(nameLen) < 0 || int(nameLen) > len(payload)-nameOff {
				return nil, fmt.Errorf("truncated WebAssembly custom section name")
			}
			nameBytes := payload[nameOff : nameOff+int(nameLen)]
			if !utf8.Valid(nameBytes) {
				return nil, fmt.Errorf("invalid UTF-8 in WebAssembly custom section name")
			}
			sec.name = string(nameBytes)
		}
		sections = append(sections, sec)
	}
	return sections, nil
}

func readULEB32(data []byte, off *int) (uint32, error) {
	var val uint32
	for shift := uint(0); shift < 35; shift += 7 {
		if *off >= len(data) {
			return 0, fmt.Errorf("unexpected EOF in ULEB128")
		}
		b := data[*off]
		*off++
		if shift == 28 && b&0xf0 != 0 {
			return 0, fmt.Errorf("ULEB128 overflows uint32")
		}
		val |= uint32(b&0x7f) << shift
		if b&0x80 == 0 {
			return val, nil
		}
	}
	return 0, fmt.Errorf("ULEB128 exceeds 5 bytes")
}
