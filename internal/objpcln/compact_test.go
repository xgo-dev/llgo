package objpcln

import (
	"encoding/binary"
	"fmt"
	"testing"
)

func buildCompactVMImage(t *testing.T, batch CompactBatch) ([]uint64, []byte) {
	t.Helper()
	var img []byte
	img = append(img, 0) // reserve offset 0 so all valid VAs are non-zero
	var rootOff uint64
	hasRoot := batch.Pool != nil && batch.Pool.Root != ""
	if hasRoot {
		rootOff = uint64(len(img))
		img = append(img, batch.Pool.Root...)
		img = append(img, 0)
	}
	poolOff := uint64(len(img))
	if batch.Pool != nil && len(batch.Pool.Bytes) > 0 {
		pb := append([]byte(nil), batch.Pool.Bytes...)
		if hasRoot {
			binary.LittleEndian.PutUint32(pb[0:4], uint32(int32(int64(rootOff)-int64(poolOff))))
		}
		img = append(img, pb...)
	}
	payOffs := make([]uint64, len(batch.Payloads))
	for i, cp := range batch.Payloads {
		payOffs[i] = uint64(len(img))
		buf := append([]byte(nil), cp.Bytes...)
		if cp.HasPoolRel {
			binary.LittleEndian.PutUint32(buf[1:5], uint32(int32(int64(poolOff)-int64(payOffs[i]+1))))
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

	for _, shareAll := range []bool{false, true} {
		t.Run(fmt.Sprintf("shareAll=%v", shareAll), func(t *testing.T) {
			batch := encodeCompactBatch(funcs, shareAll)
			payOffs, img := buildCompactVMImage(t, batch)
			const baseVA uint64 = 0x100000
			readAtVM := func(addr uint64) ([]byte, bool) {
				if addr < baseVA || addr-baseVA >= uint64(len(img)) {
					return nil, false
				}
				return img[addr-baseVA:], true
			}
			validatedPools := make(map[uint64]uint64)
			for i, f := range funcs {
				cp := batch.Payloads[i]
				if err := ValidateCompactPayload(img, payOffs[i], uint64(len(cp.Bytes)), cp.Flags, validatedPools); err != nil {
					t.Fatalf("func[%d] %q ValidateCompactPayload: %v", i, f.GoName, err)
				}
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

func TestCompactV4RootPrefixFallbackAndExtremeDeltas(t *testing.T) {
	// 1. Canonical workspace root (/internal/) + single-method receiver prefix
	//    falling back to shared package prefix + all-pool vs mixed inline names
	//    + large steps/deltas/gaps/lengths (> 1022) + > 32 files.
	files := make([]string, 36)
	for i := range files {
		files[i] = fmt.Sprintf("/workspace/project/internal/engine/file_%02d.go", i)
	}
	lines := []LineEntry{
		{PCOff: 0, FileIdx: 0, Line: 2500},
		{PCOff: 4, FileIdx: 0, Line: 2491},     // ld = -9 (bucket10 boundary)
		{PCOff: 8, FileIdx: 0, Line: 2507},     // ld = +16 (bucket10 boundary)
		{PCOff: 12, FileIdx: 0, Line: 900},     // ld = -1607 (EG0 negative)
		{PCOff: 6000, FileIdx: 35, Line: 3200}, // steps = 1497 (EG0), file >= 32
		{PCOff: 6004, FileIdx: 0, Line: 900},   // swap back to file 0
		{PCOff: 6068, FileIdx: 35, Line: 3201}, // steps = 16 (direct boundary)
		{PCOff: 6140, FileIdx: 35, Line: 3202}, // steps = 18 (bucket10)
	}
	funcs := []*FuncRecord{
		{
			GoName:   "example.com/engine.(*RareA).Run",
			FnSize:   16384,
			Files:    files,
			InlNames: []string{"example.com/engine.SharedInl", "example.com/engine.(*RareB).Helper"},
			Lines:    lines,
			InlRanges: []InlinedSite{
				{StartOff: 4, EndOff: 20, NameIdx: 0, CallFileIdx: 0, CallLine: 2500, ParentIdx: -1},
				{StartOff: 5000, EndOff: 10000, NameIdx: 1, CallFileIdx: 35, CallLine: 100, ParentIdx: -1},
			},
		},
		{
			GoName:   "example.com/engine.SharedInl",
			FnSize:   64,
			Files:    files[:2],
			InlNames: []string{"example.com/engine.SharedInl"},
			Lines:    []LineEntry{{PCOff: 0, FileIdx: 0, Line: 10}},
			InlRanges: []InlinedSite{
				{StartOff: 0, EndOff: 28, NameIdx: 0, CallFileIdx: 0, CallLine: 10, ParentIdx: -1},
			},
		},
		{
			GoName: "example.com/engine.Other",
			FnSize: 32,
			Files:  files[:1],
			Lines:  []LineEntry{{PCOff: 0, FileIdx: 0, Line: 42}},
		},
	}

	batch := EncodeCompactBatch(funcs)
	if batch.Pool.Root != "/workspace/project" {
		t.Fatalf("Pool.Root = %q, want %q", batch.Pool.Root, "/workspace/project")
	}
	if _, ok := batch.Pool.lookup("example.com/engine.(*RareA)"); ok {
		t.Fatalf("single-use receiver prefix example.com/engine.(*RareA) should not enter CGU pool")
	}
	if _, ok := batch.Pool.lookup("example.com/engine"); !ok {
		t.Fatalf("shared package prefix example.com/engine should enter CGU pool")
	}

	payOffs, img := buildCompactVMImage(t, batch)
	const baseVA uint64 = 0x200000
	readAtVM := func(addr uint64) ([]byte, bool) {
		if addr < baseVA || addr-baseVA >= uint64(len(img)) {
			return nil, false
		}
		return img[addr-baseVA:], true
	}
	validatedPools := make(map[uint64]uint64)
	for i, f := range funcs {
		cp := batch.Payloads[i]
		if err := ValidateCompactPayload(img, payOffs[i], uint64(len(cp.Bytes)), cp.Flags, validatedPools); err != nil {
			t.Fatalf("func[%d] ValidateCompactPayload: %v", i, err)
		}
		got, err := DecodeCompactPayload(baseVA+payOffs[i], img[payOffs[i]:], cp.Flags, readAtVM)
		if err != nil {
			t.Fatalf("func[%d] DecodeCompactPayload: %v", i, err)
		}
		want, _, err := DecodePayload(EncodePayload(f))
		if err != nil {
			t.Fatalf("func[%d] DecodePayload(v1): %v", i, err)
		}
		tblGot := &SymbolTable{Entries: []SymbolEntry{{LinkedPC: 0x1000, FnSize: f.FnSize, Flags: cp.Flags, Payload: got}}}
		tblWant := &SymbolTable{Entries: []SymbolEntry{{LinkedPC: 0x1000, FnSize: f.FnSize, Flags: f.Flags, Payload: want}}}
		for _, off := range []uint32{0, 4, 8, 12, 20, 5000, 6000, 6004, 6068, 6140, 9996, 10000} {
			if off >= f.FnSize {
				continue
			}
			gf := tblGot.Resolve(0x1000 + uint64(off))
			wf := tblWant.Resolve(0x1000 + uint64(off))
			if len(gf) != len(wf) {
				t.Fatalf("func[%d] off=%d frames=%d want %d", i, off, len(gf), len(wf))
			}
			for k := range gf {
				if gf[k] != wf[k] {
					t.Fatalf("func[%d] off=%d frame[%d]=%+v want %+v", i, off, k, gf[k], wf[k])
				}
			}
		}
	}
}
