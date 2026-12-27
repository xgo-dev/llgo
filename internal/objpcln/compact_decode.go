package objpcln

import (
	"encoding/binary"
	"errors"
)

// DecodeCompactPayload decodes a v2 compact embedded PCLN payload at virtual
// address payAddr using readAtVM to resolve self-relative string references.
func DecodeCompactPayload(payAddr uint64, raw []byte, flags uint32, readAtVM func(uint64) ([]byte, bool)) (*DecodedPayload, error) {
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
	readStr := func() (string, error) {
		n, err := readU()
		if err != nil {
			return "", err
		}
		if n > uint64(len(raw)-p) {
			return "", errors.New("objpcln: compact string exceeds bounds")
		}
		s := string(raw[p : p+int(n)])
		p += int(n)
		return s, nil
	}
	var resolveAt func(slotAddr uint64, rel int32, depth int) (string, error)
	resolveAt = func(slotAddr uint64, rel int32, depth int) (string, error) {
		if rel == 0 || depth > 4 {
			return "", nil
		}
		tgtAddr := uint64(int64(slotAddr) + int64(rel))
		buf, ok := readAtVM(tgtAddr)
		if !ok || len(buf) == 0 {
			return "", errors.New("objpcln: compact string ref out of bounds")
		}
		switch buf[0] {
		case 0:
			return "", nil
		case compactStrTagDot, compactStrTagSlash:
			if len(buf) < 6 {
				return "", errors.New("objpcln: truncated compound string atom")
			}
			subRel := int32(le.Uint32(buf[1:5]))
			pfx, err := resolveAt(tgtAddr+1, subRel, depth+1)
			if err != nil {
				return "", err
			}
			end := 5
			for end < len(buf) && buf[end] != 0 {
				end++
			}
			rest := string(buf[5:end])
			if pfx == "" {
				return rest, nil
			}
			if buf[0] == compactStrTagDot {
				return pfx + "." + rest, nil
			}
			if pfx == "/" {
				return "/" + rest, nil
			}
			return pfx + "/" + rest, nil
		default:
			end := 0
			for end < len(buf) && buf[end] != 0 {
				end++
			}
			return string(buf[:end]), nil
		}
	}
	readStrRef := func() (string, error) {
		if p+4 > len(raw) {
			return "", errors.New("objpcln: truncated compact string ref")
		}
		slotAddr := payAddr + uint64(p)
		rel := int32(le.Uint32(raw[p : p+4]))
		p += 4
		return resolveAt(slotAddr, rel, 0)
	}

	hdr := raw[p]
	p++
	var goName string
	var err error
	if hdr&compactHdrNamePfx != 0 {
		pfx, perr := readStrRef()
		if perr != nil {
			return nil, perr
		}
		rest, rerr := readStr()
		if rerr != nil {
			return nil, rerr
		}
		if rest == "" {
			goName = pfx
		} else if pfx != "" {
			goName = pfx + "." + rest
		} else {
			goName = rest
		}
	} else {
		goName, err = readStr()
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
	if numFiles > uint64(len(raw)-p)/4 {
		return nil, errors.New("objpcln: compact file count exceeds bounds")
	}
	files := make([]string, int(numFiles))
	for i := range files {
		files[i], err = readStrRef()
		if err != nil {
			return nil, err
		}
	}

	numInlNames := uint64((hdr >> compactHdrInlShift) & 3)
	if numInlNames == 3 {
		numInlNames, err = readU()
		if err != nil {
			return nil, err
		}
	}
	if numInlNames > uint64(len(raw)-p)/4 {
		return nil, errors.New("objpcln: compact inline name count exceeds bounds")
	}
	inlNames := make([]string, int(numInlNames))
	for i := range inlNames {
		inlNames[i], err = readStrRef()
		if err != nil {
			return nil, err
		}
	}

	pcShift := uint(0)
	if flags&FlagPCShift2 != 0 {
		pcShift = 2
	}

	var lines []LineEntry
	var initFile uint32
	var initLine int64
	if hdr&compactHdrHasLines != 0 {
		if hdr&compactHdrSingleLine != 0 {
			ln, lerr := readU()
			if lerr != nil {
				return nil, lerr
			}
			initLine = int64(ln)
			lines = []LineEntry{{PCOff: 0, FileIdx: 0, Line: uint32(ln)}}
		} else {
			var nextP int
			lines, initFile, initLine, nextP, err = decodeCompactLines(raw, p, int(numFiles), pcShift)
			if err != nil {
				return nil, err
			}
			p = nextP
		}
	}

	var inlRanges []InlinedSite
	if hdr&compactHdrHasInl != 0 {
		inlRanges, err = decodeCompactInlTree(raw, p, initFile, initLine, pcShift)
		if err != nil {
			return nil, err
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

func decodeCompactLines(raw []byte, p, numFiles int, pcShift uint) ([]LineEntry, uint32, int64, int, error) {
	readU := func() (uint64, error) {
		v, n := binary.Uvarint(raw[p:])
		if n <= 0 {
			return 0, errors.New("objpcln: truncated compact line ULEB128")
		}
		p += n
		return v, nil
	}
	if p >= len(raw) {
		return nil, 0, 0, p, errors.New("objpcln: truncated compact line stream")
	}
	var curPC uint32
	if raw[p] == 0x00 {
		p++
		initSteps, err := readU()
		if err != nil {
			return nil, 0, 0, p, err
		}
		curPC = uint32(initSteps << pcShift)
	}
	ln0, err := readU()
	if err != nil {
		return nil, 0, 0, p, err
	}
	var f0 uint64
	if numFiles > 1 {
		f0, err = readU()
		if err != nil {
			return nil, 0, 0, p, err
		}
	}
	initFile := uint32(f0)
	initLine := int64(ln0)
	lines := []LineEntry{{PCOff: curPC, FileIdx: initFile, Line: uint32(initLine)}}

	var lastLine [16]int32
	curFile := initFile
	curLine := initLine
	if curFile < 16 {
		lastLine[curFile] = int32(curLine)
	}
	altFile := ^uint32(0)
	altLine := int64(0)

	for {
		if p >= len(raw) {
			return nil, 0, 0, p, errors.New("objpcln: unterminated compact line stream")
		}
		op := raw[p]
		p++
		if op == compactLineEnd {
			break
		}
		var steps uint64
		var ld int64
		switch {
		case op == compactLineSetFile:
			f, ferr := readU()
			if ferr != nil {
				return nil, 0, 0, p, ferr
			}
			if curFile < 16 {
				lastLine[curFile] = int32(curLine)
			}
			altFile, altLine = curFile, curLine
			curFile = uint32(f)
			if curFile < 16 {
				curLine = int64(lastLine[curFile])
			} else {
				curLine = 0
			}
			continue
		case op == compactLineSwapAlt:
			if curFile < 16 {
				lastLine[curFile] = int32(curLine)
			}
			altFile, curFile = curFile, altFile
			altLine, curLine = curLine, altLine
			continue
		case op == compactLineStepFull:
			s, serr := readU()
			if serr != nil {
				return nil, 0, 0, p, serr
			}
			z, zerr := readU()
			if zerr != nil {
				return nil, 0, 0, p, zerr
			}
			steps = s
			ld = zigzagDecode(z)
		case op < compactLineFastBase:
			z, zerr := readU()
			if zerr != nil {
				return nil, 0, 0, p, zerr
			}
			steps = uint64(op-compactLineVarBase) + 1
			ld = zigzagDecode(z)
		default:
			v := op - compactLineFastBase
			steps = uint64(v>>4) + 1
			ld = int64(v&15) - 4
		}
		curPC += uint32(steps << pcShift)
		curLine += ld
		lines = append(lines, LineEntry{PCOff: curPC, FileIdx: curFile, Line: uint32(curLine)})
	}
	return lines, initFile, initLine, p, nil
}

func decodeCompactInlTree(raw []byte, p int, initFile uint32, initLine int64, pcShift uint) ([]InlinedSite, error) {
	readU := func() (uint64, error) {
		v, n := binary.Uvarint(raw[p:])
		if n <= 0 {
			return 0, errors.New("objpcln: truncated compact inline ULEB128")
		}
		p += n
		return v, nil
	}
	numNodes, err := readU()
	if err != nil {
		return nil, err
	}
	if numNodes > uint64(len(raw)-p) {
		return nil, errors.New("objpcln: compact inline node count exceeds bounds")
	}
	nodes := make([]compactInlNode, int(numNodes))
	curCF := initFile
	prevCL := initLine
	for i := range nodes {
		if p >= len(raw) {
			return nil, errors.New("objpcln: truncated compact inline node")
		}
		tag := raw[p]
		p++
		var par int32
		switch (tag >> 5) & 3 {
		case 0:
			par = -1
		case 1:
			par = int32(i) - 1
		default:
			pv, perr := readU()
			if perr != nil {
				return nil, perr
			}
			par = int32(pv)
		}
		if tag&0x80 == 0 {
			cf, ferr := readU()
			if ferr != nil {
				return nil, ferr
			}
			curCF = uint32(cf)
		}
		nameIdx := uint64((tag >> 2) & 7)
		if nameIdx == 7 {
			var nerr error
			nameIdx, nerr = readU()
			if nerr != nil {
				return nil, nerr
			}
		}
		var ld int64
		if cl := tag & 3; cl < 3 {
			ld = int64(cl)
		} else {
			z, zerr := readU()
			if zerr != nil {
				return nil, zerr
			}
			ld = zigzagDecode(z)
		}
		curCL := prevCL + ld
		prevCL = curCL
		nodes[i] = compactInlNode{
			parent:      par,
			nameIdx:     uint32(nameIdx),
			callFileIdx: curCF,
			callLine:    uint32(curCL),
		}
	}

	numRanges, err := readU()
	if err != nil {
		return nil, err
	}
	if numRanges > uint64(len(raw)-p) {
		return nil, errors.New("objpcln: compact inline range count exceeds bounds")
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
	for range numRanges {
		if p >= len(raw) {
			return nil, errors.New("objpcln: truncated compact inline range")
		}
		op := raw[p]
		p++
		var gap, rlen uint64
		var nid int32
		switch {
		case op < 0x80:
			nid = prevNid
			if op >= 0x40 {
				nid, op = prevNid+1, op-0x40
			}
			gap = uint64((op >> 3) & 7)
			rlen = uint64(op&7) + 1
		case op < 0xfd:
			v := op - 0x80
			gap = uint64(v >> 3)
			rlen = uint64(v&7) + 1
			nv, nerr := readU()
			if nerr != nil {
				return nil, nerr
			}
			nid = int32(nv)
		default:
			var gerr, lerr error
			gap, gerr = readU()
			if gerr != nil {
				return nil, gerr
			}
			rlen, lerr = readU()
			if lerr != nil {
				return nil, lerr
			}
			switch op {
			case 0xfd:
				nid = prevNid
			case 0xfe:
				nid = prevNid + 1
			default:
				nv, nerr := readU()
				if nerr != nil {
					return nil, nerr
				}
				nid = int32(nv)
			}
		}
		lo := prevHi + uint32(gap)
		hi := lo + uint32(rlen)
		prevHi = hi
		prevNid = nid
		if nid < 0 || int(nid) >= len(nodes) {
			return nil, errors.New("objpcln: compact inline node index out of range")
		}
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
