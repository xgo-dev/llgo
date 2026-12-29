package objpcln

import (
	"encoding/binary"
	"fmt"
	"testing"
)

func buildV2VMImage(t *testing.T, batch CompactBatch, allowNested bool) ([]uint64, []byte) {
	t.Helper()
	g := buildCompactStringGraph(batch, allowNested)
	var img []byte
	img = append(img, 0) // reserve offset 0 so all valid VAs are non-zero
	rawOffs := make([]uint64, len(g.RawStrings))
	for i, s := range g.RawStrings {
		rawOffs[i] = uint64(len(img))
		img = append(img, s...)
		img = append(img, 0)
	}
	atomOffs := make([]uint64, len(g.Atoms))
	for i, a := range g.Atoms {
		atomOffs[i] = uint64(len(img))
		if a.Tag == 0 {
			img = append(img, a.Text...)
			img = append(img, 0)
			continue
		}
		img = append(img, a.Tag)
		slotOff := uint64(len(img))
		var parOff uint64
		if a.ParentIsAtom {
			parOff = atomOffs[a.ParentIdx]
		} else {
			parOff = rawOffs[a.ParentIdx]
		}
		var rel [4]byte
		binary.LittleEndian.PutUint32(rel[:], uint32(int32(int64(parOff)-int64(slotOff))))
		img = append(img, rel[:]...)
		img = append(img, a.Text...)
		img = append(img, 0)
	}
	payOffs := make([]uint64, len(batch.Payloads))
	for i, cp := range batch.Payloads {
		payOffs[i] = uint64(len(img))
		buf := append([]byte(nil), cp.Bytes...)
		for ri, rel := range cp.Relocs {
			tgt := g.Targets[i][ri]
			var tgtOff uint64
			if tgt.IsAtom {
				tgtOff = atomOffs[tgt.Idx]
			} else {
				tgtOff = rawOffs[tgt.Idx]
			}
			slotOff := payOffs[i] + uint64(rel.Offset)
			binary.LittleEndian.PutUint32(buf[rel.Offset:rel.Offset+4], uint32(int32(int64(tgtOff)-int64(slotOff))))
		}
		img = append(img, buf...)
	}
	return payOffs, img
}

func TestCompactEncodeDecodeRoundTrip(t *testing.T) {
	manyFiles := make([]string, 22)
	for i := range manyFiles {
		manyFiles[i] = fmt.Sprintf("/opt/go/src/net/http/f%02d.go", i)
	}
	manyFiles[0] = "/root.go"
	manyFiles[1] = "relative.go"
	manyFiles[2] = ""

	manyInlNames := make([]string, 12)
	for i := range manyInlNames {
		manyInlNames[i] = fmt.Sprintf("net/http.(*Client).helper%d", i)
	}
	manyInlNames[10] = "unique/pkg.OnlyOnce"
	manyInlNames[11] = ""

	// >256 inline nodes to exercise large node tables & explicit node indices.
	deepRanges := make([]InlinedSite, 0, 270)
	for i := range 270 {
		par := int32(-1)
		if i%3 == 1 {
			par = int32(i - 1)
		} else if i%3 == 2 && i >= 2 {
			par = int32(i - 2)
		}
		start := uint32(i * 12)
		end := start + 8
		if i%3 == 0 {
			end = start + 32
		}
		deepRanges = append(deepRanges, InlinedSite{
			StartOff:    start,
			EndOff:      end,
			NameIdx:     uint32(i % len(manyInlNames)),
			CallFileIdx: uint32(i % 5),
			CallLine:    uint32(100 + (i%7)*3 - (i % 2)),
			ParentIdx:   par,
		})
	}

	funcs := []*FuncRecord{
		{GoName: "main.empty", FnSize: 16},
		{
			GoName: "main.singleLineZero",
			FnSize: 16,
			Files:  []string{"/opt/go/src/main/a.go"},
			Lines:  []LineEntry{{PCOff: 0, FileIdx: 0, Line: 42}},
		},
		{
			GoName: "main.lineZeroStart",
			FnSize: 24,
			Files:  []string{"/opt/go/src/main/a.go"},
			Lines:  []LineEntry{{PCOff: 0, FileIdx: 0, Line: 0}, {PCOff: 8, FileIdx: 0, Line: 12}},
		},
		{
			GoName: "main.nonzeroPCStart",
			FnSize: 40,
			Files:  []string{"/opt/go/src/main/a.go"},
			Lines: []LineEntry{
				{PCOff: 12, FileIdx: 0, Line: 17},
				{PCOff: 20, FileIdx: 0, Line: 17},
				{PCOff: 28, FileIdx: 0, Line: 25},
			},
		},
		{
			GoName:   "net/http.(*Client).helper0",
			FnSize:   64,
			Files:    []string{"/opt/go/src/net/http/f03.go", "/opt/go/src/net/http/f04.go"},
			InlNames: []string{"net/http.(*Client).helper1", "net/http.(*Client).helper2"},
			Lines: []LineEntry{
				{PCOff: 0, FileIdx: 0, Line: 10},
				{PCOff: 4, FileIdx: 1, Line: 200},
				{PCOff: 8, FileIdx: 0, Line: 11},
				{PCOff: 12, FileIdx: 1, Line: 201},
			},
			InlRanges: []InlinedSite{
				{StartOff: 4, EndOff: 28, NameIdx: 0, CallFileIdx: 0, CallLine: 11, ParentIdx: -1},
				{StartOff: 8, EndOff: 20, NameIdx: 1, CallFileIdx: 1, CallLine: 205, ParentIdx: 0},
				{StartOff: 40, EndOff: 44, NameIdx: 0, CallFileIdx: 0, CallLine: 11, ParentIdx: -1},
			},
		},
		{
			GoName: "net/http.(*Client).helper0",
			FnSize: 32,
			Files:  []string{"/opt/go/src/net/http/f03.go"},
			Lines:  []LineEntry{{PCOff: 0, FileIdx: 0, Line: 99}},
		},
		{
			GoName:   "rtti.eq.[16]net/http.Header",
			FnSize:   4096,
			Files:    manyFiles,
			InlNames: manyInlNames,
			Lines: []LineEntry{
				{PCOff: 0, FileIdx: 0, Line: 500},
				{PCOff: 1, FileIdx: 0, Line: 496},
				{PCOff: 2, FileIdx: 0, Line: 507},
				{PCOff: 3, FileIdx: 0, Line: 502},
				{PCOff: 35, FileIdx: 0, Line: 200},
				{PCOff: 36, FileIdx: 20, Line: 10},
				{PCOff: 37, FileIdx: 1, Line: 5},
				{PCOff: 38, FileIdx: 2, Line: 6},
				{PCOff: 40, FileIdx: 20, Line: 12},
				{PCOff: 1000, FileIdx: 19, Line: 3000},
			},
			InlRanges: []InlinedSite{
				{StartOff: 3, EndOff: 50, NameIdx: 0, CallFileIdx: 0, CallLine: 500, ParentIdx: -1},
				{StartOff: 5, EndOff: 15, NameIdx: 1, CallFileIdx: 3, CallLine: 120, ParentIdx: 0},
				{StartOff: 20, EndOff: 25, NameIdx: 1, CallFileIdx: 3, CallLine: 120, ParentIdx: 0},
				{StartOff: 80, EndOff: 120, NameIdx: 10, CallFileIdx: 20, CallLine: 999, ParentIdx: -1},
				{StartOff: 150, EndOff: 152, NameIdx: 11, CallFileIdx: 2, CallLine: 1, ParentIdx: -1},
				{StartOff: 500, EndOff: 700, NameIdx: 2, CallFileIdx: 19, CallLine: 50, ParentIdx: -1},
			},
		},
		{
			GoName:    "rtti.thunk.BigInline",
			FnSize:    4096,
			Files:     manyFiles[:6],
			InlNames:  manyInlNames,
			Lines:     []LineEntry{{PCOff: 0, FileIdx: 0, Line: 100}, {PCOff: 100, FileIdx: 3, Line: 200}},
			InlRanges: deepRanges,
		},
		{GoName: "", FnSize: 16},
	}

	batch := EncodeCompactBatch(funcs)
	for _, allowNested := range []bool{false, true} {
		t.Run(fmt.Sprintf("nested=%v", allowNested), func(t *testing.T) {
			payOffs, img := buildV2VMImage(t, batch, allowNested)
			const baseVA uint64 = 0x100000
			readAtVM := func(addr uint64) ([]byte, bool) {
				if addr < baseVA || addr-baseVA >= uint64(len(img)) {
					return nil, false
				}
				return img[addr-baseVA:], true
			}
			for i, f := range funcs {
				cp := batch.Payloads[i]
				got, err := DecodeCompactPayload(baseVA+payOffs[i], img[payOffs[i]:], cp.Flags, readAtVM)
				if err != nil {
					t.Fatalf("func[%d] %q DecodeCompactPayload: %v", i, f.GoName, err)
				}
				v1Raw := EncodePayload(f)
				want, _, err := DecodePayload(v1Raw)
				if err != nil {
					t.Fatalf("func[%d] %q DecodePayload(v1): %v", i, f.GoName, err)
				}
				if got.GoName != want.GoName {
					t.Fatalf("func[%d] GoName = %q, want %q", i, got.GoName, want.GoName)
				}

				tblGot := &SymbolTable{Entries: []SymbolEntry{{LinkedPC: 0x1000, FnSize: f.FnSize, Flags: cp.Flags, Payload: got}}}
				tblWant := &SymbolTable{Entries: []SymbolEntry{{LinkedPC: 0x1000, FnSize: f.FnSize, Flags: f.Flags, Payload: want}}}

				pcs := map[uint32]bool{0: true, 1: true, 4: true, f.FnSize - 1: true}
				for _, le := range f.Lines {
					for _, d := range []int{-1, 0, 1} {
						if v := int(le.PCOff) + d; v >= 0 && uint32(v) < f.FnSize {
							pcs[uint32(v)] = true
						}
					}
				}
				for _, r := range f.InlRanges {
					for _, pt := range []uint32{r.StartOff, r.EndOff} {
						for _, d := range []int{-1, 0, 1} {
							if v := int(pt) + d; v >= 0 && uint32(v) < f.FnSize {
								pcs[uint32(v)] = true
							}
						}
					}
				}
				for off := range pcs {
					gFrames := tblGot.Resolve(0x1000 + uint64(off))
					wFrames := tblWant.Resolve(0x1000 + uint64(off))
					if len(gFrames) != len(wFrames) {
						t.Fatalf("func[%d] %q off=%d: len(frames)=%d want %d\ngot:  %+v\nwant: %+v",
							i, f.GoName, off, len(gFrames), len(wFrames), gFrames, wFrames)
					}
					for k := range gFrames {
						if gFrames[k] != wFrames[k] {
							t.Fatalf("func[%d] %q off=%d frame[%d]: got %+v, want %+v",
								i, f.GoName, off, k, gFrames[k], wFrames[k])
						}
					}
				}
			}
		})
	}
}

func TestPackUnpackEmbeddedSizeFlags(t *testing.T) {
	allFlags := FlagSkip | FlagMainEntry | FlagCompact | FlagPCShift2 | FlagWrapper | FlagCoroBoundary
	for _, tc := range []struct {
		fnSize, flags   uint32
		wantSz, wantFlg uint32
	}{
		{0, 0, 0, 0},
		{16, FlagCompact | FlagWrapper, 16, FlagCompact | FlagWrapper},
		{EmbeddedFnSizeMask, allFlags, EmbeddedFnSizeMask, allFlags},
		{EmbeddedFnSizeMask + 1, allFlags, EmbeddedFnSizeMask, allFlags},
		{0xffffffff, FlagCompact | FlagSkip, EmbeddedFnSizeMask, FlagCompact | FlagSkip},
	} {
		packed := PackEmbeddedSizeFlags(tc.fnSize, tc.flags)
		gotSz, gotFlg := UnpackEmbeddedSizeFlags(packed)
		if gotSz != tc.wantSz || gotFlg != tc.wantFlg {
			t.Fatalf("Pack/Unpack(%#x, %#x) = (%#x, %#x), want (%#x, %#x)",
				tc.fnSize, tc.flags, gotSz, gotFlg, tc.wantSz, tc.wantFlg)
		}
	}
}
