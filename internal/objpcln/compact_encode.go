package objpcln

import "slices"

// CompactPayload holds one encoded canonical compact PCLN function payload.
// When HasPoolRel is true, Bytes[1:5] is the 4-byte little-endian signed
// PC-relative slot targeting the CGU/container compactPool.
type CompactPayload struct {
	Flags      uint32
	Bytes      []byte
	HasPoolRel bool
}

// CompactBatch holds the shared string pool and encoded payloads for a CGU or
// external .pclntab container.
type CompactBatch struct {
	Pool     *compactPool
	Payloads []CompactPayload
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

// EncodeCompactBatch encodes all functions of a CGU into the canonical compact
// format with a single per-CGU front-coded string pool.
func EncodeCompactBatch(funcs []*FuncRecord) CompactBatch {
	return encodeCompactBatch(funcs, false)
}

// EncodeCompactBatchForExternal encodes all linked functions of an external
// .pclntab sidecar with a single global front-coded string pool.
func EncodeCompactBatchForExternal(funcs []*FuncRecord) CompactBatch {
	return encodeCompactBatch(funcs, true)
}

func encodeCompactBatch(funcs []*FuncRecord, shareAllInl bool) CompactBatch {
	pool := buildCompactPool(funcs, shareAllInl)
	batch := CompactBatch{
		Pool:     pool,
		Payloads: make([]CompactPayload, len(funcs)),
	}
	for i, f := range funcs {
		batch.Payloads[i] = encodeCompactPayloadWithPool(f, pool)
	}
	return batch
}

// EncodeCompactPayload encodes a single FuncRecord as a standalone compact batch.
func EncodeCompactPayload(f *FuncRecord) CompactBatch {
	return encodeCompactBatch([]*FuncRecord{f}, false)
}

func encodeCompactPayloadWithPool(f *FuncRecord, pool *compactPool) CompactPayload {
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

	flags := (f.Flags &^ (FlagCompact | FlagCompactV4 | FlagPCShift2)) | FlagCompact | FlagCompactV4
	if pcShift == 2 {
		flags |= FlagPCShift2
	}

	hasLines := len(lines) > 0
	hasInl := len(inlNodes) > 0 && len(inlRanges) > 0
	singleLine := hasLines && len(lines) == 1 && lines[0].PCOff == 0 && lines[0].FileIdx == 0

	// Decide name encoding against pool.
	namePoolIdx, nameRest, nameIsShared, nameInPool := pool.lookupSymPrefix(f.GoName)

	// Determine whether this payload references the pool at all.
	usesPool := nameInPool || len(usedFiles) > 0
	if !usesPool && hasInl {
		for _, nm := range usedInlNames {
			if _, ok := pool.lookup(nm); ok {
				usesPool = true
				break
			}
			if _, _, _, ok := pool.lookupSymPrefix(nm); ok {
				usesPool = true
				break
			}
		}
	}

	var hdr byte
	if usesPool {
		hdr |= compactHdrHasPool
	}
	if nameInPool {
		hdr |= compactHdrNamePfx
		if nameIsShared {
			hdr |= compactHdrNameShared
		}
	}
	if hasInl {
		hdr |= compactHdrHasInl
	}
	if hasLines {
		hdr |= compactHdrHasLines
	}
	if singleLine {
		hdr |= compactHdrSingleLine
	}
	fileCode := min(len(usedFiles), 3)
	hdr |= byte(fileCode) << compactHdrFileShift

	var buf []byte
	var encTmp []byte
	appendDictStr := func(s string) {
		encTmp = encodeCompactDict(encTmp[:0], s)
		buf = appendULEB128(buf, uint64(len(encTmp)))
		buf = append(buf, encTmp...)
	}

	buf = append(buf, hdr)
	if usesPool {
		buf = append(buf, 0, 0, 0, 0) // int32 poolRel placeholder at offset 1..4
	}

	if nameInPool {
		buf = appendULEB128(buf, uint64(namePoolIdx))
		if !nameIsShared {
			appendDictStr(nameRest)
		}
	} else {
		appendDictStr(f.GoName)
	}

	if fileCode == 3 {
		buf = appendULEB128(buf, uint64(len(usedFiles)))
	}
	for _, fp := range usedFiles {
		idx, _ := pool.lookup(pool.fileKey(fp))
		buf = appendULEB128(buf, uint64(idx))
	}

	if hasInl {
		allPool := true
		for _, nm := range usedInlNames {
			if _, ok := pool.lookup(nm); !ok {
				allPool = false
				break
			}
		}
		if allPool {
			buf = appendULEB128(buf, uint64(len(usedInlNames))<<1)
			for _, nm := range usedInlNames {
				idx, _ := pool.lookup(nm)
				buf = appendULEB128(buf, uint64(idx))
			}
		} else {
			buf = appendULEB128(buf, (uint64(len(usedInlNames))<<1)|1)
			for _, nm := range usedInlNames {
				if idx, ok := pool.lookup(nm); ok {
					buf = appendULEB128(buf, uint64(idx)<<1)
					continue
				}
				if idx, rest, _, ok := pool.lookupSymPrefix(nm); ok {
					buf = appendULEB128(buf, ((uint64(idx)+1)<<1)|1)
					appendDictStr(rest)
					continue
				}
				buf = appendULEB128(buf, 1) // inline standalone (pfxPlus1 = 0, bit 0 = 1)
				appendDictStr(nm)
			}
		}
	}

	if hasLines || hasInl {
		var bw compactBitWriter
		var initFile uint32
		var initLine int64
		if hasLines {
			initFile = lines[0].FileIdx
			initLine = int64(lines[0].Line)
			if singleLine {
				bw.writeQuant(huffEncQWide, uint64(lines[0].Line))
			} else {
				encodeCompactLinesBits(&bw, lines, pcShift)
			}
		}
		if hasInl {
			encodeCompactInlBits(&bw, inlNodes, inlRanges, initFile, initLine, pcShift)
		}
		buf = append(buf, bw.flush()...)
	}

	return CompactPayload{
		Flags:      flags,
		Bytes:      buf,
		HasPoolRel: usesPool,
	}
}

func encodeCompactLinesBits(bw *compactBitWriter, lines []LineEntry, pcShift uint) {
	l0 := lines[0]
	if l0.PCOff == 0 {
		bw.writeBit(0)
	} else {
		bw.writeBit(1)
		bw.writeQuant(huffEncQSmall, uint64(l0.PCOff>>pcShift))
	}
	bw.writeQuant(huffEncQWide, uint64(l0.Line))

	var lastLine [compactLastLineCacheN]int32
	curFile := l0.FileIdx
	curLine := int64(l0.Line)
	if curFile < compactLastLineCacheN {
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
			if curFile < compactLastLineCacheN {
				lastLine[curFile] = int32(curLine)
			}
			if le.FileIdx == altFile {
				altFile, curFile = curFile, altFile
				altLine, curLine = curLine, altLine
				bw.writeHuff(huffEncLine, compactLineSwapAlt)
			} else {
				altFile, altLine = curFile, curLine
				curFile = le.FileIdx
				if curFile < compactLastLineCacheN {
					curLine = int64(lastLine[curFile])
				} else {
					curLine = 0
				}
				if curFile < 7 {
					bw.writeHuff(huffEncLine, compactLineSetFile0+int(curFile))
				} else {
					bw.writeHuff(huffEncLine, compactLineSetFileN)
					bw.writeQuant(huffEncQSmall, uint64(curFile-7))
				}
			}
		}
		if steps <= compactLineStepDirectMax {
			bw.writeHuff(huffEncLine, int(steps-1))
		} else {
			bw.writeBucket10(huffEncLine, compactLineStepDirectMax, steps-(compactLineStepDirectMax+1))
		}
		bw.writeLineDelta(int64(le.Line) - curLine)
		curPC = le.PCOff
		curLine = int64(le.Line)
	}
	bw.writeHuff(huffEncLine, compactLineEnd)
}

func encodeCompactInlBits(bw *compactBitWriter, nodes []compactInlNode, ranges []compactInlRange, initFile uint32, initLine int64, pcShift uint) {
	bw.writeQuant(huffEncQSmall, uint64(len(nodes)))
	curCF := initFile
	prevCL := initLine
	nextName := uint32(0)
	for i, nd := range nodes {
		pm := 0
		if nd.parent >= 0 {
			if int(nd.parent) == i-1 {
				pm = 1
			} else {
				pm = 2
			}
		}
		sameFile := 0
		if nd.callFileIdx == curCF {
			sameFile = 1
		}
		isNext := 0
		if nd.nameIdx == nextName {
			isNext = 1
			nextName++
		}
		bw.writeHuff(huffEncNode, (pm*2+sameFile)*2+isNext)
		if pm == 2 {
			bw.writeQuant(huffEncQSmall, uint64(i-1-int(nd.parent)))
		}
		if sameFile == 0 {
			bw.writeQuant(huffEncQSmall, uint64(nd.callFileIdx))
			curCF = nd.callFileIdx
		}
		if isNext == 0 {
			bw.writeQuant(huffEncQSmall, uint64(nd.nameIdx))
		}
		bw.writeLineDelta(int64(nd.callLine) - prevCL)
		prevCL = int64(nd.callLine)
	}

	bw.writeQuant(huffEncQSmall, uint64(len(ranges)))
	var prevHi uint32
	prevNid := int32(-1)
	prev2Nid := int32(-1)
	for _, rg := range ranges {
		lo := rg.lo >> pcShift
		hi := rg.hi >> pcShift
		gap := lo - prevHi
		rlen := hi - lo
		parPrev := int32(-1)
		if prevNid >= 0 && int(prevNid) < len(nodes) {
			parPrev = nodes[prevNid].parent
		}
		var nm int
		switch {
		case prevNid >= 0 && rg.nodeIdx == prevNid:
			nm = 0
		case rg.nodeIdx == prevNid+1:
			nm = 1
		case parPrev >= 0 && rg.nodeIdx == parPrev:
			nm = 2
		case prev2Nid >= 0 && rg.nodeIdx == prev2Nid:
			nm = 3
		default:
			nm = 4
		}
		hasGap := 0
		if gap > 0 {
			hasGap = 1
		}
		bw.writeHuff(huffEncRng, nm*2+hasGap)
		if gap > 0 {
			if gap <= compactGapDirectMax {
				bw.writeHuff(huffEncGap, int(gap-1))
			} else {
				bw.writeBucket10(huffEncGap, compactGapDirectMax, uint64(gap-(compactGapDirectMax+1)))
			}
		}
		if rlen <= compactRlenDirectMax {
			bw.writeHuff(huffEncRlen, int(rlen-1))
		} else {
			bw.writeBucket10(huffEncRlen, compactRlenDirectMax, uint64(rlen-(compactRlenDirectMax+1)))
		}
		if nm == 4 {
			bw.writeQuant(huffEncQSmall, uint64(rg.nodeIdx))
		}
		if rg.nodeIdx != prevNid {
			prev2Nid = prevNid
		}
		prevHi = hi
		prevNid = rg.nodeIdx
	}
}
