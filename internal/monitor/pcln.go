package monitor

import (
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
	readAtVM := func(addr uint64) ([]byte, bool) {
		if addr >= uint64(len(payloads)) {
			return nil, false
		}
		return payloads[addr:], true
	}
	out := make([]pclnFunc, 0, len(entries))
	for _, ent := range entries {
		raw := payloads[ent.PayloadOffset : ent.PayloadOffset+ent.PayloadLen]
		var (
			pl   *objpcln.DecodedPayload
			derr error
		)
		if ent.Flags&objpcln.FlagCompact != 0 {
			pl, derr = objpcln.DecodeCompactPayload(uint64(ent.PayloadOffset), raw, ent.Flags, readAtVM)
		} else {
			pl, _, derr = objpcln.DecodePayload(raw)
		}
		if derr != nil {
			continue
		}
		out = append(out, pclnFuncFromDecoded(ent.LinkedPC, ent.FnSize, pl))
	}
	s.pcln = out
	return nil
}

func pclnFuncFromDecoded(linkedPC uint64, fnSize uint32, pl *objpcln.DecodedPayload) pclnFunc {
	lines := make([]pclnLine, 0, len(pl.Lines))
	for _, le := range pl.Lines {
		fname := ""
		if int(le.FileIdx) < len(pl.Files) {
			fname = pl.Files[le.FileIdx]
		}
		lines = append(lines, pclnLine{
			pcOff: le.PCOff,
			file:  fname,
			line:  int(le.Line),
		})
	}
	inlines := make([]pclnInlRange, 0, len(pl.InlRanges))
	for _, r := range pl.InlRanges {
		name := ""
		if int(r.NameIdx) < len(pl.InlNames) {
			name = pl.InlNames[r.NameIdx]
		}
		if r.EndOff > r.StartOff && name != "" {
			inlines = append(inlines, pclnInlRange{
				startOff: r.StartOff,
				endOff:   r.EndOff,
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
		name:    pl.GoName,
		lines:   lines,
		inlines: inlines,
	}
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
