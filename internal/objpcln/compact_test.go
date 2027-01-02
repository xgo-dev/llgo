package objpcln

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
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
	allFlags := FlagSkip | FlagMainEntry | FlagCompact | FlagPCShift2 | FlagWrapper | FlagCoroBoundary | FlagOutline | FlagCompactV4
	for _, tc := range []struct {
		fnSize, flags   uint32
		wantSz, wantFlg uint32
	}{
		{0, 0, 0, 0},
		{16, FlagCompact | FlagCompactV4 | FlagWrapper, 16, FlagCompact | FlagCompactV4 | FlagWrapper},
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

func buildLegacyV3PoolBytes(root string, entries []string) []byte {
	var dataBuf []byte
	var prev string
	numBlocks := (len(entries) + v3PoolBlockSz - 1) / v3PoolBlockSz
	blockOffs := make([]uint32, numBlocks)
	for i, s := range entries {
		if i%v3PoolBlockSz == 0 {
			blockOffs[i/v3PoolBlockSz] = uint32(len(dataBuf))
			dataBuf = appendULEB128(dataBuf, uint64(len(s)))
			dataBuf = append(dataBuf, s...)
		} else {
			lcp := 0
			lim := min(len(prev), len(s), 255)
			for lcp < lim && prev[lcp] == s[lcp] {
				lcp++
			}
			tail := s[lcp:]
			dataBuf = append(dataBuf, byte(lcp))
			dataBuf = appendULEB128(dataBuf, uint64(len(tail)))
			dataBuf = append(dataBuf, tail...)
		}
		prev = s
	}
	var buf []byte
	buf = append(buf, 0, 0, 0, 0) // rootRel placeholder
	buf = append(buf, 0)          // v3 flags: compactPoolFlagV4 == 0
	buf = appendULEB128(buf, uint64(len(entries)))
	if numBlocks > 1 {
		var u16 [2]byte
		for b := 1; b < numBlocks; b++ {
			binary.LittleEndian.PutUint16(u16[:], uint16(blockOffs[b]))
			buf = append(buf, u16[:]...)
		}
	}
	buf = append(buf, dataBuf...)
	return buf
}

func TestCompactLegacyV3AndV4Compatibility(t *testing.T) {
	// Build a genuine legacy v3 pool (flags=0, 16-entry block size, literal ASCII
	// dict bytes) and a genuine v3 payload (FlagCompact|FlagPCShift2 without
	// FlagCompactV4), alongside a v4 batch for the exact same FuncRecord, and
	// verify DecodeCompactPoolStrings, ValidateCompactPool, ValidateCompactPayload,
	// DecodeCompactPayload, ParseAndVerifyExternalPCLN, and LoadExternalSymbolTable
	// decode BOTH identically while rejecting mismatched v3/v4 combinations.
	rec := &FuncRecord{
		GoName:   "net/http.(*Client).Do",
		FnSize:   40,
		Files:    []string{"/opt/go/src/net/http/client.go", "/opt/go/src/net/http/transport.go"},
		InlNames: []string{"net/http.(*Client).do"},
		Lines: []LineEntry{
			{PCOff: 0, FileIdx: 0, Line: 100},
			{PCOff: 8, FileIdx: 0, Line: 102},
			{PCOff: 16, FileIdx: 1, Line: 50},
			{PCOff: 24, FileIdx: 0, Line: 105},
		},
		InlRanges: []InlinedSite{
			{StartOff: 8, EndOff: 24, NameIdx: 0, CallFileIdx: 0, CallLine: 101, ParentIdx: -1},
		},
	}

	root := "/opt/go/src"
	// Sorted v3 pool entries (17 entries -> exercises 16-entry v3 block restart).
	v3Entries := make([]string, 0, 18)
	v3Entries = append(v3Entries, "\x01net/http/client.go", "\x01net/http/transport.go")
	for i := range 14 {
		v3Entries = append(v3Entries, fmt.Sprintf("aaa/pad%02d", i))
	}
	v3Entries = append(v3Entries, "net/http.(*Client)", "net/http.(*Client).do")
	// Entries are already in sorted ASCII order (\x01 < 'a' < 'n').
	poolBytesV3 := buildLegacyV3PoolBytes(root, v3Entries)

	gotPoolStrs, err := DecodeCompactPoolStrings(poolBytesV3, append([]byte(root), 0))
	if err != nil {
		t.Fatalf("DecodeCompactPoolStrings(v3): %v", err)
	}
	if gotPoolStrs[0] != rec.Files[0] || gotPoolStrs[1] != rec.Files[1] || gotPoolStrs[16] != "net/http.(*Client)" {
		t.Fatalf("unexpected v3 decoded pool entries: [0]=%q [1]=%q [16]=%q", gotPoolStrs[0], gotPoolStrs[1], gotPoolStrs[16])
	}

	// Encode legacy v3 payload for rec:
	//   hdr: hasPool | namePfx | hasInl | hasLines | fileCount=2
	hLineV3 := buildCanonicalEncoder(pclnHuffLineCntV3, pclnHuffLineSymV3, len(pclnHuffLineSymV3))
	hNodeV3 := buildCanonicalEncoder(pclnHuffNodeCntV3, pclnHuffNodeSymV3, len(pclnHuffNodeSymV3))
	hRngV3 := buildCanonicalEncoder(pclnHuffRngCntV3, pclnHuffRngSymV3, len(pclnHuffRngSymV3))
	hSmallV3 := buildCanonicalEncoder(pclnHuffQSmallCntV3, pclnHuffQSmallSymV3, 16)
	hWideV3 := buildCanonicalEncoder(pclnHuffQWideCntV3, pclnHuffQWideSymV3, 16)

	var payV3 []byte
	hdrV3 := compactHdrHasPool | compactHdrNamePfx | compactHdrHasInl | compactHdrHasLines | (2 << compactHdrFileShift)
	payV3 = append(payV3, hdrV3, 0, 0, 0, 0) // poolRel placeholder at offset 1..4
	payV3 = appendULEB128(payV3, 16)         // prefix pool idx: "net/http.(*Client)"
	payV3 = appendULEB128(payV3, 2)          // suffix len("Do")
	payV3 = append(payV3, "Do"...)
	payV3 = appendULEB128(payV3, 0) // file 0
	payV3 = appendULEB128(payV3, 1) // file 1
	// Legacy v3 inline names: plain count (no allPool bit) + tag = idx<<1.
	payV3 = appendULEB128(payV3, 1)
	payV3 = appendULEB128(payV3, 17<<1) // "net/http.(*Client).do"

	var bw compactBitWriter
	bw.writeBit(0)                    // PCOff == 0
	bw.writeQuant(hWideV3, 100)       // line 100
	bw.writeQuant(hSmallV3, 0)        // initial file 0 (numFiles > 1 in v3)
	bw.writeHuff(hLineV3, (2-1)*14+6) // steps=2 (8>>2), ld=+2 (+2+4=6) -> pc=8, line=102
	bw.writeHuff(hLineV3, v3LineSetFile0+1)
	bw.writeHuff(hLineV3, v3LineStepEsc)
	bw.writeQuant(hSmallV3, 2-1)             // steps=2 -> pc=16
	bw.writeQuant(hWideV3, zigzagEncode(50)) // ld=+50 (from cached 0) -> line=50
	bw.writeHuff(hLineV3, v3LineSwapAlt)     // swap back to file 0 (line=102)
	bw.writeHuff(hLineV3, (2-1)*14+(3+4))    // steps=2, ld=+3 -> pc=24, line=105
	bw.writeHuff(hLineV3, v3LineEnd)
	// Legacy v3 inline nodes: 1 node (parent=-1, sameFile=1 -> tag=1, nameIdx=0, ld=+1).
	bw.writeQuant(hSmallV3, 1)
	bw.writeHuff(hNodeV3, 1)
	bw.writeQuant(hSmallV3, 0)
	bw.writeQuant(hWideV3, zigzagEncode(1)) // callLine = 100 + 1 = 101
	// Legacy v3 inline ranges: 1 range (nm=1, gap=2 (8>>2), rlen=4 (16>>2)).
	bw.writeQuant(hSmallV3, 1)
	bw.writeHuff(hRngV3, 1*24+2*6+(4-1))
	payV3 = append(payV3, bw.flush()...)

	// Assemble an external .pclntab sidecar with the legacy v3 payload (FlagCompact|FlagPCShift2).
	var payloadBuf bytes.Buffer
	payloadBuf.WriteString(root)
	payloadBuf.WriteByte(0)
	poolOff := int64(payloadBuf.Len())
	pCopy := append([]byte(nil), poolBytesV3...)
	binary.LittleEndian.PutUint32(pCopy[0:4], uint32(int32(0-poolOff)))
	payloadBuf.Write(pCopy)
	payOff := int64(payloadBuf.Len())
	payCopy := append([]byte(nil), payV3...)
	binary.LittleEndian.PutUint32(payCopy[1:5], uint32(int32(poolOff-(payOff+1))))
	payloadBuf.Write(payCopy)

	v3Flags := FlagCompact | FlagPCShift2
	binData := []byte("legacy-v3-binary-fixture")
	var hdr ExternalHeader
	copy(hdr.Magic[:], ExternalMagic)
	hdr.Version = ExternalVersion
	hdr.Flags = EncodeExternalFlagsWithFP("darwin", "arm64", 8, ExternalFPFileSHA256)
	hdr.Fingerprint = sha256.Sum256(binData)
	hdr.AnchorPC = 0x100001000
	hdr.EntryCount = 1
	hdr.PayloadBytes = uint32(payloadBuf.Len())
	ent := ExternalEntry{
		LinkedPC:      0x100002000,
		FnSize:        rec.FnSize,
		Flags:         v3Flags,
		PayloadOffset: uint32(payOff),
		PayloadLen:    uint32(len(payCopy)),
	}
	var hb bytes.Buffer
	_ = binary.Write(&hb, binary.LittleEndian, hdr)
	_ = binary.Write(&hb, binary.LittleEndian, ent)
	hb.Write(payloadBuf.Bytes())
	sum := sha256.Sum256(hb.Bytes())
	v3Sidecar := append(append([]byte(nil), hb.Bytes()...), sum[:]...)

	tmpDir := t.TempDir()
	binPath := filepath.Join(tmpDir, "v3-app")
	pclnPath := binPath + ".pclntab"
	if err := os.WriteFile(binPath, binData, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteExternalPCLN(pclnPath, v3Sidecar); err != nil {
		t.Fatal(err)
	}

	tblV3, err := LoadExternalSymbolTable(pclnPath, binPath)
	if err != nil {
		t.Fatalf("LoadExternalSymbolTable(v3): %v", err)
	}

	// Build v4 symbol table for the exact same FuncRecord and compare all PCs.
	batchV4 := EncodeCompactBatch([]*FuncRecord{rec})
	if batchV4.Payloads[0].Flags&FlagCompactV4 == 0 {
		t.Fatalf("v4 payload missing FlagCompactV4: %#x", batchV4.Payloads[0].Flags)
	}
	if batchV4.Pool.Bytes[4]&compactPoolFlagV4 == 0 {
		t.Fatalf("v4 pool missing compactPoolFlagV4: %#x", batchV4.Pool.Bytes[4])
	}
	payOffsV4, imgV4 := buildCompactVMImage(t, batchV4)
	readV4 := func(addr uint64) ([]byte, bool) {
		if addr >= uint64(len(imgV4)) {
			return nil, false
		}
		return imgV4[addr:], true
	}
	decV4, err := DecodeCompactPayload(payOffsV4[0], imgV4[payOffsV4[0]:], batchV4.Payloads[0].Flags, readV4)
	if err != nil {
		t.Fatalf("DecodeCompactPayload(v4): %v", err)
	}
	tblV4 := &SymbolTable{Entries: []SymbolEntry{{LinkedPC: 0x100002000, FnSize: rec.FnSize, Flags: batchV4.Payloads[0].Flags, Payload: decV4}}}

	for off := uint32(0); off < rec.FnSize; off += 4 {
		f3 := tblV3.Resolve(0x100002000 + uint64(off))
		f4 := tblV4.Resolve(0x100002000 + uint64(off))
		if len(f3) != len(f4) {
			t.Fatalf("off=%d: v3 frames=%+v != v4 frames=%+v", off, f3, f4)
		}
		for i := range f3 {
			if f3[i] != f4[i] {
				t.Fatalf("off=%d frame[%d]: v3=%+v != v4=%+v", off, i, f3[i], f4[i])
			}
		}
	}

	// Cross-version mismatch checks (including with pre-populated validatedPools cache):
	v3PayRegion := payloadBuf.Bytes()
	sharedCache := make(map[uint64]uint64)
	if err := ValidateCompactPayload(v3PayRegion, uint64(payOff), uint64(len(payCopy)), v3Flags, sharedCache); err != nil {
		t.Fatalf("ValidateCompactPayload(v3): %v", err)
	}
	if err := ValidateCompactPayload(v3PayRegion, uint64(payOff), uint64(len(payCopy)), v3Flags|FlagCompactV4, sharedCache); err == nil {
		t.Fatal("expected v4 payload flags against v3 pool to be rejected")
	}
	v4Cache := make(map[uint64]uint64)
	if err := ValidateCompactPayload(imgV4, payOffsV4[0], uint64(len(batchV4.Payloads[0].Bytes)), batchV4.Payloads[0].Flags, v4Cache); err != nil {
		t.Fatalf("ValidateCompactPayload(v4): %v", err)
	}
	if err := ValidateCompactPayload(imgV4, payOffsV4[0], uint64(len(batchV4.Payloads[0].Bytes)), batchV4.Payloads[0].Flags&^FlagCompactV4, v4Cache); err == nil {
		t.Fatal("expected v3 payload flags against v4 pool to be rejected")
	}
}

func TestCompactWindowsRootSharingAndLinearScoring(t *testing.T) {
	cases := []struct {
		name     string
		files    []string
		wantRoot string
	}{
		{
			name: "windows_go_src_with_spaces",
			files: []string{
				"C:/Program Files/Go/src/net/http/client.go",
				"C:/Program Files/Go/src/net/http/transport.go",
				"C:/Program Files/Go/src/runtime/proc.go",
			},
			wantRoot: "C:/Program Files/Go/src",
		},
		{
			name: "windows_short_drive_src",
			files: []string{
				"C:/go/src/fmt/print.go",
				"C:/go/src/fmt/format.go",
			},
			wantRoot: "C:/go/src",
		},
		{
			name: "windows_workspace_with_root_siblings",
			files: []string{
				"D:/work/repo/internal/engine/a.go",
				"D:/work/repo/main.go",
				"D:/work/repo/cli.go",
				"D:/work/repo/version.go",
				"C:/go/src/os/file.go",
			},
			wantRoot: "D:/work/repo",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lines := make([]LineEntry, len(tc.files))
			for i := range tc.files {
				lines[i] = LineEntry{PCOff: uint32(i * 4), FileIdx: uint32(i), Line: uint32(10 + i)}
			}
			rec := &FuncRecord{
				GoName: "example.com/win.Run",
				FnSize: uint32(len(tc.files)*4 + 8),
				Files:  tc.files,
				Lines:  lines,
			}
			batch := EncodeCompactBatch([]*FuncRecord{rec})
			if batch.Pool.Root != tc.wantRoot {
				t.Fatalf("Pool.Root = %q, want %q", batch.Pool.Root, tc.wantRoot)
			}
			payOffs, img := buildCompactVMImage(t, batch)
			readAt := func(addr uint64) ([]byte, bool) {
				if addr >= uint64(len(img)) {
					return nil, false
				}
				return img[addr:], true
			}
			got, err := DecodeCompactPayload(payOffs[0], img[payOffs[0]:], batch.Payloads[0].Flags, readAt)
			if err != nil {
				t.Fatalf("DecodeCompactPayload: %v", err)
			}
			if len(got.Files) != len(tc.files) {
				t.Fatalf("len(Files)=%d want %d", len(got.Files), len(tc.files))
			}
			for i, want := range tc.files {
				if got.Files[i] != want {
					t.Fatalf("Files[%d] = %q, want %q", i, got.Files[i], want)
				}
			}
		})
	}

	// Deterministic linear-pass tie-breaking across many distinct roots.
	many := make(map[string]struct{}, 600)
	for i := range 500 {
		many[fmt.Sprintf("C:/roots/r%03d/internal/pkg/file.go", i)] = struct{}{}
	}
	many["C:/roots/winner/internal/a.go"] = struct{}{}
	many["C:/roots/winner/internal/b.go"] = struct{}{}
	if got := pickCompactRoot(many); got != "C:/roots/winner" {
		t.Fatalf("pickCompactRoot(500 roots) = %q, want %q", got, "C:/roots/winner")
	}
}
