package objpcln

import (
	"encoding/binary"
	"errors"
)

func readCStringBytes(buf []byte) (string, bool) {
	for i, b := range buf {
		if b == 0 {
			return string(buf[:i]), true
		}
	}
	return "", false
}

// resolveCompactPoolEntry decodes entry idx from the front-coded + dict-coded
// compactPool at poolAddr using readAtVM.
func resolveCompactPoolEntry(poolAddr uint64, idx uint64, readAtVM func(uint64) ([]byte, bool)) (string, error) {
	buf, ok := readAtVM(poolAddr)
	if !ok || len(buf) < 6 {
		return "", errors.New("objpcln: compact pool out of bounds")
	}
	le := binary.LittleEndian
	rootRel := int32(le.Uint32(buf[0:4]))
	flags := buf[4]
	if flags&compactPoolFlagV4 == 0 || flags&^(compactPoolFlagWide|compactPoolFlagV4) != 0 {
		return "", errors.New("objpcln: compact v4 pool has invalid flags")
	}
	count, n := binary.Uvarint(buf[5:])
	if n <= 0 || idx >= count {
		return "", errors.New("objpcln: compact pool index out of range")
	}
	p := 5 + n
	numBlocks := (count + compactPoolBlockSz - 1) / compactPoolBlockSz
	offSz := uint64(2)
	if flags&compactPoolFlagWide != 0 {
		offSz = 4
	}
	tableBytes := uint64(0)
	if numBlocks > 1 {
		tableBytes = (numBlocks - 1) * offSz
	}
	if tableBytes > uint64(len(buf)-p) {
		return "", errors.New("objpcln: compact pool block table truncated")
	}
	blocksBase := p + int(tableBytes)
	blk := idx / compactPoolBlockSz
	step := idx % compactPoolBlockSz
	var blkOff uint64
	if blk > 0 {
		to := p + int((blk-1)*offSz)
		if offSz == 4 {
			blkOff = uint64(le.Uint32(buf[to : to+4]))
		} else {
			blkOff = uint64(le.Uint16(buf[to : to+2]))
		}
	}
	if blkOff > uint64(len(buf)-blocksBase) {
		return "", errors.New("objpcln: compact pool block offset out of bounds")
	}
	cur := blocksBase + int(blkOff)
	var out []byte
	for k := uint64(0); k <= step; k++ {
		lcp := 0
		if k > 0 {
			if cur >= len(buf) {
				return "", errors.New("objpcln: truncated pool lcp")
			}
			lcp = int(buf[cur])
			cur++
			if lcp > len(out) {
				return "", errors.New("objpcln: invalid pool lcp")
			}
		}
		encLen, un := binary.Uvarint(buf[cur:])
		if un <= 0 || encLen > uint64(len(buf)-(cur+un)) {
			return "", errors.New("objpcln: truncated pool entry")
		}
		cur += un
		dec, dok := decodeCompactDict(out[:lcp], buf[cur:cur+int(encLen)])
		if !dok {
			return "", errors.New("objpcln: invalid dict escape in pool")
		}
		out = dec
		cur += int(encLen)
	}
	if len(out) > 0 && out[0] == 0x01 && rootRel != 0 {
		rootAddr := uint64(int64(poolAddr) + int64(rootRel))
		rbuf, rok := readAtVM(rootAddr)
		if !rok {
			return "", errors.New("objpcln: compact pool root out of bounds")
		}
		root, cok := readCStringBytes(rbuf)
		if !cok {
			return "", errors.New("objpcln: unterminated pool root string")
		}
		if root == "/" {
			return "/" + string(out[1:]), nil
		}
		return root + "/" + string(out[1:]), nil
	}
	return string(out), nil
}

// DecodeCompactPoolStrings decodes all string entries stored in a canonical
// compactPool byte slice (e.g. the prefix of __llgo_pcln_data in a relocatable
// object), optionally resolving root-prefixed entries against rootCString.
func DecodeCompactPoolStrings(poolBytes, rootCString []byte) ([]string, error) {
	if len(poolBytes) < 6 {
		return nil, errors.New("objpcln: compact pool truncated")
	}
	count, n := binary.Uvarint(poolBytes[5:])
	if n <= 0 {
		return nil, errors.New("objpcln: invalid compact pool count")
	}
	const (
		poolVA uint64 = 0x1000
		rootVA uint64 = 0x2000
	)
	buf := append([]byte(nil), poolBytes...)
	if len(rootCString) > 0 {
		binary.LittleEndian.PutUint32(buf[0:4], uint32(int32(rootVA-poolVA)))
	} else {
		binary.LittleEndian.PutUint32(buf[0:4], 0)
	}
	readAt := func(va uint64) ([]byte, bool) {
		switch va {
		case poolVA:
			return buf, true
		case rootVA:
			return rootCString, len(rootCString) > 0
		default:
			return nil, false
		}
	}
	isV4 := poolBytes[4]&compactPoolFlagV4 != 0
	out := make([]string, count)
	for i := range count {
		var s string
		var err error
		if isV4 {
			s, err = resolveCompactPoolEntry(poolVA, i, readAt)
		} else {
			s, err = resolveCompactPoolEntryV3(poolVA, i, readAt)
		}
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}

// DecodeCompactPayload decodes a canonical compact PCLN payload (v4 when
// FlagCompactV4 is set, or legacy v3 otherwise) at virtual address payAddr
// using readAtVM to resolve the CGU/container compactPool.
func DecodeCompactPayload(payAddr uint64, raw []byte, flags uint32, readAtVM func(uint64) ([]byte, bool)) (*DecodedPayload, error) {
	if flags&FlagCompactV4 == 0 {
		return decodeCompactPayloadV3(payAddr, raw, flags, readAtVM)
	}
	if len(raw) == 0 {
		return nil, errors.New("objpcln: empty compact payload")
	}
	le := binary.LittleEndian
	p := 0
	readU := func() (uint64, error) {
		v, n := binary.Uvarint(raw[p:])
		if n <= 0 {
			return 0, errors.New("objpcln: invalid compact ULEB128")
		}
		p += n
		return v, nil
	}
	readDictStr := func() (string, error) {
		n, err := readU()
		if err != nil {
			return "", err
		}
		if n > uint64(len(raw)-p) {
			return "", errors.New("objpcln: compact string exceeds bounds")
		}
		dec, ok := decodeCompactDict(nil, raw[p:p+int(n)])
		if !ok {
			return "", errors.New("objpcln: invalid dict escape in payload")
		}
		p += int(n)
		return string(dec), nil
	}

	hdr := raw[p]
	p++
	var poolAddr uint64
	hasPool := hdr&compactHdrHasPool != 0
	if hasPool {
		if p+4 > len(raw) {
			return nil, errors.New("objpcln: truncated compact poolRel")
		}
		rel := int32(le.Uint32(raw[p : p+4]))
		if rel == 0 {
			return nil, errors.New("objpcln: zero compact poolRel")
		}
		poolAddr = uint64(int64(payAddr+uint64(p)) + int64(rel))
		p += 4
	}
	poolGet := func(idx uint64) (string, error) {
		if !hasPool {
			return "", errors.New("objpcln: pool lookup without poolRel")
		}
		return resolveCompactPoolEntry(poolAddr, idx, readAtVM)
	}

	var goName string
	var err error
	if hdr&compactHdrNamePfx != 0 {
		pIdx, perr := readU()
		if perr != nil {
			return nil, perr
		}
		pfx, rerr := poolGet(pIdx)
		if rerr != nil {
			return nil, rerr
		}
		if hdr&compactHdrNameShared != 0 {
			goName = pfx
		} else {
			rest, derr := readDictStr()
			if derr != nil {
				return nil, derr
			}
			if rest == "" {
				goName = pfx
			} else if pfx != "" {
				goName = pfx + "." + rest
			} else {
				goName = rest
			}
		}
	} else {
		goName, err = readDictStr()
		if err != nil {
			return nil, err
		}
	}

	numFiles := uint64((hdr >> compactHdrFileShift) & 3)
	if numFiles == 3 {
		numFiles, err = readU()
		if err != nil {
			return nil, err
		}
	}
	if numFiles > uint64(len(raw)-p) {
		return nil, errors.New("objpcln: compact file count exceeds bounds")
	}
	files := make([]string, int(numFiles))
	for i := range files {
		idx, uerr := readU()
		if uerr != nil {
			return nil, uerr
		}
		files[i], err = poolGet(idx)
		if err != nil {
			return nil, err
		}
	}

	var inlNames []string
	if hdr&compactHdrHasInl != 0 {
		inlHdr, uerr := readU()
		if uerr != nil {
			return nil, uerr
		}
		numInl := inlHdr >> 1
		allPool := (inlHdr & 1) == 0
		if numInl > uint64(len(raw)-p) {
			return nil, errors.New("objpcln: compact inline name count exceeds bounds")
		}
		inlNames = make([]string, int(numInl))
		if allPool {
			for i := range inlNames {
				idx, ierr := readU()
				if ierr != nil {
					return nil, ierr
				}
				inlNames[i], err = poolGet(idx)
				if err != nil {
					return nil, err
				}
			}
		} else {
			for i := range inlNames {
				tag, terr := readU()
				if terr != nil {
					return nil, terr
				}
				if tag&1 == 0 {
					inlNames[i], err = poolGet(tag >> 1)
					if err != nil {
						return nil, err
					}
					continue
				}
				pfxPlus1 := tag >> 1
				rest, derr := readDictStr()
				if derr != nil {
					return nil, derr
				}
				if pfxPlus1 == 0 {
					inlNames[i] = rest
				} else {
					pfx, perr := poolGet(pfxPlus1 - 1)
					if perr != nil {
						return nil, perr
					}
					if pfx != "" && rest != "" {
						inlNames[i] = pfx + "." + rest
					} else {
						inlNames[i] = pfx + rest
					}
				}
			}
		}
	}

	pcShift := uint(0)
	if flags&FlagPCShift2 != 0 {
		pcShift = 2
	}

	var lines []LineEntry
	var inlRanges []InlinedSite
	if hdr&(compactHdrHasLines|compactHdrHasInl) != 0 {
		br := compactBitReader{raw: raw[p:]}
		var initFile uint32
		var initLine int64
		if hdr&compactHdrHasLines != 0 {
			if hdr&compactHdrSingleLine != 0 {
				ln := br.readQuant(pclnHuffQWideCnt, pclnHuffQWideSym)
				if br.err {
					return nil, errors.New("objpcln: truncated compact single line")
				}
				initLine = int64(ln)
				lines = []LineEntry{{PCOff: 0, FileIdx: 0, Line: uint32(ln)}}
			} else {
				lines, initFile, initLine, err = decodeCompactLinesBits(&br, int(numFiles), pcShift)
				if err != nil {
					return nil, err
				}
			}
		}
		if hdr&compactHdrHasInl != 0 {
			inlRanges, err = decodeCompactInlBits(&br, initFile, initLine, pcShift, len(files), len(inlNames))
			if err != nil {
				return nil, err
			}
		}
	}

	return &DecodedPayload{
		GoName:    goName,
		Files:     files,
		Lines:     lines,
		InlNames:  inlNames,
		InlRanges: inlRanges,
	}, nil
}

func decodeCompactLinesBits(br *compactBitReader, numFiles int, pcShift uint) ([]LineEntry, uint32, int64, error) {
	var curPC uint32
	if br.readBit() == 1 {
		curPC = uint32(br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym) << pcShift)
	}
	ln0 := br.readQuant(pclnHuffQWideCnt, pclnHuffQWideSym)
	if br.err {
		return nil, 0, 0, errors.New("objpcln: truncated compact line header")
	}
	initFile := uint32(0)
	initLine := int64(ln0)
	lines := []LineEntry{{PCOff: curPC, FileIdx: initFile, Line: uint32(initLine)}}

	var lastLine [compactLastLineCacheN]int32
	curFile := initFile
	curLine := initLine
	lastLine[0] = int32(curLine)
	altFile := ^uint32(0)
	altLine := int64(0)

	for {
		op := br.readHuff(pclnHuffLineCnt, pclnHuffLineSym)
		if br.err {
			return nil, 0, 0, errors.New("objpcln: unterminated compact line bitstream")
		}
		if op == compactLineEnd {
			break
		}
		if op == compactLineSwapAlt {
			if curFile < compactLastLineCacheN {
				lastLine[curFile] = int32(curLine)
			}
			altFile, curFile = curFile, altFile
			altLine, curLine = curLine, altLine
			continue
		}
		if op >= compactLineSetFile0 && op <= compactLineSetFileN {
			var f uint64
			if op < compactLineSetFileN {
				f = uint64(op - compactLineSetFile0)
			} else {
				f = 7 + br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym)
			}
			if br.err || (numFiles > 0 && f >= uint64(numFiles)) {
				return nil, 0, 0, errors.New("objpcln: invalid compact file switch")
			}
			if curFile < compactLastLineCacheN {
				lastLine[curFile] = int32(curLine)
			}
			altFile, altLine = curFile, curLine
			curFile = uint32(f)
			if curFile < compactLastLineCacheN {
				curLine = int64(lastLine[curFile])
			} else {
				curLine = 0
			}
			continue
		}
		var steps uint64
		if op < compactLineStepDirectMax {
			steps = uint64(op) + 1
		} else {
			steps = (compactLineStepDirectMax + 1) + br.readBucket10(op-compactLineStepDirectMax)
		}
		ld := br.readLineDelta()
		if br.err {
			return nil, 0, 0, errors.New("objpcln: truncated compact line step")
		}
		curPC += uint32(steps << pcShift)
		curLine += ld
		lines = append(lines, LineEntry{PCOff: curPC, FileIdx: curFile, Line: uint32(curLine)})
	}
	return lines, initFile, initLine, nil
}

func decodeCompactInlBits(br *compactBitReader, initFile uint32, initLine int64, pcShift uint, numFiles, numInlNames int) ([]InlinedSite, error) {
	numNodes := br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym)
	if br.err || numNodes > uint64(len(br.raw))*8 {
		return nil, errors.New("objpcln: invalid compact inline node count")
	}
	nodes := make([]compactInlNode, int(numNodes))
	curCF := initFile
	prevCL := initLine
	nextName := uint32(0)
	for i := range nodes {
		tag := br.readHuff(pclnHuffNodeCnt, pclnHuffNodeSym)
		if br.err {
			return nil, errors.New("objpcln: truncated compact inline node")
		}
		pm := tag >> 2
		sameFile := (tag >> 1) & 1
		isNext := tag & 1
		var par int32
		switch pm {
		case 0:
			par = -1
		case 1:
			if i == 0 {
				return nil, errors.New("objpcln: invalid compact node parent")
			}
			par = int32(i) - 1
		default:
			delta := br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym)
			if br.err || delta >= uint64(i) {
				return nil, errors.New("objpcln: invalid compact node parent delta")
			}
			par = int32(i-1) - int32(delta)
		}
		if sameFile == 0 {
			cf := br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym)
			if br.err || (numFiles > 0 && cf >= uint64(numFiles)) {
				return nil, errors.New("objpcln: invalid compact node callFile")
			}
			curCF = uint32(cf)
		}
		var nameIdx uint64
		if isNext != 0 {
			nameIdx = uint64(nextName)
			nextName++
		} else {
			nameIdx = br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym)
		}
		ld := br.readLineDelta()
		if br.err || (numInlNames > 0 && nameIdx >= uint64(numInlNames)) {
			return nil, errors.New("objpcln: invalid compact node fields")
		}
		prevCL += ld
		nodes[i] = compactInlNode{
			parent:      par,
			nameIdx:     uint32(nameIdx),
			callFileIdx: curCF,
			callLine:    uint32(prevCL),
		}
	}

	numRanges := br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym)
	if br.err || numRanges > uint64(len(br.raw))*8 {
		return nil, errors.New("objpcln: invalid compact inline range count")
	}
	out := make([]InlinedSite, 0, len(nodes)+int(numRanges))
	for _, nd := range nodes {
		out = append(out, InlinedSite{
			NameIdx:     nd.nameIdx,
			CallFileIdx: nd.callFileIdx,
			CallLine:    nd.callLine,
			ParentIdx:   nd.parent,
		})
	}
	var prevHi uint32
	prevNid := int32(-1)
	prev2Nid := int32(-1)
	for range numRanges {
		op := br.readHuff(pclnHuffRngCnt, pclnHuffRngSym)
		if br.err {
			return nil, errors.New("objpcln: truncated compact inline range")
		}
		nm := op >> 1
		hasGap := op & 1
		var gap uint64
		if hasGap != 0 {
			gs := br.readHuff(pclnHuffGapCnt, pclnHuffGapSym)
			if gs < compactGapDirectMax {
				gap = uint64(gs) + 1
			} else {
				gap = (compactGapDirectMax + 1) + br.readBucket10(gs-compactGapDirectMax)
			}
		}
		rs := br.readHuff(pclnHuffRlenCnt, pclnHuffRlenSym)
		var rlen uint64
		if rs < compactRlenDirectMax {
			rlen = uint64(rs) + 1
		} else {
			rlen = (compactRlenDirectMax + 1) + br.readBucket10(rs-compactRlenDirectMax)
		}
		var nid int32
		switch nm {
		case 0:
			nid = prevNid
		case 1:
			nid = prevNid + 1
		case 2:
			if prevNid < 0 || int(prevNid) >= len(nodes) {
				return nil, errors.New("objpcln: invalid compact range parent ref")
			}
			nid = nodes[prevNid].parent
		case 3:
			nid = prev2Nid
		default:
			nid = int32(br.readQuant(pclnHuffQSmallCnt, pclnHuffQSmallSym))
		}
		if br.err || nid < 0 || int(nid) >= len(nodes) {
			return nil, errors.New("objpcln: compact inline node index out of range")
		}
		lo := prevHi + uint32(gap)
		hi := lo + uint32(rlen)
		if nid != prevNid {
			prev2Nid = prevNid
		}
		prevHi = hi
		prevNid = nid
		nd := nodes[nid]
		out = append(out, InlinedSite{
			StartOff:    lo << pcShift,
			EndOff:      hi << pcShift,
			NameIdx:     nd.nameIdx,
			CallFileIdx: nd.callFileIdx,
			CallLine:    nd.callLine,
			ParentIdx:   nd.parent,
		})
	}
	return out, nil
}
