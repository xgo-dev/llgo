package objpcln

import "math/bits"

// Canonical compact PCLN v4 constants, static 127-token dictionary, and 8
// canonical Huffman tables (kept in exact byte-for-byte lockstep with
// internal/runtime/overlay/_files/runtime/pclntab_tables.go).
const (
	compactHdrHasPool    byte = 1 << 0 // int32 poolRel follows at payload+1..+4
	compactHdrNamePfx    byte = 1 << 1 // name starts with pool prefix/shared index
	compactHdrHasInl     byte = 1 << 2 // bit 2 (0x04) kept for callers_fp fast check
	compactHdrHasLines   byte = 1 << 3 // line bitstream present
	compactHdrSingleLine byte = 1 << 4 // single line at pc=0, file=0
	compactHdrFileShift       = 5      // bits 5..6: 0,1,2 direct; 3 = ULEB128 follows
	compactHdrNameShared byte = 1 << 7 // when NamePfx: full name is pool entry (no rest)

	compactPoolFlagWide byte = 1 << 0 // uint32 block offsets instead of uint16
	compactPoolFlagV4   byte = 1 << 1 // v4 32-entry restart blocks + v4 static dictionary
	compactPoolBlockSz       = 32

	// Factored line opcodes (36 symbols):
	//   0..15:  exact steps 1..16 (+ LineDelta)
	//   16..25: 17 + bucket10(op - 16) steps (+ LineDelta)
	//   26:     END
	//   27:     SWAP_ALT
	//   28..34: SET_FILE 0..6
	//   35:     SET_FILE_N (+ QSmall(file - 7))
	compactLineStepDirectMax = 16
	compactLineStepMax       = 26
	compactLineEnd           = 26
	compactLineSwapAlt       = 27
	compactLineSetFile0      = 28
	compactLineSetFileN      = 35

	// LineDelta symbols (44 symbols):
	//   0..23:  exact -8..+15
	//   24..33: +16 + bucket10(sym - 24)
	//   34..43: -9  - bucket10(sym - 34)
	compactDeltaExactMin  = -8
	compactDeltaExactMax  = 15
	compactDeltaPosBase   = 24
	compactDeltaNegBase   = 34
	compactDeltaSyms      = 44
	compactLineOpSyms     = 36
	compactNodeSyms       = 12
	compactRngSyms        = 10
	compactGapDirectMax   = 6
	compactGapSyms        = 16
	compactRlenDirectMax  = 16
	compactRlenSyms       = 26
	compactBucketEG0Sym   = 9
	compactBucketEG0Base  = 1022
	compactLastLineCacheN = 32
)

var (
	compactQBase = [16]uint64{0, 1, 2, 3, 4, 5, 6, 7, 8, 10, 14, 22, 38, 70, 134, 262}
	compactQBits = [16]uint8{0, 0, 0, 0, 0, 0, 0, 0, 1, 2, 3, 4, 5, 6, 7, 0}
)

const pclnDictData = "internal/.goinergithub.com.functereTypeoralontrFunccrypto/meitareadetledeloenanfips140at.(*UnwunckstErrti).cohttpasInrtmpicReapctriedyncolseueFieldshrochceuildtypesufiadLogsSizeKeyNewliAddveutgoislaakeraEnStabecCoNumgeosBy[[]64UnokupgcAppss(*ExhodDeg/igto//ffexSymfmt256llnt.STofanewipscIsemPogi.eqdibyNaksDispcrypulSuNo"

const pclnDictOffLE = "\x00\x00\x09\x00\x0c\x00\x0e\x00\x10\x00\x1a\x00\x1f\x00!\x00#\x00'\x00)\x00+\x00-\x00/\x003\x00:\x00<\x00>\x00@\x00C\x00E\x00G\x00I\x00K\x00M\x00O\x00V\x00X\x00[\x00^\x00`\x00b\x00d\x00g\x00i\x00k\x00m\x00q\x00s\x00u\x00w\x00y\x00{\x00}\x00\x7f\x00\x81\x00\x83\x00\x85\x00\x88\x00\x8a\x00\x8c\x00\x8e\x00\x93\x00\x95\x00\x97\x00\x99\x00\x9b\x00\x9f\x00\xa3\x00\xa5\x00\xa7\x00\xa9\x00\xab\x00\xad\x00\xb1\x00\xb4\x00\xb7\x00\xb9\x00\xbc\x00\xbe\x00\xc0\x00\xc2\x00\xc4\x00\xc6\x00\xc9\x00\xcb\x00\xcd\x00\xcf\x00\xd1\x00\xd3\x00\xd5\x00\xd8\x00\xda\x00\xdc\x00\xde\x00\xe1\x00\xe3\x00\xe5\x00\xe9\x00\xeb\x00\xee\x00\xf0\x00\xf2\x00\xf4\x00\xf7\x00\xf9\x00\xfb\x00\xfd\x00\xff\x00\x01\x01\x03\x01\x05\x01\x08\x01\x0b\x01\x0e\x01\x10\x01\x12\x01\x14\x01\x16\x01\x18\x01\x1b\x01\x1d\x01\x1f\x01!\x01#\x01%\x01'\x01*\x01,\x01.\x010\x012\x014\x016\x01:\x01<\x01>\x01@\x01"

const pclnHuffLineCnt = "\x00\x00\x00\x01\x05\x0d\x08\x02\x03\x01\x01\x02"
const pclnHuffLineSym = "\x1b\x11\x12\x13\x14\x1a\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x10\x1d\x0b\x0c\x0d\x0e\x0f\x15\x1c\x1e\x1f \x16!#\x22\x17\x18\x19"

const pclnHuffDeltaCnt = "\x00\x00\x01\x00\x04\x04\x10\x0d\x06"
const pclnHuffDeltaSym = "\x09\x08\x0a\x0b\x0c\x0d\x1c\x1d\x1e\x07\x0e\x0f\x10\x11\x18\x19\x1a\x1b\x1f#$%&'(\x02\x03\x04\x05\x06\x12\x13\x14\x15\x16 \x22)\x00\x01\x17!*+"

const pclnHuffNodeCnt = "\x00\x01\x00\x02\x03\x01\x01\x01\x01\x02"
const pclnHuffNodeSym = "\x03\x02\x0a\x08\x09\x0b\x05\x07\x01\x06\x00\x04"

const pclnHuffRngCnt = "\x00\x00\x02\x03\x01\x01\x01\x02"
const pclnHuffRngSym = "\x03\x09\x01\x04\x08\x02\x05\x07\x00\x06"

const pclnHuffGapCnt = "\x00\x00\x00\x04\x06\x03\x01\x02"
const pclnHuffGapSym = "\x01\x08\x09\x0a\x00\x02\x06\x07\x0b\x0c\x03\x04\x05\x0d\x0e\x0f"

const pclnHuffRlenCnt = "\x00\x00\x00\x05\x02\x03\x08\x03\x01\x01\x01\x02"
const pclnHuffRlenSym = "\x01\x02\x03\x04\x05\x00\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x10\x11\x12\x13\x0e\x0f\x14\x15\x16\x17\x18\x19"

const pclnHuffQSmallCnt = "\x00\x00\x00\x03\x09\x01\x01\x02"
const pclnHuffQSmallSym = "\x01\x02\x03\x00\x04\x05\x06\x08\x09\x0a\x0b\x0c\x07\x0d\x0e\x0f"

const pclnHuffQWideCnt = "\x00\x01\x01\x01\x01\x01\x00\x02\x00\x07\x02"
const pclnHuffQWideSym = "\x0f\x0e\x0d\x0c\x0b\x09\x0a\x00\x01\x02\x03\x04\x07\x08\x05\x06"

type huffCode struct {
	code uint16
	bits uint8
}

var (
	compactDictMap    map[string]byte
	compactDictMaxLen int

	huffEncLine   []huffCode
	huffEncDelta  []huffCode
	huffEncNode   []huffCode
	huffEncRng    []huffCode
	huffEncGap    []huffCode
	huffEncRlen   []huffCode
	huffEncQSmall []huffCode
	huffEncQWide  []huffCode
)

func dictOffAt(idx int) int {
	return int(pclnDictOffLE[idx*2]) | int(pclnDictOffLE[idx*2+1])<<8
}

func buildCanonicalEncoder(cnt, sym string, nSyms int) []huffCode {
	out := make([]huffCode, nSyms)
	code := uint32(0)
	idx := 0
	for length := 1; length < len(cnt); length++ {
		c := int(cnt[length])
		for range c {
			s := int(sym[idx])
			out[s] = huffCode{code: uint16(code), bits: uint8(length)}
			code++
			idx++
		}
		code <<= 1
	}
	return out
}

func init() {
	compactDictMap = make(map[string]byte, 127)
	for i := range 127 {
		tok := pclnDictData[dictOffAt(i):dictOffAt(i+1)]
		compactDictMap[tok] = byte(0x80 + i)
		if len(tok) > compactDictMaxLen {
			compactDictMaxLen = len(tok)
		}
	}
	huffEncLine = buildCanonicalEncoder(pclnHuffLineCnt, pclnHuffLineSym, compactLineOpSyms)
	huffEncDelta = buildCanonicalEncoder(pclnHuffDeltaCnt, pclnHuffDeltaSym, compactDeltaSyms)
	huffEncNode = buildCanonicalEncoder(pclnHuffNodeCnt, pclnHuffNodeSym, compactNodeSyms)
	huffEncRng = buildCanonicalEncoder(pclnHuffRngCnt, pclnHuffRngSym, compactRngSyms)
	huffEncGap = buildCanonicalEncoder(pclnHuffGapCnt, pclnHuffGapSym, compactGapSyms)
	huffEncRlen = buildCanonicalEncoder(pclnHuffRlenCnt, pclnHuffRlenSym, compactRlenSyms)
	huffEncQSmall = buildCanonicalEncoder(pclnHuffQSmallCnt, pclnHuffQSmallSym, 16)
	huffEncQWide = buildCanonicalEncoder(pclnHuffQWideCnt, pclnHuffQWideSym, 16)
}

// encodeCompactDict encodes s using the 127-token static dictionary with exact
// dynamic programming so output length is strictly minimal. Bytes >= 0x80 are
// escaped via 0xff + raw byte.
func encodeCompactDict(dst []byte, s string) []byte {
	n := len(s)
	if n == 0 {
		return dst
	}
	cost := make([]int, n+1)
	step := make([]uint8, n)
	tokB := make([]byte, n)
	for i := n - 1; i >= 0; i-- {
		c := 1
		if s[i] >= 0x80 {
			c = 2
		}
		best := c + cost[i+1]
		bestL := uint8(1)
		var bestT byte
		lim := min(compactDictMaxLen, n-i)
		for l := 2; l <= lim; l++ {
			if code, ok := compactDictMap[s[i:i+l]]; ok {
				if cand := 1 + cost[i+l]; cand < best {
					best = cand
					bestL = uint8(l)
					bestT = code
				}
			}
		}
		cost[i] = best
		step[i] = bestL
		tokB[i] = bestT
	}
	for i := 0; i < n; {
		l := int(step[i])
		if l > 1 {
			dst = append(dst, tokB[i])
			i += l
		} else {
			b := s[i]
			if b >= 0x80 {
				dst = append(dst, 0xff, b)
			} else {
				dst = append(dst, b)
			}
			i++
		}
	}
	return dst
}

func decodeCompactDict(dst []byte, raw []byte) ([]byte, bool) {
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b < 0x80 {
			dst = append(dst, b)
		} else if b == 0xff {
			if i+1 >= len(raw) {
				return dst, false
			}
			i++
			dst = append(dst, raw[i])
		} else {
			idx := int(b - 0x80)
			dst = append(dst, pclnDictData[dictOffAt(idx):dictOffAt(idx+1)]...)
		}
	}
	return dst, true
}

type compactBitWriter struct {
	buf   []byte
	cur   byte
	nbits uint8
}

func (w *compactBitWriter) writeBit(bit uint64) {
	w.cur |= byte((bit & 1) << w.nbits)
	w.nbits++
	if w.nbits == 8 {
		w.buf = append(w.buf, w.cur)
		w.cur = 0
		w.nbits = 0
	}
}

func (w *compactBitWriter) writeBits(val uint64, n uint8) {
	for i := range n {
		w.writeBit((val >> i) & 1)
	}
}

func (w *compactBitWriter) writeHuff(tab []huffCode, sym int) {
	hc := tab[sym]
	for i := int(hc.bits) - 1; i >= 0; i-- {
		w.writeBit(uint64(hc.code>>uint(i)) & 1)
	}
}

func (w *compactBitWriter) writeEG0(v uint64) {
	x := v + 1
	b := uint8(bits.Len64(x) - 1)
	for range b {
		w.writeBit(0)
	}
	w.writeBit(1)
	w.writeBits(x, b)
}

func (w *compactBitWriter) writeQuant(tab []huffCode, v uint64) {
	if v < 8 {
		w.writeHuff(tab, int(v))
		return
	}
	for s := 8; s < 15; s++ {
		if v < compactQBase[s+1] {
			w.writeHuff(tab, s)
			w.writeBits(v-compactQBase[s], compactQBits[s])
			return
		}
	}
	w.writeHuff(tab, 15)
	w.writeEG0(v - 262)
}

func (w *compactBitWriter) writeBucket10(tab []huffCode, symBase int, v uint64) {
	for k := range compactBucketEG0Sym {
		lim := (uint64(1) << (k + 2)) - 2
		if v < lim {
			base := (uint64(1) << (k + 1)) - 2
			w.writeHuff(tab, symBase+k)
			w.writeBits(v-base, uint8(k+1))
			return
		}
	}
	w.writeHuff(tab, symBase+compactBucketEG0Sym)
	w.writeEG0(v - compactBucketEG0Base)
}

func (w *compactBitWriter) writeLineDelta(ld int64) {
	if ld >= compactDeltaExactMin && ld <= compactDeltaExactMax {
		w.writeHuff(huffEncDelta, int(ld-compactDeltaExactMin))
		return
	}
	if ld > compactDeltaExactMax {
		w.writeBucket10(huffEncDelta, compactDeltaPosBase, uint64(ld-(compactDeltaExactMax+1)))
		return
	}
	w.writeBucket10(huffEncDelta, compactDeltaNegBase, uint64((compactDeltaExactMin-1)-ld))
}

func (w *compactBitWriter) flush() []byte {
	if w.nbits > 0 {
		w.buf = append(w.buf, w.cur)
		w.cur = 0
		w.nbits = 0
	}
	return w.buf
}

type compactBitReader struct {
	raw   []byte
	pos   int
	cur   byte
	avail uint8
	err   bool
}

func (r *compactBitReader) readBit() uint64 {
	if r.avail == 0 {
		if r.pos >= len(r.raw) {
			r.err = true
			return 0
		}
		r.cur = r.raw[r.pos]
		r.pos++
		r.avail = 8
	}
	b := uint64(r.cur & 1)
	r.cur >>= 1
	r.avail--
	return b
}

func (r *compactBitReader) readBits(n uint8) uint64 {
	var v uint64
	for i := range n {
		v |= r.readBit() << i
	}
	return v
}

func (r *compactBitReader) readHuff(cnt, sym string) int {
	var code, first, idx uint32
	for length := 1; length < len(cnt); length++ {
		code = (code << 1) | uint32(r.readBit())
		if r.err {
			return 0
		}
		c := uint32(cnt[length])
		if code < first+c {
			return int(sym[idx+(code-first)])
		}
		idx += c
		first = (first + c) << 1
	}
	r.err = true
	return 0
}

func (r *compactBitReader) readEG0() uint64 {
	var b uint8
	for r.readBit() == 0 {
		if r.err || b >= 62 {
			r.err = true
			return 0
		}
		b++
	}
	if r.err {
		return 0
	}
	return ((uint64(1) << b) | r.readBits(b)) - 1
}

func (r *compactBitReader) readQuant(cnt, sym string) uint64 {
	s := r.readHuff(cnt, sym)
	if r.err {
		return 0
	}
	if s < 8 {
		return uint64(s)
	}
	if s < 15 {
		return compactQBase[s] + r.readBits(compactQBits[s])
	}
	return 262 + r.readEG0()
}

func (r *compactBitReader) readBucket10(k int) uint64 {
	if k < compactBucketEG0Sym {
		return ((uint64(1) << (k + 1)) - 2) + r.readBits(uint8(k+1))
	}
	return compactBucketEG0Base + r.readEG0()
}

func (r *compactBitReader) readLineDelta() int64 {
	s := r.readHuff(pclnHuffDeltaCnt, pclnHuffDeltaSym)
	if r.err {
		return 0
	}
	if s < compactDeltaPosBase {
		return int64(s) + compactDeltaExactMin
	}
	if s < compactDeltaNegBase {
		return (compactDeltaExactMax + 1) + int64(r.readBucket10(s-compactDeltaPosBase))
	}
	return (compactDeltaExactMin - 1) - int64(r.readBucket10(s-compactDeltaNegBase))
}
