//go:build llgo && !freestanding && !wasm

package runtime

import "unsafe"

// Strict untrusted-input bounds validator for external <executable>.pclntab
// compact string pools and canonical compact v4 function payloads.

func extSkipDictStrChecked(p, end uintptr) (uintptr, bool) {
	n, next, ok := extReadULEB128Checked(p, end)
	if !ok || n > uint64(end-next) {
		return 0, false
	}
	for i := uintptr(0); i < uintptr(n); i++ {
		if *(*byte)(unsafe.Pointer(next + i)) == 0xff {
			if i+1 >= uintptr(n) {
				return 0, false
			}
			i++
		}
	}
	return next + uintptr(n), true
}

func extValidateCompactPool(regionBase, regionEnd, poolAddr uintptr) (uint64, bool) {
	if poolAddr < regionBase || regionEnd-poolAddr < 6 {
		return 0, false
	}
	rootRel := pclnReadI32LE(poolAddr)
	if rootRel != 0 {
		rootPos := int64(poolAddr) + int64(rootRel)
		if rootPos < int64(regionBase) || rootPos >= int64(regionEnd) {
			return 0, false
		}
		foundZero := false
		for rp := uintptr(rootPos); rp < regionEnd; rp++ {
			if *(*byte)(unsafe.Pointer(rp)) == 0 {
				foundZero = true
				break
			}
		}
		if !foundZero {
			return 0, false
		}
	}
	flags := *(*byte)(unsafe.Pointer(poolAddr + 4))
	if flags&pclnPoolFlagV4 == 0 || flags&^(pclnPoolFlagWide|pclnPoolFlagV4) != 0 {
		return 0, false
	}
	count, p, ok := extReadULEB128Checked(poolAddr+5, regionEnd)
	if !ok || count == 0 {
		return 0, false
	}
	numBlocks := (count + pclnPoolBlockSz - 1) / pclnPoolBlockSz
	offSz := uint64(2)
	if flags&pclnPoolFlagWide != 0 {
		offSz = 4
	}
	tableBytes := uint64(0)
	if numBlocks > 1 {
		if numBlocks-1 > uint64(regionEnd-p)/offSz {
			return 0, false
		}
		tableBytes = (numBlocks - 1) * offSz
	}
	blocksBase := p + uintptr(tableBytes)
	var decBuf [pclnStrBufCap]byte
	for blk := uint64(0); blk < numBlocks; blk++ {
		var blkOff uint64
		if blk > 0 {
			to := p + uintptr((blk-1)*offSz)
			if offSz == 4 {
				blkOff = uint64(uint32(pclnReadI32LE(to)))
			} else {
				blkOff = uint64(pclnReadU16LE(to))
			}
		}
		if blkOff > uint64(regionEnd-blocksBase) {
			return 0, false
		}
		cur := blocksBase + uintptr(blkOff)
		limit := uint64(pclnPoolBlockSz)
		if rem := count - blk*pclnPoolBlockSz; rem < limit {
			limit = rem
		}
		curLen := 0
		for k := uint64(0); k < limit; k++ {
			lcp := 0
			if k > 0 {
				if cur >= regionEnd {
					return 0, false
				}
				lcp = int(*(*byte)(unsafe.Pointer(cur)))
				cur++
				if lcp > curLen {
					return 0, false
				}
			}
			encLen, next, ok := extReadULEB128Checked(cur, regionEnd)
			if !ok || encLen > uint64(regionEnd-next) {
				return 0, false
			}
			for i := uintptr(0); i < uintptr(encLen); i++ {
				if *(*byte)(unsafe.Pointer(next + i)) == 0xff {
					if i+1 >= uintptr(encLen) {
						return 0, false
					}
					i++
				}
			}
			curLen = pclnDecodeDict(&decBuf, lcp, next, int(encLen))
			cur = next + uintptr(encLen)
		}
	}
	return count, true
}

func extValidateCompactPayload(regionBase, regionEnd, payBase, payLen uintptr, flags uint32, cachedPoolAddr *uintptr, cachedPoolCount *uint64) bool {
	if flags&(pclnFlagCompact|pclnFlagCompactV4) != (pclnFlagCompact|pclnFlagCompactV4) || payLen == 0 || payBase < regionBase || payLen > regionEnd-payBase {
		return false
	}
	end := payBase + payLen
	p := payBase
	hdr := *(*byte)(unsafe.Pointer(p))
	p++
	hasPool := hdr&pclnHdrHasPool != 0
	var poolCount uint64
	if hasPool {
		if end-p < 4 {
			return false
		}
		rel := pclnReadI32LE(p)
		if rel == 0 {
			return false
		}
		poolPos := int64(p) + int64(rel)
		if poolPos < int64(regionBase) || poolPos >= int64(regionEnd) {
			return false
		}
		poolAddr := uintptr(poolPos)
		if *cachedPoolAddr == poolAddr && *cachedPoolCount > 0 {
			poolCount = *cachedPoolCount
		} else {
			cnt, ok := extValidateCompactPool(regionBase, regionEnd, poolAddr)
			if !ok {
				return false
			}
			*cachedPoolAddr = poolAddr
			*cachedPoolCount = cnt
			poolCount = cnt
		}
		p += 4
	}
	var ok bool
	if hdr&pclnHdrNamePfx != 0 {
		var idx uint64
		if idx, p, ok = extReadULEB128Checked(p, end); !ok || !hasPool || idx >= poolCount {
			return false
		}
		if hdr&pclnHdrNameShared == 0 {
			if p, ok = extSkipDictStrChecked(p, end); !ok {
				return false
			}
		}
	} else {
		if p, ok = extSkipDictStrChecked(p, end); !ok {
			return false
		}
	}

	numFiles := uint64((hdr >> pclnHdrFileShift) & 3)
	if numFiles == 3 {
		if numFiles, p, ok = extReadULEB128Checked(p, end); !ok {
			return false
		}
	}
	if numFiles > uint64(end-p) {
		return false
	}
	for i := uint64(0); i < numFiles; i++ {
		var idx uint64
		if idx, p, ok = extReadULEB128Checked(p, end); !ok || !hasPool || idx >= poolCount {
			return false
		}
	}

	var numInl uint64
	hasInl := hdr&pclnHdrHasInl != 0
	if hasInl {
		var inlHdr uint64
		if inlHdr, p, ok = extReadULEB128Checked(p, end); !ok {
			return false
		}
		numInl = inlHdr >> 1
		inlAllPool := (inlHdr & 1) == 0
		if numInl > uint64(end-p) {
			return false
		}
		if inlAllPool {
			for i := uint64(0); i < numInl; i++ {
				var idx uint64
				if idx, p, ok = extReadULEB128Checked(p, end); !ok || !hasPool || idx >= poolCount {
					return false
				}
			}
		} else {
			for i := uint64(0); i < numInl; i++ {
				var tag uint64
				if tag, p, ok = extReadULEB128Checked(p, end); !ok {
					return false
				}
				if tag&1 == 0 {
					if !hasPool || (tag>>1) >= poolCount {
						return false
					}
					continue
				}
				if pfxPlus1 := tag >> 1; pfxPlus1 > 0 && (!hasPool || pfxPlus1-1 >= poolCount) {
					return false
				}
				if p, ok = extSkipDictStrChecked(p, end); !ok {
					return false
				}
			}
		}
	}

	if hdr&(pclnHdrHasLines|pclnHdrHasInl) == 0 {
		return p == end
	}
	br := pclnBitReader{p: p, end: end}
	if hdr&pclnHdrHasLines != 0 {
		if hdr&pclnHdrSingleLine != 0 {
			_ = br.readQuant(pclnHuffQWideCnt, pclnHuffQWideSym)
			if br.err {
				return false
			}
		} else {
			if br.readBit() == 1 {
				_ = br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym)
			}
			_ = br.readQuant(pclnHuffQWideCnt, pclnHuffQWideSym)
			for !br.err {
				op := br.readHuff(pclnHuffLineCnt, pclnHuffLineSym)
				if br.err {
					return false
				}
				if op == pclnLineEnd {
					break
				}
				if op == pclnLineSwapAlt {
					continue
				}
				if op >= pclnLineSetFile0 && op <= pclnLineSetFileN {
					var f uint64
					if op < pclnLineSetFileN {
						f = uint64(op - pclnLineSetFile0)
					} else {
						f = 7 + br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym)
					}
					if numFiles > 0 && f >= numFiles {
						return false
					}
					continue
				}
				if op >= pclnLineStepDirectMax {
					_ = br.readBucket10(op - pclnLineStepDirectMax)
				}
				_ = br.readLineDelta()
			}
			if br.err {
				return false
			}
		}
	}
	if hasInl {
		numNodes := br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym)
		if br.err || numNodes > uint64(end-p)*8 {
			return false
		}
		var stackPar [pclnInlStackCap]int32
		parPtr := unsafe.Pointer(&stackPar[0])
		var heapPar unsafe.Pointer
		var allocSz uintptr
		if numNodes > pclnInlStackCap {
			allocSz = pclnPageAlign(uintptr(numNodes) * 4)
			heapPar = osAllocPages(allocSz)
			if heapPar == nil {
				return false
			}
			parPtr = heapPar
		}
		valid := true
		nextName := uint64(0)
		for i := uint64(0); i < numNodes && valid; i++ {
			tag := br.readHuff(pclnHuffNodeCnt, pclnHuffNodeSym)
			pm, sameFile, isNext := tag>>2, (tag>>1)&1, tag&1
			par := int32(-1)
			if pm == 1 {
				if i == 0 {
					valid = false
					break
				}
				par = int32(i) - 1
			} else if pm == 2 {
				d := br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym)
				if d >= i {
					valid = false
					break
				}
				par = int32(i-1) - int32(d)
			}
			if sameFile == 0 {
				if cf := br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym); numFiles > 0 && cf >= numFiles {
					valid = false
					break
				}
			}
			var nIdx uint64
			if isNext != 0 {
				nIdx = nextName
				nextName++
			} else {
				nIdx = br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym)
			}
			if numInl > 0 && nIdx >= numInl {
				valid = false
				break
			}
			_ = br.readLineDelta()
			*(*int32)(unsafe.Add(parPtr, uintptr(i)*4)) = par
			if br.err {
				valid = false
			}
		}
		if valid {
			numRanges := br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym)
			if br.err || numRanges > uint64(end-p)*8 {
				valid = false
			}
			prevNid, prev2Nid := int32(-1), int32(-1)
			for i := uint64(0); i < numRanges && valid; i++ {
				op := br.readHuff(pclnHuffRngCnt, pclnHuffRngSym)
				nm, hasGap := op>>1, op&1
				if hasGap != 0 {
					if gs := br.readHuff(pclnHuffGapCnt, pclnHuffGapSym); gs >= pclnGapDirectMax {
						_ = br.readBucket10(gs - pclnGapDirectMax)
					}
				}
				if rs := br.readHuff(pclnHuffRlenCnt, pclnHuffRlenSym); rs >= pclnRlenDirectMax {
					_ = br.readBucket10(rs - pclnRlenDirectMax)
				}
				var nid int32
				switch nm {
				case 0:
					nid = prevNid
				case 1:
					nid = prevNid + 1
				case 2:
					if prevNid < 0 || uint64(prevNid) >= numNodes {
						valid = false
					} else {
						nid = *(*int32)(unsafe.Add(parPtr, uintptr(prevNid)*4))
					}
				case 3:
					nid = prev2Nid
				default:
					nid = int32(br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym))
				}
				if br.err || nid < 0 || uint64(nid) >= numNodes {
					valid = false
				}
				if nid != prevNid {
					prev2Nid = prevNid
				}
				prevNid = nid
			}
		}
		if heapPar != nil {
			osFreePages(heapPar, allocSz)
		}
		if !valid {
			return false
		}
	}
	return !br.err && br.p == end
}
