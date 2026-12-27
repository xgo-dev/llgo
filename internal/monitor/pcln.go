package monitor

import (
	"encoding/binary"
	"errors"
	"sort"

	"github.com/xgo-dev/llgo/internal/objpcln"
)

type pclnInlRange struct {
	startOff uint32
	endOff   uint32
	name     string
}

type pclnLine struct {
	pcOff uint32
	file  string
	line  int
}

type pclnFunc struct {
	start   uint64
	end     uint64
	name    string
	lines   []pclnLine
	inlines []pclnInlRange
}

func (s *BinarySymbolizer) indexExternalPCLN(pclnData, binData []byte) error {
	_, entries, payloads, err := objpcln.ParseAndVerifyExternalPCLN(pclnData, binData)
	if err != nil {
		return err
	}
	out := make([]pclnFunc, 0, len(entries))
	for _, ent := range entries {
		raw := payloads[ent.PayloadOffset : ent.PayloadOffset+ent.PayloadLen]
		pf, err := decodePCLNPayload(ent.LinkedPC, ent.FnSize, raw)
		if err != nil {
			continue
		}
		out = append(out, pf)
	}
	s.pcln = out
	return nil
}

func decodePCLNPayload(linkedPC uint64, fnSize uint32, raw []byte) (pclnFunc, error) {
	p := 0
	readU := func() (uint64, error) {
		v, n := binary.Uvarint(raw[p:])
		if n <= 0 {
			return 0, errors.New("invalid uvarint")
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
			return "", errors.New("string out of bounds")
		}
		s := string(raw[p : p+int(n)])
		p += int(n)
		return s, nil
	}

	goName, err := readStr()
	if err != nil {
		return pclnFunc{}, err
	}
	numFiles, err := readU()
	if err != nil {
		return pclnFunc{}, err
	}
	files := make([]string, numFiles)
	for i := range files {
		files[i], err = readStr()
		if err != nil {
			return pclnFunc{}, err
		}
	}
	numLines, err := readU()
	if err != nil {
		return pclnFunc{}, err
	}
	lines := make([]pclnLine, 0, numLines)
	var curPC uint32
	for i := uint64(0); i < numLines; i++ {
		delta, err := readU()
		if err != nil {
			return pclnFunc{}, err
		}
		fidx, err := readU()
		if err != nil {
			return pclnFunc{}, err
		}
		lineNum, err := readU()
		if err != nil {
			return pclnFunc{}, err
		}
		if i == 0 {
			curPC = uint32(delta)
		} else {
			curPC += uint32(delta)
		}
		fname := ""
		if int(fidx) < len(files) {
			fname = files[fidx]
		}
		lines = append(lines, pclnLine{
			pcOff: curPC,
			file:  fname,
			line:  int(lineNum),
		})
	}
	numInlNames, err := readU()
	if err != nil {
		return pclnFunc{}, err
	}
	inlNames := make([]string, numInlNames)
	for i := range inlNames {
		inlNames[i], err = readStr()
		if err != nil {
			return pclnFunc{}, err
		}
	}
	numInlRanges, err := readU()
	if err != nil {
		return pclnFunc{}, err
	}
	inlines := make([]pclnInlRange, 0, numInlRanges)
	for range numInlRanges {
		startOff, err := readU()
		if err != nil {
			return pclnFunc{}, err
		}
		endOff, err := readU()
		if err != nil {
			return pclnFunc{}, err
		}
		nameIdx, err := readU()
		if err != nil {
			return pclnFunc{}, err
		}
		if _, err := readU(); err != nil { // callFileIdx
			return pclnFunc{}, err
		}
		if _, err := readU(); err != nil { // callLine
			return pclnFunc{}, err
		}
		if _, err := readU(); err != nil { // parentPlus1
			return pclnFunc{}, err
		}
		name := ""
		if int(nameIdx) < len(inlNames) {
			name = inlNames[nameIdx]
		}
		if endOff > startOff && name != "" {
			inlines = append(inlines, pclnInlRange{
				startOff: uint32(startOff),
				endOff:   uint32(endOff),
				name:     name,
			})
		}
	}

	end := linkedPC + uint64(fnSize)
	if fnSize == 0 {
		end = linkedPC + 1
	}
	return pclnFunc{
		start:   linkedPC,
		end:     end,
		name:    goName,
		lines:   lines,
		inlines: inlines,
	}, nil
}

func (s *BinarySymbolizer) lookupPCLN(addr uint64) (Location, bool) {
	if len(s.pcln) == 0 {
		return Location{}, false
	}
	idx := sort.Search(len(s.pcln), func(i int) bool {
		return s.pcln[i].start > addr
	}) - 1
	if idx < 0 {
		return Location{}, false
	}
	pf := &s.pcln[idx]
	if addr < pf.start || addr >= pf.end {
		return Location{}, false
	}
	off := uint32(addr - pf.start)
	loc := Location{FuncName: pf.name}

	// Pick tightest enclosing inlined subroutine name if present.
	bestSpan := ^uint32(0)
	for _, inl := range pf.inlines {
		if off >= inl.startOff && off < inl.endOff {
			span := inl.endOff - inl.startOff
			if span < bestSpan {
				bestSpan = span
				loc.FuncName = inl.name
			}
		}
	}

	if len(pf.lines) > 0 {
		li := sort.Search(len(pf.lines), func(i int) bool {
			return pf.lines[i].pcOff > off
		}) - 1
		if li >= 0 {
			loc.File = pf.lines[li].file
			loc.Line = pf.lines[li].line
		}
	}
	return loc, loc.Valid()
}
