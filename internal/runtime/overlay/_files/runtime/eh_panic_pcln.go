//go:build llgo && (darwin || linux || (windows && amd64))

package runtime

import "unsafe"

// Zero-allocation, non-unwinding .llgo_pcln v1 and v2 compact metadata reader
// and inline-frame expander used exclusively by fatal panic traceback printing
// on Darwin, Linux, and Win64 (full and freestanding runtime builds).

const (
	ehMaxInlineDepth = 16
	ehStrBufCap      = 512
	ehInlStackCap    = 256
	ehPageAlignBytes = uintptr(65536)
)

type ehPCLNInlNode struct {
	idx, parent                 int32
	nameIdx, callFileIdx, cLine uint32
}

type ehPCLNFrameRef struct {
	isV2       bool
	isInl      bool
	payload    uintptr
	inlBase    uintptr
	numInl     uintptr
	inlNameIdx uint32
	filesBase  uintptr
	numFiles   uintptr
	fileIdx    uint32
	line       int
	entry      uintptr
	v1NamePtr  uintptr
	v1NameLen  int
	v1FilePtr  uintptr
	v1FileLen  int
}

var ehInlNodeScratch [ehInlStackCap]ehPCLNInlNode

//go:nosplit
//go:nowritebarrierrec
func ehPCLNFindEntryNoAlloc(pc uintptr) (pclnRawEntry, bool) {
	if pc == 0 {
		return pclnRawEntry{}, false
	}
	if raw := rtAtomicLoadPtr(&rtPCLNTablePtr); raw != nil {
		if e := rtPCLNBSearch((*rtPCLNTable)(raw), pc); e != nil {
			return *e, true
		}
		return pclnRawEntry{}, false
	}
	start, end := rtPCLNStart(), rtPCLNEnd()
	entSz := unsafe.Sizeof(pclnDiskEntry{})
	if start == 0 || end <= start {
		return pclnRawEntry{}, false
	}
	count := int((end - start) / entSz)
	var best pclnRawEntry
	found := false
	for i := 0; i < count; i++ {
		e, ok := rtPCLNDecodeDiskEntry(start + uintptr(i)*entSz)
		if !ok {
			continue
		}
		if (e.fnSize == 0 && pc == e.fnAddr) || (e.fnSize != 0 && pc >= e.fnAddr && pc < e.fnAddr+uintptr(e.fnSize)) {
			if !found || e.fnSize > best.fnSize {
				best = e
				found = true
			}
		}
	}
	return best, found
}

//go:nosplit
//go:nowritebarrierrec
func ehPCLNReadULEB128(p uintptr) (uint64, uintptr) {
	var res uint64
	for shift := uint(0); ; shift += 7 {
		b := *(*byte)(unsafe.Pointer(p))
		p++
		res |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return res, p
		}
	}
}

//go:nosplit
//go:nowritebarrierrec
func ehPCLNReadU32(p uintptr) (uint32, uintptr) {
	v, next := ehPCLNReadULEB128(p)
	return uint32(v), next
}

//go:nosplit
//go:nowritebarrierrec
func ehPCLNSkipULEB128(p uintptr, count uint64) uintptr {
	for ; count > 0; count-- {
		_, p = ehPCLNReadULEB128(p)
	}
	return p
}

//go:nosplit
//go:nowritebarrierrec
func ehPCLNReadStrSpan(p uintptr) (ptr uintptr, length int, next uintptr) {
	n, after := ehPCLNReadULEB128(p)
	return after, int(n), after + uintptr(n)
}

//go:nosplit
//go:nowritebarrierrec
func ehPCLNSkipStrings(p uintptr, count uint64) uintptr {
	for ; count > 0; count-- {
		n, after := ehPCLNReadULEB128(p)
		p = after + uintptr(n)
	}
	return p
}

//go:nosplit
//go:nowritebarrierrec
func ehPCLNStrSpanAt(base uintptr, count, want uint64) (uintptr, int) {
	if want >= count {
		return 0, 0
	}
	ptr, length, _ := ehPCLNReadStrSpan(ehPCLNSkipStrings(base, want))
	return ptr, length
}

//go:nosplit
//go:nowritebarrierrec
func ehBufAppendBytes(dst *[ehStrBufCap]byte, pos int, src uintptr, n int) int {
	if src == 0 || n <= 0 || pos >= len(dst) {
		return pos
	}
	rem := len(dst) - pos
	if n > rem {
		n = rem
	}
	for i := 0; i < n; i++ {
		dst[pos+i] = *(*byte)(unsafe.Pointer(src + uintptr(i)))
	}
	return pos + n
}

//go:nosplit
//go:nowritebarrierrec
func ehBufAppendCStr(dst *[ehStrBufCap]byte, pos int, src uintptr) int {
	if src == 0 {
		return pos
	}
	for i := uintptr(0); pos < len(dst); i++ {
		b := *(*byte)(unsafe.Pointer(src + i))
		if b == 0 {
			break
		}
		dst[pos] = b
		pos++
	}
	return pos
}

//go:nosplit
//go:nowritebarrierrec
func ehPCLNAppendResolvedStr(dst *[ehStrBufCap]byte, pos int, slotAddr uintptr, depth int) int {
	if slotAddr == 0 || depth > 4 || pos >= len(dst) {
		return pos
	}
	p := unsafe.Pointer(slotAddr)
	rel := int32(uint32(*(*byte)(p)) |
		uint32(*(*byte)(unsafe.Add(p, 1)))<<8 |
		uint32(*(*byte)(unsafe.Add(p, 2)))<<16 |
		uint32(*(*byte)(unsafe.Add(p, 3)))<<24)
	if rel == 0 {
		return pos
	}
	tgt := uintptr(int64(slotAddr) + int64(rel))
	tag := *(*byte)(unsafe.Pointer(tgt))
	if tag == 0 {
		return pos
	}
	if tag > 2 {
		return ehBufAppendCStr(dst, pos, tgt)
	}
	start := pos
	pos = ehPCLNAppendResolvedStr(dst, pos, tgt+1, depth+1)
	pfxLen := pos - start
	if pfxLen > 0 {
		sep := byte('.')
		if tag == 2 {
			if pfxLen == 1 && dst[start] == '/' {
				sep = 0
			} else {
				sep = '/'
			}
		}
		if sep != 0 && pos < len(dst) {
			dst[pos] = sep
			pos++
		}
	}
	return ehBufAppendCStr(dst, pos, tgt+5)
}

//go:nosplit
//go:nowritebarrierrec
func ehPCLNFormatV2FuncName(dst *[ehStrBufCap]byte, base uintptr) int {
	if base == 0 {
		return 0
	}
	if *(*byte)(unsafe.Pointer(base))&1 == 0 {
		ptr, length, _ := ehPCLNReadStrSpan(base + 1)
		return ehBufAppendBytes(dst, 0, ptr, length)
	}
	restPtr, restLen, _ := ehPCLNReadStrSpan(base + 5)
	pos := ehPCLNAppendResolvedStr(dst, 0, base+1, 0)
	if restLen == 0 {
		return pos
	}
	if pos > 0 && pos < len(dst) {
		dst[pos] = '.'
		pos++
	}
	return ehBufAppendBytes(dst, pos, restPtr, restLen)
}

//go:nosplit
//go:nowritebarrierrec
func ehPCLNFormatV2Slot(dst *[ehStrBufCap]byte, base, count uintptr, idx uint32) int {
	if uintptr(idx) >= count {
		return 0
	}
	return ehPCLNAppendResolvedStr(dst, 0, base+uintptr(idx)*4, 0)
}

//go:nosplit
//go:nowritebarrierrec
func ehPCLNScanLinesV2(p uintptr, numFiles, pcOff uint64, pcShift uint, needEnd bool) (initFile uint32, initLine int64, leafFile, leafLine uint32, hasLine bool, nextP uintptr) {
	var curPC, f0 uint64
	if *(*byte)(unsafe.Pointer(p)) == 0 {
		curPC, p = ehPCLNReadULEB128(p + 1)
		curPC <<= pcShift
	}
	ln0, p := ehPCLNReadULEB128(p)
	if numFiles > 1 {
		f0, p = ehPCLNReadULEB128(p)
	}
	initFile, initLine = uint32(f0), int64(ln0)
	var lastLine [16]int32
	curFile, curLine, altFile, altLine := initFile, initLine, ^uint32(0), int64(0)
	if curFile < 16 {
		lastLine[curFile] = int32(curLine)
	}
	done := curPC > pcOff
	if !done {
		hasLine, leafFile, leafLine = true, initFile, uint32(initLine)
	}
	for !done || needEnd {
		op := *(*byte)(unsafe.Pointer(p))
		p++
		if op == 0 {
			break
		}
		if op <= 2 {
			var f uint32
			if op == 1 {
				f, p = ehPCLNReadU32(p)
			}
			if !done {
				if curFile < 16 {
					lastLine[curFile] = int32(curLine)
				}
				if op == 2 {
					altFile, curFile, altLine, curLine = curFile, altFile, curLine, altLine
				} else {
					altFile, altLine, curFile, curLine = curFile, curLine, f, 0
					if curFile < 16 {
						curLine = int64(lastLine[curFile])
					}
				}
			}
			continue
		}
		steps, ld := uint64(0), int64(0)
		if op >= 0x20 {
			steps, ld = uint64((op-0x20)>>4)+1, int64((op-0x20)&15)-4
		} else {
			if steps = uint64(op-4) + 1; op == 3 {
				steps, p = ehPCLNReadULEB128(p)
			}
			var zz uint64
			zz, p = ehPCLNReadULEB128(p)
			ld = int64((zz >> 1) ^ -(zz & 1))
		}
		if !done {
			if nextPC := curPC + (steps << pcShift); nextPC > pcOff {
				done = true
			} else {
				curPC, curLine, leafFile, leafLine = nextPC, curLine+ld, curFile, uint32(curLine+ld)
			}
		}
	}
	return initFile, initLine, leafFile, leafLine, hasLine, p
}

//go:nosplit
//go:nowritebarrierrec
func ehPCLNReadV1Range(p uintptr, idx int32) ehPCLNInlNode {
	nIdx, p := ehPCLNReadU32(p)
	cfIdx, p := ehPCLNReadU32(p)
	cLn, p := ehPCLNReadU32(p)
	parP1, _ := ehPCLNReadU32(p)
	return ehPCLNInlNode{idx, int32(parP1) - 1, nIdx, cfIdx, cLn}
}

//go:nosplit
//go:nowritebarrierrec
func ehPCLNExpandNoAlloc(e *pclnRawEntry, queryPC uintptr, out *[ehMaxInlineDepth]ehPCLNFrameRef) int {
	if e == nil || e.payload == nil || queryPC < e.fnAddr {
		return 0
	}
	pcOff := uint64(queryPC - e.fnAddr)
	base := uintptr(e.payload)
	if e.flags&pclnFlagCompact != 0 {
		hdr := *(*byte)(unsafe.Pointer(base))
		pcShift := uint(0)
		if e.flags&pclnFlagPCShift2 != 0 {
			pcShift = 2
		}
		var p uintptr
		if hdr&1 == 0 {
			_, _, p = ehPCLNReadStrSpan(base + 1)
		} else {
			_, _, p = ehPCLNReadStrSpan(base + 5)
		}
		nf, ni := uint64((hdr>>3)&3), uint64((hdr>>5)&3)
		if nf == 3 {
			nf, p = ehPCLNReadULEB128(p)
		}
		filesBase, numFiles := p, uintptr(nf)
		p += numFiles * 4
		if ni == 3 {
			ni, p = ehPCLNReadULEB128(p)
		}
		inlBase, numInl := p, uintptr(ni)
		p += numInl * 4

		var initFile, leafFile uint32
		var initLine int64
		var leafLine int
		hasFile := false
		if hdr&2 != 0 {
			if hdr&0x80 != 0 {
				var ln uint64
				ln, p = ehPCLNReadULEB128(p)
				initLine, leafFile, leafLine, hasFile = int64(ln), 0, int(ln), numFiles > 0
			} else {
				var ll uint32
				var ok bool
				initFile, initLine, leafFile, ll, ok, p = ehPCLNScanLinesV2(p, uint64(numFiles), pcOff, pcShift, hdr&4 != 0)
				if ok {
					leafLine, hasFile = int(ll), true
				}
			}
		}
		if hdr&4 == 0 {
			fIdx := ^uint32(0)
			if hasFile {
				fIdx = leafFile
			}
			out[0] = ehPCLNFrameRef{
				isV2: true, payload: base,
				filesBase: filesBase, numFiles: numFiles, fileIdx: fIdx,
				line: leafLine, entry: e.fnAddr,
			}
			return 1
		}
		return ehPCLNDecodeInlV2NoAlloc(p, base, initFile, initLine, pcOff, pcShift, leafFile, leafLine, hasFile, filesBase, numFiles, inlBase, numInl, e.fnAddr, out)
	}

	// v1 payload format.
	fnPtr, fnLen, p := ehPCLNReadStrSpan(base)
	numFiles, filesBase := ehPCLNReadULEB128(p)
	numLines, p := ehPCLNReadULEB128(ehPCLNSkipStrings(filesBase, numFiles))
	curPC, lf, ll := uint64(0), ^uint64(0), uint64(0)
	for i := uint64(0); i < numLines; i++ {
		delta, nextA := ehPCLNReadULEB128(p)
		if curPC += delta; curPC > pcOff {
			p = ehPCLNSkipULEB128(nextA, 2+(numLines-1-i)*3)
			break
		}
		lf, nextA = ehPCLNReadULEB128(nextA)
		ll, p = ehPCLNReadULEB128(nextA)
	}
	leafFilePtr, leafFileLen := ehPCLNStrSpanAt(filesBase, numFiles, lf)
	numInlNames, inlNamesBase := ehPCLNReadULEB128(p)
	numInlRanges, rangesBase := ehPCLNReadULEB128(ehPCLNSkipStrings(inlNamesBase, numInlNames))
	p = rangesBase
	var matched [ehMaxInlineDepth]ehPCLNInlNode
	mCount := 0
	for i := uint64(0); i < numInlRanges; i++ {
		sOff, nextA := ehPCLNReadULEB128(p)
		eOff, nextB := ehPCLNReadULEB128(nextA)
		if pcOff >= sOff && pcOff < eOff && mCount < ehMaxInlineDepth {
			matched[mCount] = ehPCLNReadV1Range(nextB, int32(i))
			mCount++
		}
		p = ehPCLNSkipULEB128(nextB, 4)
	}
	if mCount == 0 {
		out[0] = ehPCLNFrameRef{
			entry: e.fnAddr, line: int(ll),
			v1NamePtr: fnPtr, v1NameLen: fnLen,
			v1FilePtr: leafFilePtr, v1FileLen: leafFileLen,
		}
		return 1
	}
	deepest, deepestDepth := 0, -1
	for j := 0; j < mCount; j++ {
		d, prev := 0, matched[j].idx
		for cur := matched[j].parent; cur >= 0 && cur < prev && uint64(cur) < numInlRanges && d < ehMaxInlineDepth; d++ {
			prev, cur = cur, ehPCLNReadV1Range(ehPCLNSkipULEB128(rangesBase, uint64(cur)*6+2), cur).parent
		}
		if d > deepestDepth {
			deepestDepth, deepest = d, j
		}
	}
	count := 0
	curFilePtr, curFileLen, curLine := leafFilePtr, leafFileLen, int(ll)
	r := matched[deepest]
	for count < ehMaxInlineDepth-1 {
		nPtr, nLen := ehPCLNStrSpanAt(inlNamesBase, numInlNames, uint64(r.nameIdx))
		out[count] = ehPCLNFrameRef{
			isInl: true, entry: e.fnAddr, line: curLine,
			v1NamePtr: nPtr, v1NameLen: nLen,
			v1FilePtr: curFilePtr, v1FileLen: curFileLen,
		}
		count++
		curFilePtr, curFileLen = ehPCLNStrSpanAt(filesBase, numFiles, uint64(r.callFileIdx))
		curLine = int(r.cLine)
		if r.parent < 0 || r.parent >= r.idx || uint64(r.parent) >= numInlRanges {
			break
		}
		r = ehPCLNReadV1Range(ehPCLNSkipULEB128(rangesBase, uint64(r.parent)*6+2), r.parent)
	}
	out[count] = ehPCLNFrameRef{
		entry: e.fnAddr, line: curLine,
		v1NamePtr: fnPtr, v1NameLen: fnLen,
		v1FilePtr: curFilePtr, v1FileLen: curFileLen,
	}
	return count + 1
}

//go:nosplit
//go:nowritebarrierrec
func ehPCLNDecodeInlV2NoAlloc(p, payloadBase uintptr, initFile uint32, initLine int64, pcOff uint64, pcShift uint, leafFile uint32, leafLine int, hasFile bool, filesBase, numFiles, inlBase, numInl, fnAddr uintptr, out *[ehMaxInlineDepth]ehPCLNFrameRef) int {
	numNodes, p := ehPCLNReadULEB128(p)
	nodesPtr := unsafe.Pointer(&ehInlNodeScratch[0])
	var heapNodes unsafe.Pointer
	var allocSz uintptr
	if numNodes > ehInlStackCap {
		need := uintptr(numNodes) * unsafe.Sizeof(ehPCLNInlNode{})
		allocSz = (need + ehPageAlignBytes - 1) &^ (ehPageAlignBytes - 1)
		heapNodes = osAllocPages(allocSz)
		if heapNodes == nil {
			fIdx := ^uint32(0)
			if hasFile {
				fIdx = leafFile
			}
			out[0] = ehPCLNFrameRef{
				isV2: true, payload: payloadBase,
				filesBase: filesBase, numFiles: numFiles, fileIdx: fIdx,
				line: leafLine, entry: fnAddr,
			}
			return 1
		}
		nodesPtr = heapNodes
	}
	curCF, prevCL := initFile, initLine
	for i := uint64(0); i < numNodes; i++ {
		tag := *(*byte)(unsafe.Pointer(p))
		p++
		par, nIdx, ld := int32(-1), uint32((tag>>2)&7), int64(tag&3)
		if pm := (tag >> 5) & 3; pm == 1 {
			par = int32(i) - 1
		} else if pm == 2 {
			var pv uint32
			pv, p = ehPCLNReadU32(p)
			par = int32(pv)
		}
		if tag&0x80 == 0 {
			curCF, p = ehPCLNReadU32(p)
		}
		if nIdx == 7 {
			nIdx, p = ehPCLNReadU32(p)
		}
		if ld == 3 {
			var zz uint64
			zz, p = ehPCLNReadULEB128(p)
			ld = int64((zz >> 1) ^ -(zz & 1))
		}
		prevCL += ld
		*(*ehPCLNInlNode)(unsafe.Add(nodesPtr, uintptr(i)*unsafe.Sizeof(ehPCLNInlNode{}))) = ehPCLNInlNode{int32(i), par, nIdx, curCF, uint32(prevCL)}
	}
	numRanges, p := ehPCLNReadULEB128(p)
	var prevHi uint64
	prevNid, matched := int32(-1), int32(-1)
	for i := uint64(0); i < numRanges; i++ {
		op := *(*byte)(unsafe.Pointer(p))
		p++
		var gap, rlen uint64
		nid := prevNid
		if op < 0x80 {
			nid, gap, rlen = prevNid+int32(op>>6), uint64((op>>3)&7), uint64(op&7)+1
		} else {
			if op < 0xfd {
				gap, rlen = uint64((op-0x80)>>3), uint64(op&7)+1
			} else {
				gap, p = ehPCLNReadULEB128(p)
				rlen, p = ehPCLNReadULEB128(p)
			}
			if op == 0xfe {
				nid = prevNid + 1
			} else if op != 0xfd {
				var nv uint32
				nv, p = ehPCLNReadU32(p)
				nid = int32(nv)
			}
		}
		lo := prevHi + gap
		prevHi, prevNid = lo+rlen, nid
		if pcOff < (prevHi << pcShift) {
			if pcOff >= (lo<<pcShift) && nid >= 0 && uint64(nid) < numNodes {
				matched = nid
			}
			break
		}
	}
	count := 0
	curFile, curHasFile, curLine := leafFile, hasFile, leafLine
	for cur := matched; cur >= 0 && uint64(cur) < numNodes && count < ehMaxInlineDepth-1; {
		nd := (*ehPCLNInlNode)(unsafe.Add(nodesPtr, uintptr(cur)*unsafe.Sizeof(ehPCLNInlNode{})))
		fIdx := ^uint32(0)
		if curHasFile {
			fIdx = curFile
		}
		out[count] = ehPCLNFrameRef{
			isV2: true, isInl: true, payload: payloadBase,
			inlBase: inlBase, numInl: numInl, inlNameIdx: nd.nameIdx,
			filesBase: filesBase, numFiles: numFiles, fileIdx: fIdx,
			line: curLine, entry: fnAddr,
		}
		count++
		curFile, curHasFile, curLine = nd.callFileIdx, true, int(nd.cLine)
		if nd.parent >= cur {
			break
		}
		cur = nd.parent
	}
	fIdx := ^uint32(0)
	if curHasFile {
		fIdx = curFile
	}
	out[count] = ehPCLNFrameRef{
		isV2: true, payload: payloadBase,
		filesBase: filesBase, numFiles: numFiles, fileIdx: fIdx,
		line: curLine, entry: fnAddr,
	}
	if heapNodes != nil {
		osFreePages(heapNodes, allocSz)
	}
	return count + 1
}
