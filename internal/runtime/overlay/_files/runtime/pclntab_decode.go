//go:build llgo && !wasm && (!freestanding || ((darwin || linux || windows) && !embedded))

package runtime

import "unsafe"

// Single canonical zero-allocation, non-unwinding compact .llgo_pcln v4
// decoder shared by runtime.Callers/FuncForPC/CallersFrames (full runtime)
// and fatal panic traceback printing (full and freestanding native builds).
// Every buffer/table access uses unchecked pointer arithmetic so the entire
// decoder is provably NoUnwind (zero implicit bounds-check panics).

type pclnInlNode struct {
	idx, parent                 int32
	nameIdx, callFileIdx, cLine uint32
}

type pclnFrameRef struct {
	isInl      bool
	inlAllPool bool
	payBase    uintptr
	poolAddr   uintptr
	filesBase  uintptr
	numFiles   uint64
	fileIdx    uint32
	inlsBase   uintptr
	numInl     uint64
	inlNameIdx uint32
	line       int
	entry      uintptr
}

//go:nosplit
//go:nowritebarrierrec
func pclnStrByte(s string, i int) byte {
	return *(*byte)(unsafe.Add(unsafe.Pointer(unsafe.StringData(s)), uintptr(i)))
}

//go:nosplit
//go:nowritebarrierrec
func pclnBufGet(dst *[pclnStrBufCap]byte, i int) byte {
	return *(*byte)(unsafe.Add(unsafe.Pointer(dst), uintptr(i)))
}

//go:nosplit
//go:nowritebarrierrec
func pclnBufSet(dst *[pclnStrBufCap]byte, i int, b byte) {
	*(*byte)(unsafe.Add(unsafe.Pointer(dst), uintptr(i))) = b
}

//go:nosplit
//go:nowritebarrierrec
func pclnReadI32LE(p uintptr) int32 {
	q := unsafe.Pointer(p)
	return int32(uint32(*(*byte)(q)) |
		uint32(*(*byte)(unsafe.Add(q, 1)))<<8 |
		uint32(*(*byte)(unsafe.Add(q, 2)))<<16 |
		uint32(*(*byte)(unsafe.Add(q, 3)))<<24)
}

//go:nosplit
//go:nowritebarrierrec
func pclnReadU16LE(p uintptr) uint16 {
	q := unsafe.Pointer(p)
	return uint16(*(*byte)(q)) | uint16(*(*byte)(unsafe.Add(q, 1)))<<8
}

//go:nosplit
//go:nowritebarrierrec
func pclnReadULEB128(p uintptr) (uint64, uintptr) {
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
func pclnSkipULEB128(p uintptr, count uint64) uintptr {
	for ; count > 0; count-- {
		_, p = pclnReadULEB128(p)
	}
	return p
}

//go:nosplit
//go:nowritebarrierrec
func pclnSkipDictStr(p uintptr) uintptr {
	n, next := pclnReadULEB128(p)
	return next + uintptr(n)
}

//go:nosplit
//go:nowritebarrierrec
func pclnDictOff(idx int) int {
	return int(pclnStrByte(pclnDictOffLE, idx*2)) | int(pclnStrByte(pclnDictOffLE, idx*2+1))<<8
}

//go:nosplit
//go:nowritebarrierrec
func pclnDecodeDict(dst *[pclnStrBufCap]byte, pos int, src uintptr, n int) int {
	for i := 0; i < n && pos < pclnStrBufCap; i++ {
		b := *(*byte)(unsafe.Pointer(src + uintptr(i)))
		if b < 0x80 {
			pclnBufSet(dst, pos, b)
			pos++
		} else if b == 0xff {
			if i+1 < n {
				i++
				pclnBufSet(dst, pos, *(*byte)(unsafe.Pointer(src + uintptr(i))))
				pos++
			}
		} else {
			idx := int(b - 0x80)
			s0, s1 := pclnDictOff(idx), pclnDictOff(idx+1)
			for j := s0; j < s1 && pos < pclnStrBufCap; j++ {
				pclnBufSet(dst, pos, pclnStrByte(pclnDictData, j))
				pos++
			}
		}
	}
	return pos
}

//go:nosplit
//go:nowritebarrierrec
func pclnPoolGet(dst *[pclnStrBufCap]byte, poolAddr uintptr, idx uint64) int {
	if poolAddr == 0 {
		return 0
	}
	rootRel := pclnReadI32LE(poolAddr)
	flags := *(*byte)(unsafe.Pointer(poolAddr + 4))
	count, p := pclnReadULEB128(poolAddr + 5)
	if idx >= count {
		return 0
	}
	numBlocks := (count + pclnPoolBlockSz - 1) / pclnPoolBlockSz
	offSz := uintptr(2)
	if flags&pclnPoolFlagWide != 0 {
		offSz = 4
	}
	blocksBase := p
	if numBlocks > 1 {
		blocksBase += uintptr(numBlocks-1) * offSz
	}
	blk := idx / pclnPoolBlockSz
	step := idx % pclnPoolBlockSz
	var blkOff uintptr
	if blk > 0 {
		to := p + uintptr(blk-1)*offSz
		if offSz == 4 {
			blkOff = uintptr(uint32(pclnReadI32LE(to)))
		} else {
			blkOff = uintptr(pclnReadU16LE(to))
		}
	}
	cur := blocksBase + blkOff
	pos := 0
	for k := uint64(0); k <= step; k++ {
		lcp := 0
		if k > 0 {
			lcp = int(*(*byte)(unsafe.Pointer(cur)))
			cur++
			if lcp > pos {
				lcp = pos
			}
		}
		encLen, next := pclnReadULEB128(cur)
		pos = pclnDecodeDict(dst, lcp, next, int(encLen))
		cur = next + uintptr(encLen)
	}
	if pos > 0 && pclnBufGet(dst, 0) == 0x01 && rootRel != 0 {
		rootAddr := uintptr(int64(poolAddr) + int64(rootRel))
		rLen := 0
		for rLen < pclnStrBufCap && *(*byte)(unsafe.Pointer(rootAddr + uintptr(rLen))) != 0 {
			rLen++
		}
		if rLen > 0 {
			sepLen := 1
			if rLen == 1 && *(*byte)(unsafe.Pointer(rootAddr)) == '/' {
				sepLen = 0
			}
			pfxLen := rLen + sepLen
			if pfxLen >= pclnStrBufCap {
				for i := 0; i < pclnStrBufCap; i++ {
					pclnBufSet(dst, i, *(*byte)(unsafe.Pointer(rootAddr + uintptr(i))))
				}
				return pclnStrBufCap
			}
			tailLen := pos - 1
			if pfxLen+tailLen > pclnStrBufCap {
				tailLen = pclnStrBufCap - pfxLen
			}
			for k := tailLen - 1; k >= 0; k-- {
				pclnBufSet(dst, pfxLen+k, pclnBufGet(dst, 1+k))
			}
			for i := 0; i < rLen; i++ {
				pclnBufSet(dst, i, *(*byte)(unsafe.Pointer(rootAddr + uintptr(i))))
			}
			if sepLen == 1 {
				pclnBufSet(dst, rLen, '/')
			}
			return pfxLen + tailLen
		}
	}
	return pos
}

//go:nosplit
//go:nowritebarrierrec
func pclnPayloadPoolAddr(payBase uintptr) (hdr byte, poolAddr uintptr, afterHdr uintptr) {
	hdr = *(*byte)(unsafe.Pointer(payBase))
	afterHdr = payBase + 1
	if hdr&pclnHdrHasPool != 0 {
		rel := pclnReadI32LE(afterHdr)
		if rel != 0 {
			poolAddr = uintptr(int64(afterHdr) + int64(rel))
		}
		afterHdr += 4
	}
	return hdr, poolAddr, afterHdr
}

//go:nosplit
//go:nowritebarrierrec
func pclnFormatFuncName(dst *[pclnStrBufCap]byte, payBase uintptr) int {
	if payBase == 0 {
		return 0
	}
	hdr, poolAddr, p := pclnPayloadPoolAddr(payBase)
	if hdr&pclnHdrNamePfx == 0 {
		n, next := pclnReadULEB128(p)
		return pclnDecodeDict(dst, 0, next, int(n))
	}
	pIdx, p := pclnReadULEB128(p)
	pos := pclnPoolGet(dst, poolAddr, pIdx)
	if hdr&pclnHdrNameShared != 0 {
		return pos
	}
	rLen, next := pclnReadULEB128(p)
	if rLen == 0 {
		return pos
	}
	if pos > 0 && pos < pclnStrBufCap {
		pclnBufSet(dst, pos, '.')
		pos++
	}
	return pclnDecodeDict(dst, pos, next, int(rLen))
}

//go:nosplit
//go:nowritebarrierrec
func pclnFilePoolIdxAt(filesBase uintptr, numFiles uint64, idx uint32) (uint64, bool) {
	if uint64(idx) >= numFiles {
		return 0, false
	}
	p := pclnSkipULEB128(filesBase, uint64(idx))
	pIdx, _ := pclnReadULEB128(p)
	return pIdx, true
}

//go:nosplit
//go:nowritebarrierrec
func pclnInlEntryAt(inlsBase uintptr, numInl uint64, allPool bool, idx uint32) (entryAddr uintptr, tag uint64, restPtr uintptr, ok bool) {
	if uint64(idx) >= numInl {
		return 0, 0, 0, false
	}
	if allPool {
		p := pclnSkipULEB128(inlsBase, uint64(idx))
		pIdx, _ := pclnReadULEB128(p)
		return p, pIdx << 1, 0, true
	}
	p := inlsBase
	for i := uint32(0); i < idx; i++ {
		t, next := pclnReadULEB128(p)
		if t&1 != 0 {
			next = pclnSkipDictStr(next)
		}
		p = next
	}
	t, next := pclnReadULEB128(p)
	return p, t, next, true
}

//go:nosplit
//go:nowritebarrierrec
func pclnFormatInlEntry(dst *[pclnStrBufCap]byte, poolAddr uintptr, tag uint64, restPtr uintptr) int {
	if tag&1 == 0 {
		return pclnPoolGet(dst, poolAddr, tag>>1)
	}
	pfxPlus1 := tag >> 1
	rLen, src := pclnReadULEB128(restPtr)
	if pfxPlus1 == 0 {
		return pclnDecodeDict(dst, 0, src, int(rLen))
	}
	pos := pclnPoolGet(dst, poolAddr, pfxPlus1-1)
	if rLen == 0 {
		return pos
	}
	if pos > 0 && pos < pclnStrBufCap {
		pclnBufSet(dst, pos, '.')
		pos++
	}
	return pclnDecodeDict(dst, pos, src, int(rLen))
}

//go:nosplit
//go:nowritebarrierrec
func pclnFormatFrameName(dst *[pclnStrBufCap]byte, ref *pclnFrameRef) int {
	if !ref.isInl {
		return pclnFormatFuncName(dst, ref.payBase)
	}
	_, tag, restPtr, ok := pclnInlEntryAt(ref.inlsBase, ref.numInl, ref.inlAllPool, ref.inlNameIdx)
	if !ok {
		return 0
	}
	return pclnFormatInlEntry(dst, ref.poolAddr, tag, restPtr)
}

//go:nosplit
//go:nowritebarrierrec
func pclnFormatFrameFile(dst *[pclnStrBufCap]byte, ref *pclnFrameRef) int {
	if ref.fileIdx == ^uint32(0) {
		return 0
	}
	pIdx, ok := pclnFilePoolIdxAt(ref.filesBase, ref.numFiles, ref.fileIdx)
	if !ok {
		return 0
	}
	return pclnPoolGet(dst, ref.poolAddr, pIdx)
}

type pclnBitReader struct {
	p     uintptr
	end   uintptr // 0 = unchecked trusted embedded memory; >0 = bounds-checked external
	cur   byte
	avail uint8
	err   bool
}

//go:nosplit
//go:nowritebarrierrec
func (br *pclnBitReader) readBit() uint64 {
	if br.avail == 0 {
		if br.end != 0 && br.p >= br.end {
			br.err = true
			return 0
		}
		br.cur = *(*byte)(unsafe.Pointer(br.p))
		br.p++
		br.avail = 8
	}
	b := uint64(br.cur & 1)
	br.cur >>= 1
	br.avail--
	return b
}

//go:nosplit
//go:nowritebarrierrec
func (br *pclnBitReader) readBits(n uint8) uint64 {
	var v uint64
	for i := uint8(0); i < n; i++ {
		v |= br.readBit() << i
	}
	return v
}

//go:nosplit
//go:nowritebarrierrec
func (br *pclnBitReader) readHuff(cnt, sym string) int {
	var code, first, idx uint32
	for length := 1; length < len(cnt); length++ {
		code = (code << 1) | uint32(br.readBit())
		if br.err {
			return 0
		}
		c := uint32(pclnStrByte(cnt, length))
		if code < first+c {
			return int(pclnStrByte(sym, int(idx+(code-first))))
		}
		idx += c
		first = (first + c) << 1
	}
	br.err = true
	return 0
}

//go:nosplit
//go:nowritebarrierrec
func (br *pclnBitReader) readEG0() uint64 {
	var b uint8
	for br.readBit() == 0 {
		if br.err || b >= 62 {
			br.err = true
			return 0
		}
		b++
	}
	if br.err {
		return 0
	}
	return ((uint64(1) << b) | br.readBits(b)) - 1
}

//go:nosplit
//go:nowritebarrierrec
func (br *pclnBitReader) readQuant(cnt, sym string) uint64 {
	s := br.readHuff(cnt, sym)
	if br.err {
		return 0
	}
	if s < 8 {
		return uint64(s)
	}
	if s < 15 {
		return uint64(pclnStrByte(pclnQBaseBytes, s)) + br.readBits(pclnStrByte(pclnQBitsBytes, s))
	}
	return 262 + br.readEG0()
}

//go:nosplit
//go:nowritebarrierrec
func (br *pclnBitReader) readBucket10(k int) uint64 {
	if k < pclnBucketEG0Sym {
		return ((uint64(1) << uint(k+1)) - 2) + br.readBits(uint8(k+1))
	}
	return pclnBucketEG0Base + br.readEG0()
}

//go:nosplit
//go:nowritebarrierrec
func (br *pclnBitReader) readLineDelta() int64 {
	s := br.readHuff(pclnHuffDeltaCnt, pclnHuffDeltaSym)
	if br.err {
		return 0
	}
	if s < pclnDeltaPosBase {
		return int64(s) + pclnDeltaExactMin
	}
	if s < pclnDeltaNegBase {
		return (pclnDeltaExactMax + 1) + int64(br.readBucket10(s-pclnDeltaPosBase))
	}
	return (pclnDeltaExactMin - 1) - int64(br.readBucket10(s-pclnDeltaNegBase))
}

//go:nosplit
//go:nowritebarrierrec
func pclnScanLinesBits(br *pclnBitReader, pcOff uint64, pcShift uint, needEnd bool) (initFile uint32, initLine int64, leafFile, leafLine uint32, hasLine bool) {
	var curPC uint64
	if br.readBit() == 1 {
		curPC = br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym) << pcShift
	}
	ln0 := br.readQuant(pclnHuffQWideCnt, pclnHuffQWideSym)
	initFile, initLine = 0, int64(ln0)
	var lastLine [pclnLastLineCacheN]int32
	curFile, curLine, altFile, altLine := initFile, initLine, ^uint32(0), int64(0)
	*(*int32)(unsafe.Pointer(&lastLine)) = int32(curLine)
	done := curPC > pcOff
	if !done {
		hasLine, leafFile, leafLine = true, initFile, uint32(initLine)
	}
	for !done || needEnd {
		op := br.readHuff(pclnHuffLineCnt, pclnHuffLineSym)
		if br.err || op == pclnLineEnd {
			break
		}
		if op == pclnLineSwapAlt {
			if !done {
				if curFile < pclnLastLineCacheN {
					*(*int32)(unsafe.Add(unsafe.Pointer(&lastLine), uintptr(curFile)*4)) = int32(curLine)
				}
				altFile, curFile, altLine, curLine = curFile, altFile, curLine, altLine
			}
			continue
		}
		if op >= pclnLineSetFile0 && op <= pclnLineSetFileN {
			var f uint32
			if op < pclnLineSetFileN {
				f = uint32(op - pclnLineSetFile0)
			} else {
				f = uint32(7 + br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym))
			}
			if !done {
				if curFile < pclnLastLineCacheN {
					*(*int32)(unsafe.Add(unsafe.Pointer(&lastLine), uintptr(curFile)*4)) = int32(curLine)
				}
				altFile, altLine, curFile, curLine = curFile, curLine, f, 0
				if curFile < pclnLastLineCacheN {
					curLine = int64(*(*int32)(unsafe.Add(unsafe.Pointer(&lastLine), uintptr(curFile)*4)))
				}
			}
			continue
		}
		var steps uint64
		if op < pclnLineStepDirectMax {
			steps = uint64(op) + 1
		} else {
			steps = (pclnLineStepDirectMax + 1) + br.readBucket10(op-pclnLineStepDirectMax)
		}
		ld := br.readLineDelta()
		if !done {
			if nextPC := curPC + (steps << pcShift); nextPC > pcOff {
				done = true
			} else {
				curPC, curLine, leafFile, leafLine = nextPC, curLine+ld, curFile, uint32(curLine+ld)
			}
		}
	}
	return initFile, initLine, leafFile, leafLine, hasLine
}

//go:nosplit
//go:nowritebarrierrec
func pclnExpandCore(e pclnRawEntry, queryPC uintptr, needInl bool, nodesBuf *[pclnInlStackCap]pclnInlNode, out *[pclnMaxInlineDepth]pclnFrameRef) int {
	if e.payload == nil || queryPC < e.fnAddr || e.flags&(pclnFlagCompact|pclnFlagCompactV4) != (pclnFlagCompact|pclnFlagCompactV4) {
		return 0
	}
	pcOff := uint64(queryPC - e.fnAddr)
	payBase := uintptr(e.payload)
	hdr, poolAddr, p := pclnPayloadPoolAddr(payBase)
	pcShift := uint(0)
	if e.flags&pclnFlagPCShift2 != 0 {
		pcShift = 2
	}

	if hdr&pclnHdrNamePfx != 0 {
		_, p = pclnReadULEB128(p)
		if hdr&pclnHdrNameShared == 0 {
			p = pclnSkipDictStr(p)
		}
	} else {
		p = pclnSkipDictStr(p)
	}

	numFiles := uint64((hdr >> pclnHdrFileShift) & 3)
	if numFiles == 3 {
		numFiles, p = pclnReadULEB128(p)
	}
	filesBase := p
	p = pclnSkipULEB128(p, numFiles)

	var inlsBase uintptr
	var numInl uint64
	var inlAllPool bool
	hasInl := hdr&pclnHdrHasInl != 0
	if hasInl {
		var inlHdr uint64
		inlHdr, p = pclnReadULEB128(p)
		numInl = inlHdr >> 1
		inlAllPool = (inlHdr & 1) == 0
		inlsBase = p
		if inlAllPool {
			p = pclnSkipULEB128(p, numInl)
		} else {
			for i := uint64(0); i < numInl; i++ {
				tag, next := pclnReadULEB128(p)
				if tag&1 != 0 {
					next = pclnSkipDictStr(next)
				}
				p = next
			}
		}
	}

	var initFile, leafFile uint32
	var initLine int64
	var leafLine int
	hasFile := false
	br := pclnBitReader{p: p}
	if hdr&pclnHdrHasLines != 0 {
		if hdr&pclnHdrSingleLine != 0 {
			ln := br.readQuant(pclnHuffQWideCnt, pclnHuffQWideSym)
			initLine, leafFile, leafLine, hasFile = int64(ln), 0, int(ln), numFiles > 0
		} else {
			var ll uint32
			var ok bool
			initFile, initLine, leafFile, ll, ok = pclnScanLinesBits(&br, pcOff, pcShift, needInl && hasInl)
			if ok {
				leafLine, hasFile = int(ll), numFiles > 0
			}
		}
	}

	if !needInl || !hasInl || nodesBuf == nil {
		fIdx := ^uint32(0)
		if hasFile {
			fIdx = leafFile
		}
		*(*pclnFrameRef)(unsafe.Pointer(out)) = pclnFrameRef{
			payBase: payBase, poolAddr: poolAddr,
			filesBase: filesBase, numFiles: numFiles, fileIdx: fIdx,
			line: leafLine, entry: e.fnAddr,
		}
		return 1
	}

	numNodes := br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym)
	nodesPtr := unsafe.Pointer(nodesBuf)
	var heapNodes unsafe.Pointer
	var allocSz uintptr
	if numNodes > pclnInlStackCap {
		need := uintptr(numNodes) * unsafe.Sizeof(pclnInlNode{})
		allocSz = (need + pclnPageAlign64K - 1) &^ (pclnPageAlign64K - 1)
		heapNodes = osAllocPages(allocSz)
		if heapNodes == nil {
			fIdx := ^uint32(0)
			if hasFile {
				fIdx = leafFile
			}
			*(*pclnFrameRef)(unsafe.Pointer(out)) = pclnFrameRef{
				payBase: payBase, poolAddr: poolAddr,
				filesBase: filesBase, numFiles: numFiles, fileIdx: fIdx,
				line: leafLine, entry: e.fnAddr,
			}
			return 1
		}
		nodesPtr = heapNodes
	}

	curCF, prevCL := initFile, initLine
	nextName := uint32(0)
	for i := uint64(0); i < numNodes; i++ {
		tag := br.readHuff(pclnHuffNodeCnt, pclnHuffNodeSym)
		pm := tag >> 2
		sameFile := (tag >> 1) & 1
		isNext := tag & 1
		par := int32(-1)
		if pm == 1 {
			par = int32(i) - 1
		} else if pm == 2 {
			par = int32(i-1) - int32(br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym))
		}
		if sameFile == 0 {
			curCF = uint32(br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym))
		}
		var nIdx uint32
		if isNext != 0 {
			nIdx = nextName
			nextName++
		} else {
			nIdx = uint32(br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym))
		}
		prevCL += br.readLineDelta()
		*(*pclnInlNode)(unsafe.Add(nodesPtr, uintptr(i)*unsafe.Sizeof(pclnInlNode{}))) = pclnInlNode{
			idx: int32(i), parent: par, nameIdx: nIdx, callFileIdx: curCF, cLine: uint32(prevCL),
		}
	}

	numRanges := br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym)
	var prevHi uint64
	prevNid, prev2Nid, matched := int32(-1), int32(-1), int32(-1)
	for i := uint64(0); i < numRanges; i++ {
		op := br.readHuff(pclnHuffRngCnt, pclnHuffRngSym)
		nm := op >> 1
		hasGap := op & 1
		var gap uint64
		if hasGap != 0 {
			gs := br.readHuff(pclnHuffGapCnt, pclnHuffGapSym)
			if gs < pclnGapDirectMax {
				gap = uint64(gs) + 1
			} else {
				gap = (pclnGapDirectMax + 1) + br.readBucket10(gs-pclnGapDirectMax)
			}
		}
		rs := br.readHuff(pclnHuffRlenCnt, pclnHuffRlenSym)
		var rlen uint64
		if rs < pclnRlenDirectMax {
			rlen = uint64(rs) + 1
		} else {
			rlen = (pclnRlenDirectMax + 1) + br.readBucket10(rs-pclnRlenDirectMax)
		}
		var nid int32
		switch nm {
		case 0:
			nid = prevNid
		case 1:
			nid = prevNid + 1
		case 2:
			if prevNid >= 0 && uint64(prevNid) < numNodes {
				nid = (*pclnInlNode)(unsafe.Add(nodesPtr, uintptr(prevNid)*unsafe.Sizeof(pclnInlNode{}))).parent
			} else {
				nid = -1
			}
		case 3:
			nid = prev2Nid
		default:
			nid = int32(br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym))
		}
		lo := prevHi + gap
		if nid != prevNid {
			prev2Nid = prevNid
		}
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
	for cur := matched; cur >= 0 && uint64(cur) < numNodes && count < pclnMaxInlineDepth-1; {
		nd := (*pclnInlNode)(unsafe.Add(nodesPtr, uintptr(cur)*unsafe.Sizeof(pclnInlNode{})))
		fIdx := ^uint32(0)
		if curHasFile {
			fIdx = curFile
		}
		*(*pclnFrameRef)(unsafe.Add(unsafe.Pointer(out), uintptr(count)*unsafe.Sizeof(pclnFrameRef{}))) = pclnFrameRef{
			isInl: true, inlAllPool: inlAllPool, payBase: payBase, poolAddr: poolAddr,
			inlsBase: inlsBase, numInl: numInl, inlNameIdx: nd.nameIdx,
			filesBase: filesBase, numFiles: numFiles, fileIdx: fIdx,
			line: curLine, entry: e.fnAddr,
		}
		count++
		curFile, curHasFile, curLine = nd.callFileIdx, numFiles > 0, int(nd.cLine)
		if nd.parent >= cur {
			break
		}
		cur = nd.parent
	}
	fIdx := ^uint32(0)
	if curHasFile {
		fIdx = curFile
	}
	*(*pclnFrameRef)(unsafe.Add(unsafe.Pointer(out), uintptr(count)*unsafe.Sizeof(pclnFrameRef{}))) = pclnFrameRef{
		payBase: payBase, poolAddr: poolAddr,
		filesBase: filesBase, numFiles: numFiles, fileIdx: fIdx,
		line: curLine, entry: e.fnAddr,
	}
	if heapNodes != nil {
		osFreePages(heapNodes, allocSz)
	}
	return count + 1
}
