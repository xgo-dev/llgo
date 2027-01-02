package objpcln

import (
	"encoding/binary"
	"errors"
)

func decodeCompactPayloadV3(payAddr uint64, raw []byte, flags uint32, readAtVM func(uint64) ([]byte, bool)) (*DecodedPayload, error) {
	if len(raw) == 0 {
		return nil, errors.New("objpcln: empty compact v3 payload")
	}
	le := binary.LittleEndian
	p := 0
	readU := func() (uint64, error) {
		v, n := binary.Uvarint(raw[p:])
		if n <= 0 {
			return 0, errors.New("objpcln: invalid compact v3 ULEB128")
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
			return "", errors.New("objpcln: compact v3 string exceeds bounds")
		}
		dec, ok := decodeCompactDictV3(nil, raw[p:p+int(n)])
		if !ok {
			return "", errors.New("objpcln: invalid dict escape in v3 payload")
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
			return nil, errors.New("objpcln: truncated compact v3 poolRel")
		}
		rel := int32(le.Uint32(raw[p : p+4]))
		if rel == 0 {
			return nil, errors.New("objpcln: zero compact v3 poolRel")
		}
		poolAddr = uint64(int64(payAddr+uint64(p)) + int64(rel))
		p += 4
	}
	poolGet := func(idx uint64) (string, error) {
		if !hasPool {
			return "", errors.New("objpcln: v3 pool lookup without poolRel")
		}
		return resolveCompactPoolEntryV3(poolAddr, idx, readAtVM)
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
		return nil, errors.New("objpcln: compact v3 file count exceeds bounds")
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
		numInl, uerr := readU()
		if uerr != nil {
			return nil, uerr
		}
		if numInl > uint64(len(raw)-p) {
			return nil, errors.New("objpcln: compact v3 inline name count exceeds bounds")
		}
		inlNames = make([]string, int(numInl))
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
				ln := br.readQuant(pclnHuffQWideCntV3, pclnHuffQWideSymV3)
				if br.err {
					return nil, errors.New("objpcln: truncated compact v3 single line")
				}
				initLine = int64(ln)
				lines = []LineEntry{{PCOff: 0, FileIdx: 0, Line: uint32(ln)}}
			} else {
				lines, initFile, initLine, err = decodeCompactLinesBitsV3(&br, int(numFiles), pcShift)
				if err != nil {
					return nil, err
				}
			}
		}
		if hdr&compactHdrHasInl != 0 {
			inlRanges, err = decodeCompactInlBitsV3(&br, initFile, initLine, pcShift, len(files), len(inlNames))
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

func decodeCompactLinesBitsV3(br *compactBitReader, numFiles int, pcShift uint) ([]LineEntry, uint32, int64, error) {
	var curPC uint32
	if br.readBit() == 1 {
		curPC = uint32(br.readQuant(pclnHuffQSmallCntV3, pclnHuffQSmallSymV3) << pcShift)
	}
	ln0 := br.readQuant(pclnHuffQWideCntV3, pclnHuffQWideSymV3)
	var f0 uint64
	if numFiles > 1 {
		f0 = br.readQuant(pclnHuffQSmallCntV3, pclnHuffQSmallSymV3)
	}
	if br.err {
		return nil, 0, 0, errors.New("objpcln: truncated compact v3 line header")
	}
	if numFiles > 0 && f0 >= uint64(numFiles) {
		return nil, 0, 0, errors.New("objpcln: compact v3 initial file index out of range")
	}
	initFile := uint32(f0)
	initLine := int64(ln0)
	lines := []LineEntry{{PCOff: curPC, FileIdx: initFile, Line: uint32(initLine)}}

	var lastLine [v3LastLineCacheSize]int32
	curFile := initFile
	curLine := initLine
	if curFile < v3LastLineCacheSize {
		lastLine[curFile] = int32(curLine)
	}
	altFile := ^uint32(0)
	altLine := int64(0)

	for {
		op := br.readHuff(pclnHuffLineCntV3, pclnHuffLineSymV3)
		if br.err {
			return nil, 0, 0, errors.New("objpcln: unterminated compact v3 line bitstream")
		}
		if op == v3LineEnd {
			break
		}
		if op == v3LineSwapAlt {
			if curFile < v3LastLineCacheSize {
				lastLine[curFile] = int32(curLine)
			}
			altFile, curFile = curFile, altFile
			altLine, curLine = curLine, altLine
			continue
		}
		if op >= v3LineSetFile0 && op <= v3LineSetFileN {
			var f uint64
			if op < v3LineSetFileN {
				f = uint64(op - v3LineSetFile0)
			} else {
				f = 7 + br.readQuant(pclnHuffQSmallCntV3, pclnHuffQSmallSymV3)
			}
			if br.err || (numFiles > 0 && f >= uint64(numFiles)) {
				return nil, 0, 0, errors.New("objpcln: invalid compact v3 file switch")
			}
			if curFile < v3LastLineCacheSize {
				lastLine[curFile] = int32(curLine)
			}
			altFile, altLine = curFile, curLine
			curFile = uint32(f)
			if curFile < v3LastLineCacheSize {
				curLine = int64(lastLine[curFile])
			} else {
				curLine = 0
			}
			continue
		}
		var steps uint64
		var ld int64
		if op < v3LineFastMax {
			steps = uint64(op/14) + 1
			ld = int64(op%14) - 4
		} else {
			steps = 1 + br.readQuant(pclnHuffQSmallCntV3, pclnHuffQSmallSymV3)
			ld = zigzagDecode(br.readQuant(pclnHuffQWideCntV3, pclnHuffQWideSymV3))
			if br.err {
				return nil, 0, 0, errors.New("objpcln: truncated compact v3 line escape")
			}
		}
		curPC += uint32(steps << pcShift)
		curLine += ld
		lines = append(lines, LineEntry{PCOff: curPC, FileIdx: curFile, Line: uint32(curLine)})
	}
	return lines, initFile, initLine, nil
}

func decodeCompactInlBitsV3(br *compactBitReader, initFile uint32, initLine int64, pcShift uint, numFiles, numInlNames int) ([]InlinedSite, error) {
	numNodes := br.readQuant(pclnHuffQSmallCntV3, pclnHuffQSmallSymV3)
	if br.err || numNodes > uint64(len(br.raw))*8 {
		return nil, errors.New("objpcln: invalid compact v3 inline node count")
	}
	nodes := make([]compactInlNode, int(numNodes))
	curCF := initFile
	prevCL := initLine
	for i := range nodes {
		tag := br.readHuff(pclnHuffNodeCntV3, pclnHuffNodeSymV3)
		if br.err {
			return nil, errors.New("objpcln: truncated compact v3 inline node")
		}
		pm := tag >> 1
		sameFile := tag & 1
		var par int32
		switch pm {
		case 0:
			par = -1
		case 1:
			if i == 0 {
				return nil, errors.New("objpcln: invalid compact v3 node parent")
			}
			par = int32(i) - 1
		default:
			delta := br.readQuant(pclnHuffQSmallCntV3, pclnHuffQSmallSymV3)
			if br.err || delta >= uint64(i) {
				return nil, errors.New("objpcln: invalid compact v3 node parent delta")
			}
			par = int32(i-1) - int32(delta)
		}
		if sameFile == 0 {
			cf := br.readQuant(pclnHuffQSmallCntV3, pclnHuffQSmallSymV3)
			if br.err || (numFiles > 0 && cf >= uint64(numFiles)) {
				return nil, errors.New("objpcln: invalid compact v3 node callFile")
			}
			curCF = uint32(cf)
		}
		nameIdx := br.readQuant(pclnHuffQSmallCntV3, pclnHuffQSmallSymV3)
		ld := zigzagDecode(br.readQuant(pclnHuffQWideCntV3, pclnHuffQWideSymV3))
		if br.err || (numInlNames > 0 && nameIdx >= uint64(numInlNames)) {
			return nil, errors.New("objpcln: invalid compact v3 node fields")
		}
		prevCL += ld
		nodes[i] = compactInlNode{
			parent:      par,
			nameIdx:     uint32(nameIdx),
			callFileIdx: curCF,
			callLine:    uint32(prevCL),
		}
	}

	numRanges := br.readQuant(pclnHuffQSmallCntV3, pclnHuffQSmallSymV3)
	if br.err || numRanges > uint64(len(br.raw))*8 {
		return nil, errors.New("objpcln: invalid compact v3 inline range count")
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
		op := br.readHuff(pclnHuffRngCntV3, pclnHuffRngSymV3)
		if br.err {
			return nil, errors.New("objpcln: truncated compact v3 inline range")
		}
		var nm int
		var gap, rlen uint64
		if op < v3RngFastMax {
			nm = op / 24
			rem := op % 24
			gap = uint64(rem / 6)
			rlen = uint64(rem%6) + 1
		} else {
			nm = op - v3RngFastMax
			gap = br.readQuant(pclnHuffQSmallCntV3, pclnHuffQSmallSymV3)
			rlen = 1 + br.readQuant(pclnHuffQSmallCntV3, pclnHuffQSmallSymV3)
		}
		var nid int32
		switch nm {
		case 0:
			nid = prevNid
		case 1:
			nid = prevNid + 1
		case 2:
			if prevNid < 0 || int(prevNid) >= len(nodes) {
				return nil, errors.New("objpcln: invalid compact v3 range parent ref")
			}
			nid = nodes[prevNid].parent
		case 3:
			nid = prev2Nid
		default:
			nid = int32(br.readQuant(pclnHuffQSmallCntV3, pclnHuffQSmallSymV3))
		}
		if br.err || nid < 0 || int(nid) >= len(nodes) {
			return nil, errors.New("objpcln: compact v3 inline node index out of range")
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

func validateCompactPayloadV3(region []byte, payOff, payLen uint64, flags uint32, validatedPools map[uint64]uint64) error {
	if payOff > uint64(len(region)) || payLen > uint64(len(region))-payOff || payLen == 0 {
		return errors.New("objpcln: compact v3 payload out of bounds")
	}
	raw := region[payOff : payOff+payLen]
	le := binary.LittleEndian
	p := 0
	readU := func() (uint64, error) {
		v, n := binary.Uvarint(raw[p:])
		if n <= 0 {
			return 0, errors.New("objpcln: invalid compact v3 ULEB128")
		}
		p += n
		return v, nil
	}
	skipDictStr := func() error {
		n, err := readU()
		if err != nil {
			return err
		}
		if n > uint64(len(raw)-p) {
			return errors.New("objpcln: compact v3 string exceeds bounds")
		}
		for i := 0; i < int(n); i++ {
			if raw[p+i] == 0xff {
				if i+1 >= int(n) {
					return errors.New("objpcln: truncated v3 dict escape")
				}
				i++
			}
		}
		p += int(n)
		return nil
	}

	hdr := raw[p]
	p++
	var poolCount uint64
	hasPool := hdr&compactHdrHasPool != 0
	if hasPool {
		if p+4 > len(raw) {
			return errors.New("objpcln: truncated compact v3 poolRel")
		}
		rel := int32(le.Uint32(raw[p : p+4]))
		if rel == 0 {
			return errors.New("objpcln: zero compact v3 poolRel")
		}
		poolPos := int64(payOff+uint64(p)) + int64(rel)
		if poolPos < 0 || poolPos >= int64(len(region)) {
			return errors.New("objpcln: compact v3 poolRel out of bounds")
		}
		pOff := uint64(poolPos)
		if pOff+5 > uint64(len(region)) || region[pOff+4]&compactPoolFlagV4 != 0 {
			return errors.New("objpcln: compact v3 payload references v4 pool")
		}
		cnt, ok := validatedPools[pOff]
		if !ok {
			var err error
			cnt, err = validateCompactPoolV3(region, pOff)
			if err != nil {
				return err
			}
			validatedPools[pOff] = cnt
		}
		poolCount = cnt
		p += 4
	}
	checkPoolIdx := func(idx uint64) error {
		if !hasPool || idx >= poolCount {
			return errors.New("objpcln: compact v3 pool index out of range")
		}
		return nil
	}

	if hdr&compactHdrNamePfx != 0 {
		idx, err := readU()
		if err != nil {
			return err
		}
		if err := checkPoolIdx(idx); err != nil {
			return err
		}
		if hdr&compactHdrNameShared == 0 {
			if err := skipDictStr(); err != nil {
				return err
			}
		}
	} else {
		if err := skipDictStr(); err != nil {
			return err
		}
	}

	numFiles := uint64((hdr >> compactHdrFileShift) & 3)
	if numFiles == 3 {
		var err error
		numFiles, err = readU()
		if err != nil {
			return err
		}
	}
	if numFiles > uint64(len(raw)-p) {
		return errors.New("objpcln: compact v3 file count exceeds bounds")
	}
	for range numFiles {
		idx, err := readU()
		if err != nil {
			return err
		}
		if err := checkPoolIdx(idx); err != nil {
			return err
		}
	}

	var numInl uint64
	if hdr&compactHdrHasInl != 0 {
		var err error
		numInl, err = readU()
		if err != nil {
			return err
		}
		if numInl > uint64(len(raw)-p) {
			return errors.New("objpcln: compact v3 inline name count exceeds bounds")
		}
		for range numInl {
			tag, err := readU()
			if err != nil {
				return err
			}
			if tag&1 == 0 {
				if err := checkPoolIdx(tag >> 1); err != nil {
					return err
				}
				continue
			}
			if pfxPlus1 := tag >> 1; pfxPlus1 > 0 {
				if err := checkPoolIdx(pfxPlus1 - 1); err != nil {
					return err
				}
			}
			if err := skipDictStr(); err != nil {
				return err
			}
		}
	}

	pcShift := uint(0)
	if flags&FlagPCShift2 != 0 {
		pcShift = 2
	}
	if hdr&(compactHdrHasLines|compactHdrHasInl) == 0 {
		if p != len(raw) {
			return errors.New("objpcln: trailing compact v3 payload bytes")
		}
		return nil
	}
	br := compactBitReader{raw: raw[p:]}
	var initFile uint32
	var initLine int64
	if hdr&compactHdrHasLines != 0 {
		if hdr&compactHdrSingleLine != 0 {
			ln := br.readQuant(pclnHuffQWideCntV3, pclnHuffQWideSymV3)
			if br.err {
				return errors.New("objpcln: truncated compact v3 single line")
			}
			initLine = int64(ln)
		} else {
			var err error
			_, initFile, initLine, err = decodeCompactLinesBitsV3(&br, int(numFiles), pcShift)
			if err != nil {
				return err
			}
		}
	}
	if hdr&compactHdrHasInl != 0 {
		if _, err := decodeCompactInlBitsV3(&br, initFile, initLine, pcShift, int(numFiles), int(numInl)); err != nil {
			return err
		}
	}
	if br.err || br.pos != len(br.raw) {
		return errors.New("objpcln: trailing or truncated compact v3 bitstream bytes")
	}
	return nil
}
