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
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

func buildKnownWasmSyms(funcNames map[uint32]string) map[string]bool {
	m := make(map[string]bool, len(funcNames))
	for _, nm := range funcNames {
		if nm != "" {
			m[nm] = true
		}
	}
	return m
}

func extractDWARFPclntabEntries(module []byte, info *WasmCodeInfo, funcNames map[uint32]string, origOwners map[string]string) []PclntabEntry {
	d, codeOff, err := openWasmDWARF(module)
	if err != nil || d == nil || codeOff < 0 {
		return nil
	}
	knownSyms := buildKnownWasmSyms(funcNames)
	subprogRaw := make(map[dwarf.Offset]string)
	var funcs []PclntabEntry

	r1 := d.Reader()
	for {
		e, err := r1.Next()
		if err != nil || e == nil {
			break
		}
		if e.Tag != dwarf.TagSubprogram {
			continue
		}
		dn, _ := e.Val(dwarf.AttrName).(string)
		ln, _ := e.Val(dwarf.AttrLinkageName).(string)
		if dn != "" {
			knownSyms[dn] = true
		}
		if ln != "" {
			knownSyms[ln] = true
		}
		rawName := dn
		if rawName == "" {
			rawName = ln
		}
		if rawName != "" {
			subprogRaw[e.Offset] = rawName
		}
		ranges, rerr := d.Ranges(e)
		if rerr != nil || len(ranges) == 0 {
			continue
		}
		for _, rng := range ranges {
			if rng[1] <= rng[0] {
				continue
			}
			funcs = append(funcs, PclntabEntry{
				PC:       uint64(codeOff) + rng[0],
				FnSize:   uint32(rng[1] - rng[0]),
				FuncName: rawName,
			})
		}
	}
	subprogName := make(map[dwarf.Offset]string, len(subprogRaw))
	for off, raw := range subprogRaw {
		subprogName[off] = formatWasmGoFuncName(raw, knownSyms, origOwners)
	}
	for i := range funcs {
		if funcs[i].FuncName != "" {
			funcs[i].FuncName = formatWasmGoFuncName(funcs[i].FuncName, knownSyms, origOwners)
		}
	}

	// Merge any Wasm code-section functions missing from DWARF subprograms.
	if info != nil && len(info.Bodies) > 0 {
		byPC := make(map[uint64]bool, len(funcs))
		for _, f := range funcs {
			byPC[f.PC] = true
		}
		for _, body := range info.Bodies {
			if byPC[body.CodeOffset] {
				continue
			}
			nm := formatWasmGoFuncName(funcNames[body.FuncIndex], knownSyms, origOwners)
			if nm == "" {
				continue
			}
			funcs = append(funcs, PclntabEntry{
				PC:       body.CodeOffset,
				FnSize:   body.Size,
				FuncName: nm,
			})
		}
	}

	// Fallback when DWARF has .debug_line entries without TagSubprogram ranges.
	if len(funcs) == 0 {
		lines, lerr := ExtractLineMappings(module)
		if lerr != nil || len(lines) == 0 {
			return nil
		}
		out := make([]PclntabEntry, 0, len(lines))
		for _, lm := range lines {
			file := cleanPCLNFile(lm.File)
			var files []string
			var lns []PclntabLine
			if file != "" {
				files = []string{file}
				lns = []PclntabLine{{PCOff: 0, FileIdx: 0, Line: uint32(lm.Line)}}
			}
			out = append(out, PclntabEntry{
				PC:    lm.WasmOffset,
				File:  file,
				Line:  uint32(lm.Line),
				Files: files,
				Lines: lns,
			})
		}
		return out
	}

	funcs = sortAndDedupPclntabEntries(funcs)
	fileIdxByFunc := make([]map[string]uint32, len(funcs))
	inlIdxByFunc := make([]map[string]uint32, len(funcs))

	internFile := func(fi int, path string) uint32 {
		path = cleanPCLNFile(path)
		m := fileIdxByFunc[fi]
		if m == nil {
			m = make(map[string]uint32, 4)
			fileIdxByFunc[fi] = m
		}
		if idx, ok := m[path]; ok {
			return idx
		}
		idx := uint32(len(funcs[fi].Files))
		funcs[fi].Files = append(funcs[fi].Files, path)
		m[path] = idx
		return idx
	}
	internInl := func(fi int, name string) uint32 {
		m := inlIdxByFunc[fi]
		if m == nil {
			m = make(map[string]uint32, 4)
			inlIdxByFunc[fi] = m
		}
		if idx, ok := m[name]; ok {
			return idx
		}
		idx := uint32(len(funcs[fi].InlNames))
		funcs[fi].InlNames = append(funcs[fi].InlNames, name)
		m[name] = idx
		return idx
	}

	findFuncIdx := func(absPC uint64) int {
		idx := sort.Search(len(funcs), func(i int) bool {
			return funcs[i].PC > absPC
		}) - 1
		if idx < 0 {
			return -1
		}
		f := &funcs[idx]
		if f.FnSize == 0 {
			if absPC == f.PC {
				return idx
			}
			return -1
		}
		if absPC >= f.PC && absPC < f.PC+uint64(f.FnSize) {
			return idx
		}
		return -1
	}

	type activeInl struct {
		depth     int
		funcIdx   int
		rangeIdxs []int32
	}
	var cuFiles []*dwarf.LineFile
	var stack []activeInl
	depth := 0

	r2 := d.Reader()
	for {
		e, err := r2.Next()
		if err != nil || e == nil {
			break
		}
		if e.Tag == 0 {
			depth--
			for len(stack) > 0 && stack[len(stack)-1].depth >= depth {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		switch e.Tag {
		case dwarf.TagCompileUnit:
			cuFiles = nil
			if lr, lerr := d.LineReader(e); lerr == nil && lr != nil {
				cuFiles = lr.Files()
				var le dwarf.LineEntry
				for {
					if err := lr.Next(&le); err != nil {
						if errors.Is(err, io.EOF) {
							break
						}
						break
					}
					if le.EndSequence || le.File == nil || le.Line <= 0 {
						continue
					}
					absPC := uint64(codeOff) + le.Address
					fi := findFuncIdx(absPC)
					if fi < 0 {
						continue
					}
					fidx := internFile(fi, le.File.Name)
					funcs[fi].Lines = append(funcs[fi].Lines, PclntabLine{
						PCOff:   uint32(absPC - funcs[fi].PC),
						FileIdx: fidx,
						Line:    uint32(le.Line),
					})
				}
			}
		case dwarf.TagInlinedSubroutine:
			calleeName := ""
			if ao, ok := e.Val(dwarf.AttrAbstractOrigin).(dwarf.Offset); ok {
				calleeName = subprogName[ao]
			}
			if calleeName == "" {
				if n, ok := e.Val(dwarf.AttrName).(string); ok && n != "" {
					calleeName = formatWasmGoFuncName(n, knownSyms, origOwners)
				}
			}
			callFile := ""
			if cf, ok := e.Val(dwarf.AttrCallFile).(int64); ok && cf >= 0 && int(cf) < len(cuFiles) && cuFiles[cf] != nil {
				callFile = cuFiles[cf].Name
			}
			callLine := uint32(0)
			if cl, ok := e.Val(dwarf.AttrCallLine).(int64); ok && cl > 0 {
				callLine = uint32(cl)
			}
			ranges, rerr := d.Ranges(e)
			var frame activeInl
			frame.depth = depth
			if rerr == nil && calleeName != "" {
				var parent *activeInl
				if len(stack) > 0 {
					parent = &stack[len(stack)-1]
				}
				for _, rng := range ranges {
					lo := uint64(codeOff) + rng[0]
					hi := uint64(codeOff) + rng[1]
					if hi <= lo {
						continue
					}
					fi := findFuncIdx(lo)
					if fi < 0 {
						continue
					}
					fnEnd := funcs[fi].PC + uint64(funcs[fi].FnSize)
					if hi > fnEnd {
						hi = fnEnd
					}
					if hi <= lo {
						continue
					}
					sOff := uint32(lo - funcs[fi].PC)
					eOff := uint32(hi - funcs[fi].PC)
					parentIdx := int32(-1)
					if parent != nil && parent.funcIdx == fi {
						for _, pIdx := range parent.rangeIdxs {
							pr := funcs[fi].InlRanges[pIdx]
							if sOff >= pr.StartOff && eOff <= pr.EndOff {
								parentIdx = pIdx
								break
							}
						}
						if parentIdx < 0 && len(parent.rangeIdxs) > 0 {
							parentIdx = parent.rangeIdxs[0]
						}
					}
					nIdx := internInl(fi, calleeName)
					fIdx := internFile(fi, callFile)
					rIdx := int32(len(funcs[fi].InlRanges))
					funcs[fi].InlRanges = append(funcs[fi].InlRanges, PclntabInlinedSite{
						StartOff:    sOff,
						EndOff:      eOff,
						NameIdx:     nIdx,
						CallFileIdx: fIdx,
						CallLine:    callLine,
						ParentIdx:   parentIdx,
					})
					frame.funcIdx = fi
					frame.rangeIdxs = append(frame.rangeIdxs, rIdx)
				}
			}
			if e.Children {
				stack = append(stack, frame)
			}
		}
		if e.Children {
			depth++
		}
	}

	for i := range funcs {
		if len(funcs[i].Lines) > 0 {
			funcs[i].Lines = compactPclntabLines(funcs[i].Lines)
			if int(funcs[i].Lines[0].FileIdx) < len(funcs[i].Files) {
				funcs[i].File = funcs[i].Files[funcs[i].Lines[0].FileIdx]
			}
			funcs[i].Line = funcs[i].Lines[0].Line
		}
	}
	return funcs
}

func extractCodeAndNameEntries(info *WasmCodeInfo, funcNames map[uint32]string, origOwners map[string]string) []PclntabEntry {
	knownSyms := buildKnownWasmSyms(funcNames)
	if info != nil && len(info.Bodies) > 0 {
		out := make([]PclntabEntry, 0, len(info.Bodies))
		for _, b := range info.Bodies {
			if name := formatWasmGoFuncName(funcNames[b.FuncIndex], knownSyms, origOwners); name != "" {
				out = append(out, PclntabEntry{PC: b.CodeOffset, FnSize: b.Size, FuncName: name})
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if len(funcNames) == 0 {
		return nil
	}
	idxs := make([]uint32, 0, len(funcNames))
	for idx := range funcNames {
		idxs = append(idxs, idx)
	}
	slices.Sort(idxs)
	out := make([]PclntabEntry, 0, len(idxs))
	for _, idx := range idxs {
		out = append(out, PclntabEntry{PC: uint64(idx), FuncName: formatWasmGoFuncName(funcNames[idx], knownSyms, origOwners)})
	}
	return out
}

func sortAndDedupPclntabEntries(in []PclntabEntry) []PclntabEntry {
	if len(in) == 0 {
		return nil
	}
	entries := slices.Clone(in)
	slices.SortFunc(entries, func(a, b PclntabEntry) int {
		if a.PC != b.PC {
			if a.PC < b.PC {
				return -1
			}
			return 1
		}
		if a.FnSize != b.FnSize {
			if a.FnSize > b.FnSize {
				return -1
			}
			return 1
		}
		return strings.Compare(a.FuncName, b.FuncName)
	})
	dedup := entries[:0]
	for _, e := range entries {
		if len(dedup) > 0 && dedup[len(dedup)-1].PC == e.PC {
			continue
		}
		dedup = append(dedup, e)
	}
	return dedup
}

func compactPclntabLines(raw []PclntabLine) []PclntabLine {
	lines := slices.Clone(raw)
	slices.SortStableFunc(lines, func(a, b PclntabLine) int {
		if a.PCOff != b.PCOff {
			if a.PCOff < b.PCOff {
				return -1
			}
			return 1
		}
		return 0
	})
	out := lines[:0]
	for _, le := range lines {
		if len(out) > 0 {
			last := &out[len(out)-1]
			if last.PCOff == le.PCOff {
				*last = le
				continue
			}
			if last.FileIdx == le.FileIdx && last.Line == le.Line {
				continue
			}
		}
		out = append(out, le)
	}
	return out
}

func appendULEB64(dst []byte, v uint64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		dst = append(dst, b)
		if v == 0 {
			return dst
		}
	}
}

func appendPCLNString(dst []byte, s string) []byte {
	dst = appendULEB64(dst, uint64(len(s)))
	return append(dst, s...)
}

func encodePclntabEntryPayload(e *PclntabEntry) []byte {
	files := e.Files
	lines := e.Lines
	if len(files) == 0 && e.File != "" {
		files = []string{cleanPCLNFile(e.File)}
		if len(lines) == 0 && e.Line > 0 {
			lines = []PclntabLine{{PCOff: 0, FileIdx: 0, Line: e.Line}}
		}
	}
	lines = compactPclntabLines(lines)

	var buf []byte
	buf = appendPCLNString(buf, e.FuncName)
	buf = appendULEB64(buf, uint64(len(files)))
	for _, fp := range files {
		buf = appendPCLNString(buf, fp)
	}
	buf = appendULEB64(buf, uint64(len(lines)))
	var prevPC uint32
	for i, le := range lines {
		delta := le.PCOff
		if i > 0 {
			delta = le.PCOff - prevPC
		}
		prevPC = le.PCOff
		buf = appendULEB64(buf, uint64(delta))
		buf = appendULEB64(buf, uint64(le.FileIdx))
		buf = appendULEB64(buf, uint64(le.Line))
	}
	buf = appendULEB64(buf, uint64(len(e.InlNames)))
	for _, name := range e.InlNames {
		buf = appendPCLNString(buf, name)
	}
	buf = appendULEB64(buf, uint64(len(e.InlRanges)))
	for _, r := range e.InlRanges {
		buf = appendULEB64(buf, uint64(r.StartOff))
		buf = appendULEB64(buf, uint64(r.EndOff))
		buf = appendULEB64(buf, uint64(r.NameIdx))
		buf = appendULEB64(buf, uint64(r.CallFileIdx))
		buf = appendULEB64(buf, uint64(r.CallLine))
		parentPlus1 := uint64(0)
		if r.ParentIdx >= 0 {
			parentPlus1 = uint64(r.ParentIdx) + 1
		}
		buf = appendULEB64(buf, parentPlus1)
	}
	return buf
}

func decodePclntabEntryPayload(raw []byte) (PclntabEntry, error) {
	p := 0
	readU := func() (uint64, error) {
		v, n := binary.Uvarint(raw[p:])
		if n <= 0 {
			return 0, errors.New("truncated or invalid ULEB128")
		}
		p += n
		return v, nil
	}
	readStr := func() (string, error) {
		n, err := readU()
		if err != nil {
			return "", err
		}
		if n > uint64(len(raw)-p) {
			return "", errors.New("string exceeds payload bounds")
		}
		s := string(raw[p : p+int(n)])
		p += int(n)
		return s, nil
	}

	var ent PclntabEntry
	var err error
	if ent.FuncName, err = readStr(); err != nil {
		return ent, err
	}
	numFiles, err := readU()
	if err != nil {
		return ent, err
	}
	if numFiles > uint64(len(raw)-p) {
		return ent, errors.New("file count exceeds payload bounds")
	}
	if numFiles > 0 {
		ent.Files = make([]string, int(numFiles))
		for i := range ent.Files {
			if ent.Files[i], err = readStr(); err != nil {
				return ent, err
			}
		}
	}
	numLines, err := readU()
	if err != nil {
		return ent, err
	}
	if numLines > uint64(len(raw)-p)/3 {
		return ent, errors.New("line count exceeds payload bounds")
	}
	if numLines > 0 {
		ent.Lines = make([]PclntabLine, int(numLines))
		var curPC uint32
		for i := range ent.Lines {
			delta, err := readU()
			if err != nil {
				return ent, err
			}
			fIdx, err := readU()
			if err != nil {
				return ent, err
			}
			line, err := readU()
			if err != nil {
				return ent, err
			}
			if i == 0 {
				curPC = uint32(delta)
			} else {
				curPC += uint32(delta)
			}
			ent.Lines[i] = PclntabLine{
				PCOff:   curPC,
				FileIdx: uint32(fIdx),
				Line:    uint32(line),
			}
		}
		if int(ent.Lines[0].FileIdx) < len(ent.Files) {
			ent.File = ent.Files[ent.Lines[0].FileIdx]
		}
		ent.Line = ent.Lines[0].Line
	}
	numInlNames, err := readU()
	if err != nil {
		return ent, err
	}
	if numInlNames > uint64(len(raw)-p) {
		return ent, errors.New("inline name count exceeds payload bounds")
	}
	if numInlNames > 0 {
		ent.InlNames = make([]string, int(numInlNames))
		for i := range ent.InlNames {
			if ent.InlNames[i], err = readStr(); err != nil {
				return ent, err
			}
		}
	}
	numInlRanges, err := readU()
	if err != nil {
		return ent, err
	}
	if numInlRanges > uint64(len(raw)-p)/6 {
		return ent, errors.New("inline range count exceeds payload bounds")
	}
	if numInlRanges > 0 {
		ent.InlRanges = make([]PclntabInlinedSite, int(numInlRanges))
		for i := range ent.InlRanges {
			sOff, err := readU()
			if err != nil {
				return ent, err
			}
			eOff, err := readU()
			if err != nil {
				return ent, err
			}
			nIdx, err := readU()
			if err != nil {
				return ent, err
			}
			cfIdx, err := readU()
			if err != nil {
				return ent, err
			}
			cLine, err := readU()
			if err != nil {
				return ent, err
			}
			parPlus1, err := readU()
			if err != nil {
				return ent, err
			}
			parIdx := int32(-1)
			if parPlus1 > 0 {
				parIdx = int32(parPlus1 - 1)
			}
			ent.InlRanges[i] = PclntabInlinedSite{
				StartOff:    uint32(sOff),
				EndOff:      uint32(eOff),
				NameIdx:     uint32(nIdx),
				CallFileIdx: uint32(cfIdx),
				CallLine:    uint32(cLine),
				ParentIdx:   parIdx,
			}
		}
	}
	if p != len(raw) {
		return ent, fmt.Errorf("trailing payload bytes (%d != %d)", p, len(raw))
	}
	return ent, nil
}

func cleanPCLNFile(path string) string {
	path = strings.ReplaceAll(path, "\\", "/")
	for strings.HasPrefix(path, "./") {
		path = path[2:]
	}
	if path == "" || path == "." {
		return ""
	}
	return path
}

func formatWasmGoFuncName(sym string, knownSyms map[string]bool, origOwners map[string]string) string {
	s := sym
	if owner := origOwners[sym]; owner != "" {
		s = owner
		goto doneCoro
	}
	for {
		switch {
		case strings.HasSuffix(s, "$rescoro"):
			s = strings.TrimSuffix(s, "$rescoro")
		case strings.HasSuffix(s, "$sb$resume"):
			// Preserve dual-body resume owner "pkg.F$sb" when the module
			// defines "pkg.F$sb" instead of suffix-guessing single-body "pkg.F".
			dualOwner := strings.TrimSuffix(s, "$resume")
			if knownSyms[dualOwner] {
				s = dualOwner
			} else {
				s = strings.TrimSuffix(s, "$sb$resume")
			}
		case strings.HasSuffix(s, "$resume"):
			s = strings.TrimSuffix(s, "$resume")
		case strings.HasSuffix(s, "$coro"):
			s = strings.TrimSuffix(s, "$coro")
		default:
			goto doneCoro
		}
	}
doneCoro:
	if strings.Contains(s, "$func") {
		var sb strings.Builder
		sb.Grow(len(s))
		first := true
		for {
			idx := strings.Index(s, "$func")
			if idx < 0 {
				sb.WriteString(s)
				break
			}
			sb.WriteString(s[:idx])
			if first {
				sb.WriteString(".func")
				first = false
			} else {
				sb.WriteByte('.')
			}
			s = s[idx+len("$func"):]
		}
		s = sb.String()
	}
	return s
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(mode.Perm()); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
