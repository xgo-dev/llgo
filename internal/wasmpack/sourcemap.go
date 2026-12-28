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
	"debug/dwarf"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// PathMapping rewrites a recorded DWARF source path prefix to a local or served prefix.
type PathMapping struct {
	From string
	To   string
}

// ParsePathMapping parses a FROM=TO source path prefix mapping.
func ParsePathMapping(spec string) (PathMapping, error) {
	from, to, ok := strings.Cut(spec, "=")
	if !ok || strings.TrimSpace(from) == "" || strings.TrimSpace(to) == "" {
		return PathMapping{}, fmt.Errorf("wasmpack: source path mapping %q must be FROM=TO", spec)
	}
	return PathMapping{
		From: filepath.ToSlash(filepath.Clean(from)),
		To:   filepath.ToSlash(filepath.Clean(to)),
	}, nil
}

// LineMapping represents one WebAssembly module-byte-offset to Go source location mapping.
type LineMapping struct {
	WasmOffset uint64 // Byte offset from start of Wasm module (codePayloadOff + relAddr).
	File       string
	Line       int
	Column     int
}

// SourceMapOptions controls WebAssembly Source Map v3 generation.
type SourceMapOptions struct {
	WasmFile     string
	Mappings     []PathMapping
	URLRewriter  func(localPath string) string
	EmbedSources bool
}

type sourceMapV3 struct {
	Version        int       `json:"version"`
	File           string    `json:"file,omitempty"`
	Sources        []string  `json:"sources"`
	Names          []string  `json:"names"`
	Mappings       string    `json:"mappings"`
	SourcesContent []*string `json:"sourcesContent,omitempty"`
}

func openWasmDWARF(module []byte) (*dwarf.Data, int, error) {
	secs, err := ParseSections(module)
	if err != nil {
		return nil, 0, err
	}
	codePayloadOff := -1
	dwarfSecs := make(map[string][]byte)
	for _, s := range secs {
		if s.ID == SectionIDCode && codePayloadOff < 0 {
			codePayloadOff = s.PayloadOffset
		}
		if s.ID == SectionIDCustom && strings.HasPrefix(s.Name, ".debug_") {
			dwarfSecs[s.Name[len(".debug_"):]] = s.Content
		}
	}
	if len(dwarfSecs["info"]) == 0 || len(dwarfSecs["abbrev"]) == 0 || len(dwarfSecs["line"]) == 0 {
		return nil, codePayloadOff, errors.New("wasmpack: module has no DWARF .debug_info/.debug_abbrev/.debug_line sections")
	}
	d, err := dwarf.New(
		dwarfSecs["abbrev"],
		dwarfSecs["aranges"],
		dwarfSecs["frame"],
		dwarfSecs["info"],
		dwarfSecs["line"],
		dwarfSecs["pubnames"],
		dwarfSecs["ranges"],
		dwarfSecs["str"],
	)
	if err != nil {
		return nil, codePayloadOff, err
	}
	for _, extra := range []string{"line_str", "str_offsets", "addr", "rnglists", "loc", "loclists"} {
		if data := dwarfSecs[extra]; len(data) > 0 {
			_ = d.AddSection(".debug_"+extra, data)
		}
	}
	return d, codePayloadOff, nil
}

// ExtractLineMappings parses DWARF `.debug_line` entries from a WebAssembly module
// and returns sorted module-byte-offset to source-file/line mappings.
func ExtractLineMappings(module []byte) ([]LineMapping, error) {
	d, codeOff, err := openWasmDWARF(module)
	if err != nil {
		return nil, err
	}
	if codeOff < 0 {
		return nil, errors.New("wasmpack: module has no WebAssembly code section")
	}
	r := d.Reader()
	var out []LineMapping
	for {
		entry, err := r.Next()
		if err != nil {
			return nil, err
		}
		if entry == nil {
			break
		}
		if entry.Tag != dwarf.TagCompileUnit {
			r.SkipChildren()
			continue
		}
		lr, err := d.LineReader(entry)
		if err != nil || lr == nil {
			r.SkipChildren()
			continue
		}
		var le dwarf.LineEntry
		for {
			if err := lr.Next(&le); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				break
			}
			if le.EndSequence || le.File == nil || le.File.Name == "" || le.Line <= 0 {
				continue
			}
			col := le.Column
			if col < 1 {
				col = 1
			}
			out = append(out, LineMapping{
				WasmOffset: uint64(codeOff) + le.Address,
				File:       le.File.Name,
				Line:       le.Line,
				Column:     col,
			})
		}
		r.SkipChildren()
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].WasmOffset < out[j].WasmOffset
	})
	dedup := out[:0]
	for _, m := range out {
		if len(dedup) > 0 && dedup[len(dedup)-1].WasmOffset == m.WasmOffset {
			dedup[len(dedup)-1] = m
			continue
		}
		dedup = append(dedup, m)
	}
	return dedup, nil
}

// ApplyPathMappings rewrites a DWARF source path using the longest matching
// PathMapping prefix.
func ApplyPathMappings(path string, mappings []PathMapping) string {
	clean := filepath.ToSlash(path)
	bestLen := -1
	bestOut := clean
	for _, m := range mappings {
		from := strings.TrimSuffix(filepath.ToSlash(m.From), "/")
		to := strings.TrimSuffix(filepath.ToSlash(m.To), "/")
		if from == "" || len(from) <= bestLen {
			continue
		}
		if clean == from {
			bestLen = len(from)
			bestOut = to
		} else if strings.HasPrefix(clean, from+"/") {
			bestLen = len(from)
			bestOut = to + clean[len(from):]
		}
	}
	return bestOut
}

// GenerateSourceMap converts a WebAssembly module's DWARF `.debug_line` tables
// directly into standard WebAssembly Source Map v3 JSON.
func GenerateSourceMap(module []byte, opts SourceMapOptions) ([]byte, []string, error) {
	lines, err := ExtractLineMappings(module)
	if err != nil {
		return nil, nil, err
	}
	srcIdx := make(map[string]int)
	sources := []string{}
	localSources := []string{}
	var sb strings.Builder

	prevGenCol := 0
	prevSrc := 0
	prevOrigLine := 0
	prevOrigCol := 0

	for i, lm := range lines {
		localPath := ApplyPathMappings(lm.File, opts.Mappings)
		urlPath := localPath
		if opts.URLRewriter != nil {
			urlPath = opts.URLRewriter(localPath)
		}
		idx, ok := srcIdx[urlPath]
		if !ok {
			idx = len(sources)
			srcIdx[urlPath] = idx
			sources = append(sources, urlPath)
			localSources = append(localSources, localPath)
		}
		if i > 0 {
			sb.WriteByte(',')
		}
		genCol := int(lm.WasmOffset)
		origLine := lm.Line - 1
		if origLine < 0 {
			origLine = 0
		}
		origCol := lm.Column - 1
		if origCol < 0 {
			origCol = 0
		}
		writeVLQ(&sb, genCol-prevGenCol)
		writeVLQ(&sb, idx-prevSrc)
		writeVLQ(&sb, origLine-prevOrigLine)
		writeVLQ(&sb, origCol-prevOrigCol)

		prevGenCol = genCol
		prevSrc = idx
		prevOrigLine = origLine
		prevOrigCol = origCol
	}

	sm := sourceMapV3{
		Version:  3,
		File:     opts.WasmFile,
		Sources:  sources,
		Names:    []string{},
		Mappings: sb.String(),
	}
	if opts.EmbedSources && len(localSources) > 0 {
		contents := make([]*string, len(localSources))
		anyEmbedded := false
		for i, lp := range localSources {
			raw, rerr := os.ReadFile(filepath.FromSlash(lp))
			if rerr == nil {
				s := string(raw)
				contents[i] = &s
				anyEmbedded = true
			}
		}
		if anyEmbedded {
			sm.SourcesContent = contents
		}
	}
	data, err := json.Marshal(sm)
	if err != nil {
		return nil, nil, err
	}
	return data, localSources, nil
}

// GenerateSourceMapV3 converts a WebAssembly module's DWARF `.debug_line` tables
// directly into standard WebAssembly Source Map v3 JSON.
func GenerateSourceMapV3(
	module []byte,
	wasmFileName string,
	mappings []PathMapping,
	urlRewriter func(localPath string) string,
) ([]byte, []string, error) {
	return GenerateSourceMap(module, SourceMapOptions{
		WasmFile:    wasmFileName,
		Mappings:    mappings,
		URLRewriter: urlRewriter,
	})
}

// AttachSourceMap generates a Source Map v3 JSON document from module's DWARF
// line tables and attaches a `sourceMappingURL` custom section pointing to mapURL.
func AttachSourceMap(module []byte, mapURL string, opts SourceMapOptions) (updated []byte, sourceMapJSON []byte, localSources []string, err error) {
	if strings.TrimSpace(mapURL) == "" {
		return nil, nil, nil, errors.New("wasmpack: source map URL must not be empty")
	}
	sourceMapJSON, localSources, err = GenerateSourceMap(module, opts)
	if err != nil {
		return nil, nil, nil, err
	}
	updated, err = AttachSourceMapURL(module, mapURL)
	if err != nil {
		return nil, nil, nil, err
	}
	return updated, sourceMapJSON, localSources, nil
}

const vlqAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

func writeVLQ(sb *strings.Builder, value int) {
	var v uint32
	if value < 0 {
		v = uint32((-value)<<1) | 1
	} else {
		v = uint32(value << 1)
	}
	for {
		digit := v & 0x1f
		v >>= 5
		if v > 0 {
			digit |= 0x20
		}
		sb.WriteByte(vlqAlphabet[digit])
		if v == 0 {
			break
		}
	}
}

func decodeVLQSegment(seg string) ([]int, error) {
	var out []int
	var val uint32
	var shift uint
	for i := 0; i < len(seg); i++ {
		idx := strings.IndexByte(vlqAlphabet, seg[i])
		if idx < 0 {
			return nil, fmt.Errorf("wasmpack: invalid VLQ byte %q", seg[i])
		}
		digit := uint32(idx)
		continuation := digit&0x20 != 0
		val |= (digit & 0x1f) << shift
		if continuation {
			shift += 5
			if shift >= 32 {
				return nil, errors.New("wasmpack: VLQ value overflow")
			}
			continue
		}
		signed := int(val >> 1)
		if val&1 != 0 {
			signed = -signed
		}
		out = append(out, signed)
		val = 0
		shift = 0
	}
	if shift != 0 {
		return nil, errors.New("wasmpack: truncated VLQ value")
	}
	return out, nil
}
