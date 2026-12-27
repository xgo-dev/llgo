package objpcln

import "slices"

// V2 compact embedded PCLN payload format constants (kept in lockstep with
// internal/runtime/overlay/_files/runtime/pclntab.go).
const (
	// Payload header byte flags.
	compactHdrNamePfx    byte = 1 << 0 // 4-byte pfxRel precedes rest string
	compactHdrHasLines   byte = 1 << 1 // compact line table present
	compactHdrHasInl     byte = 1 << 2 // compact inline tree present
	compactHdrFileShift       = 3      // bits 3..4: 0,1,2 direct; 3 = ULEB128 follows
	compactHdrInlShift        = 5      // bits 5..6: 0,1,2 direct; 3 = ULEB128 follows
	compactHdrSingleLine byte = 1 << 7 // single line at pc=0, file=0 encoded as ULEB128(line)

	// Self-relative string atom prefix tags (plain C-strings start with >= 0x03).
	compactStrTagDot   byte = 0x01 // [0x01][int32 pfxRel][rest\x00] => pfx + "." + rest
	compactStrTagSlash byte = 0x02 // [0x02][int32 dirRel][base\x00] => dir + "/" + base

	// Line stream opcodes.
	compactLineEnd      byte = 0x00
	compactLineSetFile  byte = 0x01 // + uleb(fileIdx)
	compactLineSwapAlt  byte = 0x02 // swap (curFile, curLine) <-> (altFile, altLine)
	compactLineStepFull byte = 0x03 // + uleb(pcSteps) + zigzag(lineDelta)
	compactLineVarBase  byte = 0x04 // 0x04..0x1F => pcSteps=1..28 + zigzag(lineDelta)
	compactLineFastBase byte = 0x20 // 0x20..0xFF => pcSteps(1..14) x lineDelta(-4..+11)
)

// CompactStrKind classifies a string referenced by a 4-byte PC-relative slot.
type CompactStrKind uint8

const (
	CompactStrRaw CompactStrKind = iota
	CompactStrFile
	CompactStrInl
)

// CompactStrReloc records one 4-byte little-endian signed PC-relative string
// reference slot inside a compact payload.
type CompactStrReloc struct {
	Offset uint32
	Kind   CompactStrKind
	Value  string
}

// CompactPayload holds one encoded v2 function payload and its string relocs.
type CompactPayload struct {
	Flags  uint32
	Bytes  []byte
	Relocs []CompactStrReloc
}

// CompactBatch holds encoded v2 payloads for a CGU along with per-CGU prefix
// statistics used by object patchers when deciding whether to split atoms.
type CompactBatch struct {
	Payloads      []CompactPayload
	InlPfxCounts  map[string]int
	FileDirCounts map[string]int
}

func zigzagEncode(v int64) uint64 {
	return uint64(v<<1) ^ uint64(v>>63)
}

func zigzagDecode(u uint64) int64 {
	return int64((u >> 1) ^ -(u & 1))
}

type compactInlNode struct {
	parent      int32
	nameIdx     uint32
	callFileIdx uint32
	callLine    uint32
	depth       int
}

type compactInlRange struct {
	lo      uint32
	hi      uint32
	nodeIdx int32
}

// buildCompactInlTree deduplicates inline call-site nodes in topological order
// and flattens overlapping parent/child PC ranges into sorted non-overlapping
// merged intervals.
func buildCompactInlTree(rawRanges []InlinedSite) ([]compactInlNode, []compactInlRange) {
	if len(rawRanges) == 0 {
		return nil, nil
	}
	n := len(rawRanges)
	depths := make([]int, n)
	order := make([]int, n)
	for i := range n {
		order[i] = i
		d := 0
		cur := int(rawRanges[i].ParentIdx)
		for steps := 0; cur >= 0 && cur < n && steps < n; steps++ {
			d++
			cur = int(rawRanges[cur].ParentIdx)
		}
		depths[i] = d
	}
	slices.SortStableFunc(order, func(a, b int) int {
		if depths[a] != depths[b] {
			if depths[a] < depths[b] {
				return -1
			}
			return 1
		}
		if a < b {
			return -1
		}
		return 1
	})

	type nodeKey struct {
		parent      int32
		nameIdx     uint32
		callFileIdx uint32
		callLine    uint32
	}
	nodeMap := make(map[nodeKey]int32, n)
	nodes := make([]compactInlNode, 0, n)
	rawToNode := make([]int32, n)
	for i := range rawToNode {
		rawToNode[i] = -1
	}
	for _, idx := range order {
		r := rawRanges[idx]
		parNode := int32(-1)
		parDepth := 0
		if r.ParentIdx >= 0 && int(r.ParentIdx) < n && rawToNode[r.ParentIdx] >= 0 {
			parNode = rawToNode[r.ParentIdx]
			parDepth = nodes[parNode].depth
		}
		k := nodeKey{
			parent:      parNode,
			nameIdx:     r.NameIdx,
			callFileIdx: r.CallFileIdx,
			callLine:    r.CallLine,
		}
		nid, ok := nodeMap[k]
		if !ok {
			nid = int32(len(nodes))
			nodeMap[k] = nid
			nodes = append(nodes, compactInlNode{
				parent:      parNode,
				nameIdx:     r.NameIdx,
				callFileIdx: r.CallFileIdx,
				callLine:    r.CallLine,
				depth:       parDepth + 1,
			})
		}
		rawToNode[idx] = nid
	}

	type rawSpan struct {
		lo    uint32
		hi    uint32
		nid   int32
		depth int
	}
	pts := make([]uint32, 0, n*2)
	spans := make([]rawSpan, 0, n)
	for i, r := range rawRanges {
		if r.EndOff <= r.StartOff {
			continue
		}
		nid := rawToNode[i]
		pts = append(pts, r.StartOff, r.EndOff)
		spans = append(spans, rawSpan{lo: r.StartOff, hi: r.EndOff, nid: nid, depth: nodes[nid].depth})
	}
	if len(pts) < 2 {
		return nil, nil
	}
	slices.Sort(pts)
	uniq := pts[:0]
	for _, p := range pts {
		if len(uniq) == 0 || uniq[len(uniq)-1] != p {
			uniq = append(uniq, p)
		}
	}
	var flat []compactInlRange
	for k := 0; k+1 < len(uniq); k++ {
		lo, hi := uniq[k], uniq[k+1]
		bestDepth := -1
		bestSpan := ^uint32(0)
		bestNode := int32(-1)
		for _, sp := range spans {
			if sp.lo <= lo && hi <= sp.hi {
				spanLen := sp.hi - sp.lo
				if sp.depth > bestDepth || (sp.depth == bestDepth && spanLen < bestSpan) {
					bestDepth = sp.depth
					bestSpan = spanLen
					bestNode = sp.nid
				}
			}
		}
		if bestNode < 0 {
			continue
		}
		if m := len(flat); m > 0 && flat[m-1].hi == lo && flat[m-1].nodeIdx == bestNode {
			flat[m-1].hi = hi
		} else {
			flat = append(flat, compactInlRange{lo: lo, hi: hi, nodeIdx: bestNode})
		}
	}
	if len(flat) == 0 {
		return nil, nil
	}

	used := make([]bool, len(nodes))
	for _, rg := range flat {
		for cur := rg.nodeIdx; cur >= 0 && int(cur) < len(nodes) && !used[cur]; cur = nodes[cur].parent {
			used[cur] = true
		}
	}
	remap := make([]int32, len(nodes))
	keptNodes := make([]compactInlNode, 0, len(nodes))
	for i, nd := range nodes {
		if !used[i] {
			remap[i] = -1
			continue
		}
		newPar := int32(-1)
		if nd.parent >= 0 {
			newPar = remap[nd.parent]
		}
		remap[i] = int32(len(keptNodes))
		nd.parent = newPar
		keptNodes = append(keptNodes, nd)
	}
	for i := range flat {
		flat[i].nodeIdx = remap[flat[i].nodeIdx]
	}
	return keptNodes, flat
}

func compactSortedLines(raw []LineEntry) []LineEntry {
	if len(raw) == 0 {
		return nil
	}
	lines := slices.Clone(raw)
	slices.SortStableFunc(lines, func(a, b LineEntry) int {
		if a.PCOff < b.PCOff {
			return -1
		}
		if a.PCOff > b.PCOff {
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

// EncodeCompactBatch encodes all functions of a CGU into v2 compact payloads.
func EncodeCompactBatch(funcs []*FuncRecord) CompactBatch {
	batch := CompactBatch{
		Payloads:      make([]CompactPayload, len(funcs)),
		InlPfxCounts:  make(map[string]int),
		FileDirCounts: make(map[string]int),
	}
	seenInl := make(map[string]bool)
	seenFiles := make(map[string]bool)
	goNameCounts := make(map[string]int, len(funcs))
	for _, f := range funcs {
		if f.GoName != "" {
			goNameCounts[f.GoName]++
		}
		for _, fp := range f.Files {
			if fp != "" && !seenFiles[fp] {
				seenFiles[fp] = true
				if d, _ := splitFileDirBase(fp); d != "" {
					batch.FileDirCounts[d]++
				}
			}
		}
		for _, nm := range f.InlNames {
			if nm != "" && !seenInl[nm] {
				seenInl[nm] = true
				if pfx, _ := splitSymPrefix(nm); len(pfx) >= 6 {
					batch.InlPfxCounts[pfx]++
				}
			}
		}
	}
	for i, f := range funcs {
		shareName := goNameCounts[f.GoName] >= 2 || seenInl[f.GoName]
		if shareName {
			if pfx, rest := splitSymPrefix(f.GoName); len(pfx) >= 6 && rest != "" && !seenInl[f.GoName] {
				seenInl[f.GoName] = true
				batch.InlPfxCounts[pfx]++
			}
		}
		batch.Payloads[i] = encodeCompactPayload(f, shareName)
	}
	return batch
}

// EncodeCompactPayload encodes one FuncRecord into the v2 compact binary format.
func EncodeCompactPayload(f *FuncRecord) CompactPayload {
	return encodeCompactPayload(f, false)
}

func encodeCompactPayload(f *FuncRecord, shareGoName bool) CompactPayload {
	lines := compactSortedLines(f.Lines)
	inlNodes, inlRanges := buildCompactInlTree(f.InlRanges)

	var usedFiles []string
	fileRemap := make(map[uint32]uint32, len(f.Files))
	remapFile := func(oldIdx uint32) uint32 {
		if ni, ok := fileRemap[oldIdx]; ok {
			return ni
		}
		var fp string
		if int(oldIdx) < len(f.Files) {
			fp = f.Files[oldIdx]
		}
		ni := uint32(len(usedFiles))
		usedFiles = append(usedFiles, fp)
		fileRemap[oldIdx] = ni
		return ni
	}
	for i := range lines {
		lines[i].FileIdx = remapFile(lines[i].FileIdx)
	}
	var usedInlNames []string
	inlRemap := make(map[uint32]uint32, len(f.InlNames))
	remapInl := func(oldIdx uint32) uint32 {
		if ni, ok := inlRemap[oldIdx]; ok {
			return ni
		}
		var nm string
		if int(oldIdx) < len(f.InlNames) {
			nm = f.InlNames[oldIdx]
		}
		ni := uint32(len(usedInlNames))
		usedInlNames = append(usedInlNames, nm)
		inlRemap[oldIdx] = ni
		return ni
	}
	for i := range inlNodes {
		inlNodes[i].callFileIdx = remapFile(inlNodes[i].callFileIdx)
		inlNodes[i].nameIdx = remapInl(inlNodes[i].nameIdx)
	}

	pcShift := uint(2)
	for _, le := range lines {
		if le.PCOff&3 != 0 {
			pcShift = 0
			break
		}
	}
	if pcShift == 2 {
		for _, rg := range inlRanges {
			if rg.lo&3 != 0 || rg.hi&3 != 0 {
				pcShift = 0
				break
			}
		}
	}
	if len(lines) == 0 && len(inlRanges) == 0 {
		pcShift = 0
	}

	flags := (f.Flags &^ (FlagCompact | FlagPCShift2)) | FlagCompact
	if pcShift == 2 {
		flags |= FlagPCShift2
	}

	goPfx, goRest := splitSymPrefix(f.GoName)
	useSharedName := shareGoName && f.GoName != "" && (len(goRest) >= 6 || len(f.GoName) >= 12)
	useNamePfx := !useSharedName && len(goPfx) >= 5 && goRest != ""

	hasLines := len(lines) > 0
	hasInl := len(inlNodes) > 0 && len(inlRanges) > 0
	singleLine := hasLines && len(lines) == 1 && lines[0].PCOff == 0 && lines[0].FileIdx == 0

	var hdr byte
	if useSharedName || useNamePfx {
		hdr |= compactHdrNamePfx
	}
	if hasLines {
		hdr |= compactHdrHasLines
	}
	if hasInl {
		hdr |= compactHdrHasInl
	}
	if singleLine {
		hdr |= compactHdrSingleLine
	}
	fileCode := min(len(usedFiles), 3)
	inlCode := min(len(usedInlNames), 3)
	hdr |= byte(fileCode) << compactHdrFileShift
	hdr |= byte(inlCode) << compactHdrInlShift

	var buf []byte
	var relocs []CompactStrReloc
	buf = append(buf, hdr)

	if useSharedName {
		relocs = append(relocs, CompactStrReloc{
			Offset: uint32(len(buf)),
			Kind:   CompactStrInl,
			Value:  f.GoName,
		})
		buf = append(buf, 0, 0, 0, 0, 0) // 4-byte atom ref + empty rest (len=0)
	} else if useNamePfx {
		relocs = append(relocs, CompactStrReloc{
			Offset: uint32(len(buf)),
			Kind:   CompactStrRaw,
			Value:  goPfx,
		})
		buf = append(buf, 0, 0, 0, 0)
		buf = appendPCLNString(buf, goRest)
	} else {
		buf = appendPCLNString(buf, f.GoName)
	}

	if fileCode == 3 {
		buf = appendULEB128(buf, uint64(len(usedFiles)))
	}
	for _, fp := range usedFiles {
		if fp != "" {
			relocs = append(relocs, CompactStrReloc{
				Offset: uint32(len(buf)),
				Kind:   CompactStrFile,
				Value:  fp,
			})
		}
		buf = append(buf, 0, 0, 0, 0)
	}

	if inlCode == 3 {
		buf = appendULEB128(buf, uint64(len(usedInlNames)))
	}
	for _, nm := range usedInlNames {
		if nm != "" {
			relocs = append(relocs, CompactStrReloc{
				Offset: uint32(len(buf)),
				Kind:   CompactStrInl,
				Value:  nm,
			})
		}
		buf = append(buf, 0, 0, 0, 0)
	}

	var initFile uint32
	var initLine int64
	if hasLines {
		initFile = lines[0].FileIdx
		initLine = int64(lines[0].Line)
		if singleLine {
			buf = appendULEB128(buf, uint64(lines[0].Line))
		} else {
			buf = encodeCompactLines(buf, lines, len(usedFiles), pcShift)
		}
	}

	if hasInl {
		buf = encodeCompactInlTree(buf, inlNodes, inlRanges, initFile, initLine, pcShift)
	}

	return CompactPayload{
		Flags:  flags,
		Bytes:  buf,
		Relocs: relocs,
	}
}

func encodeCompactLines(buf []byte, lines []LineEntry, numFiles int, pcShift uint) []byte {
	l0 := lines[0]
	if l0.PCOff > 0 || l0.Line == 0 {
		buf = append(buf, 0x00)
		buf = appendULEB128(buf, uint64(l0.PCOff>>pcShift))
	}
	buf = appendULEB128(buf, uint64(l0.Line))
	if numFiles > 1 {
		buf = appendULEB128(buf, uint64(l0.FileIdx))
	}

	var lastLine [16]int32
	curFile := l0.FileIdx
	curLine := int64(l0.Line)
	if curFile < 16 {
		lastLine[curFile] = int32(curLine)
	}
	altFile := ^uint32(0)
	altLine := int64(0)
	curPC := l0.PCOff

	for i := 1; i < len(lines); i++ {
		le := lines[i]
		steps := uint64((le.PCOff - curPC) >> pcShift)
		if steps == 0 {
			continue
		}
		if le.FileIdx != curFile {
			if curFile < 16 {
				lastLine[curFile] = int32(curLine)
			}
			if le.FileIdx == altFile {
				altFile, curFile = curFile, altFile
				altLine, curLine = curLine, altLine
				buf = append(buf, compactLineSwapAlt)
			} else {
				altFile, altLine = curFile, curLine
				curFile = le.FileIdx
				if curFile < 16 {
					curLine = int64(lastLine[curFile])
				} else {
					curLine = 0
				}
				buf = append(buf, compactLineSetFile)
				buf = appendULEB128(buf, uint64(curFile))
			}
		}
		ld := int64(le.Line) - curLine
		if steps >= 1 && steps <= 14 && ld >= -4 && ld <= 11 {
			buf = append(buf, compactLineFastBase+byte(((steps-1)<<4)|uint64(ld+4)))
		} else if steps >= 1 && steps <= 28 {
			buf = append(buf, compactLineVarBase+byte(steps-1))
			buf = appendULEB128(buf, zigzagEncode(ld))
		} else {
			buf = append(buf, compactLineStepFull)
			buf = appendULEB128(buf, steps)
			buf = appendULEB128(buf, zigzagEncode(ld))
		}
		curPC = le.PCOff
		curLine = int64(le.Line)
	}
	return append(buf, compactLineEnd)
}

func encodeCompactInlTree(buf []byte, nodes []compactInlNode, ranges []compactInlRange, initFile uint32, initLine int64, pcShift uint) []byte {
	buf = appendULEB128(buf, uint64(len(nodes)))
	curCF := initFile
	prevCL := initLine
	for i, nd := range nodes {
		ld := int64(nd.callLine) - prevCL
		sameCF := nd.callFileIdx == curCF
		var tag byte
		if sameCF {
			tag |= 0x80
		}
		parMode := byte(0)
		if nd.parent >= 0 {
			if int(nd.parent) == i-1 {
				parMode = 1
			} else {
				parMode = 2
			}
		}
		tag |= parMode << 5
		nameCode := byte(7)
		if nd.nameIdx < 7 {
			nameCode = byte(nd.nameIdx)
		}
		tag |= nameCode << 2
		clCode := byte(3)
		if ld >= 0 && ld <= 2 {
			clCode = byte(ld)
		}
		tag |= clCode
		buf = append(buf, tag)
		if parMode == 2 {
			buf = appendULEB128(buf, uint64(nd.parent))
		}
		if !sameCF {
			buf = appendULEB128(buf, uint64(nd.callFileIdx))
			curCF = nd.callFileIdx
		}
		if nameCode == 7 {
			buf = appendULEB128(buf, uint64(nd.nameIdx))
		}
		if clCode == 3 {
			buf = appendULEB128(buf, zigzagEncode(ld))
		}
		prevCL = int64(nd.callLine)
	}

	buf = appendULEB128(buf, uint64(len(ranges)))
	var prevHi uint32
	prevNid := int32(-1)
	for _, rg := range ranges {
		lo := rg.lo >> pcShift
		hi := rg.hi >> pcShift
		gap := lo - prevHi
		rlen := hi - lo
		isSame := prevNid >= 0 && rg.nodeIdx == prevNid
		isNext := rg.nodeIdx == prevNid+1
		switch {
		case isSame && gap <= 7 && rlen >= 1 && rlen <= 8:
			buf = append(buf, byte((gap<<3)|(rlen-1)))
		case isNext && gap <= 7 && rlen >= 1 && rlen <= 8:
			buf = append(buf, 0x40|byte((gap<<3)|(rlen-1)))
		case gap <= 14 && rlen >= 1 && rlen <= 8:
			buf = append(buf, 0x80+byte((gap<<3)|(rlen-1)))
			buf = appendULEB128(buf, uint64(rg.nodeIdx))
		case isSame:
			buf = append(buf, 0xfd)
			buf = appendULEB128(buf, uint64(gap))
			buf = appendULEB128(buf, uint64(rlen))
		case isNext:
			buf = append(buf, 0xfe)
			buf = appendULEB128(buf, uint64(gap))
			buf = appendULEB128(buf, uint64(rlen))
		default:
			buf = append(buf, 0xff)
			buf = appendULEB128(buf, uint64(gap))
			buf = appendULEB128(buf, uint64(rlen))
			buf = appendULEB128(buf, uint64(rg.nodeIdx))
		}
		prevHi = hi
		prevNid = rg.nodeIdx
	}
	return buf
}
