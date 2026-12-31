package objpcln

import "math/bits"

// Canonical compact PCLN v3 constants, static 127-token dictionary, and 5
// canonical Huffman tables (kept in exact byte-for-byte lockstep with
// internal/runtime/overlay/_files/runtime/pclntab_decode.go).
const (
	compactHdrHasPool    byte = 1 << 0 // int32 poolRel follows at payload+1..+4
	compactHdrNamePfx    byte = 1 << 1 // name starts with pool prefix/shared index
	compactHdrHasInl     byte = 1 << 2 // bit 2 (0x04) kept for callers_fp fast check
	compactHdrHasLines   byte = 1 << 3 // line bitstream present
	compactHdrSingleLine byte = 1 << 4 // single line at pc=0, file=0
	compactHdrFileShift       = 5      // bits 5..6: 0,1,2 direct; 3 = ULEB128 follows
	compactHdrNameShared byte = 1 << 7 // when NamePfx: full name is pool entry (no rest)

	compactPoolFlagWide byte = 1 << 0 // uint32 block offsets instead of uint16
	compactPoolBlockSz       = 16

	compactLineFastMax  = 168 // 12 steps (1..12) * 14 line deltas (-4..+9)
	compactLineEnd      = 168
	compactLineSwapAlt  = 169
	compactLineSetFile0 = 170 // 170..176 => file 0..6
	compactLineSetFileN = 177 // + QSmall(file - 7)
	compactLineStepEsc  = 178 // + QSmall(steps - 1) + QWide(zigzag(ld))

	compactRngFastMax = 120 // 5 nidModes * 4 gaps (0..3) * 6 lens (1..6)
)

var (
	compactQBase = [16]uint64{0, 1, 2, 3, 4, 5, 6, 7, 8, 10, 14, 22, 38, 70, 134, 262}
	compactQBits = [16]uint8{0, 0, 0, 0, 0, 0, 0, 0, 1, 2, 3, 4, 5, 6, 7, 0}
)

const pclnDictData = "teinal.(untime.(*terypinteretnalinternalinternal/totimerecrcrypcryptortr" +
	"uncrypto/lenetruntimeeronhttphttporfiannet/enadartrthpsRenet/httpctolsed" +
	"eli14ingfips140fips140atelompfips140/lectypeisrttirtti.riConflectxtshref" +
	"lectckuncgomatextceroTypecoittringueReadUnConnabsynet/http/unklateostext" +
	"/endritehttp2atrtti.thrtti.thunkrtti.thunk.(lsintratlsarsefuncmplatestin" +
	"d.gorrErrIntemplateedparseangcrypto/tlsigkech.func$reollutValWrite/gUnw"

const pclnDictOffLE = "\x00\x00\x02\x00\x04\x00\x06\x00\x08\x00\x0a\x00\x0c\x00\x0e\x00\x11\x00" +
	"\x14\x00\x16\x00\x1b\x00\x1d\x00 \x00(\x001\x003\x007\x009\x00;\x00?\x00" +
	"E\x00G\x00J\x00Q\x00S\x00V\x00]\x00_\x00a\x00c\x00e\x00i\x00k\x00m\x00o" +
	"\x00s\x00u\x00w\x00y\x00{\x00}\x00\x7f\x00\x81\x00\x89\x00\x8b\x00\x8d" +
	"\x00\x8f\x00\x91\x00\x93\x00\x95\x00\x98\x00\x9c\x00\x9f\x00\xa6\x00\xa9" +
	"\x00\xab\x00\xad\x00\xb5\x00\xb9\x00\xbc\x00\xbe\x00\xc2\x00\xc7\x00\xc9" +
	"\x00\xcc\x00\xd1\x00\xd3\x00\xd5\x00\xdc\x00\xde\x00\xe1\x00\xe3\x00\xe5" +
	"\x00\xe9\x00\xeb\x00\xed\x00\xf1\x00\xf3\x00\xf5\x00\xfa\x00\xfc\x00\x00" +
	"\x01\x02\x01\x06\x01\x08\x01\x0a\x01\x13\x01\x16\x01\x1a\x01\x1c\x01!" +
	"\x01$\x01(\x01-\x01/\x016\x01@\x01L\x01N\x01Q\x01S\x01V\x01Z\x01^\x01d" +
	"\x01f\x01i\x01l\x01n\x01q\x01s\x01{\x01}\x01\x82\x01\x85\x01\x8f\x01\x91" +
	"\x01\x93\x01\x95\x01\x9a\x01\x9d\x01\xa0\x01\xa2\x01\xa5\x01\xaa\x01\xac" +
	"\x01\xaf\x01"

const pclnHuffLineCnt = "\x00\x00\x01\x01\x01\x04\x09\x09\x1a\x1d):"

const pclnHuffLineSym = "\xb2\xa9\xa8\x05\x13!\xab\x07\x14\x22/=K\xaa\xac\xad\x03\x06\x15#0>Yg" +
	"\xae\x02\x04\x11\x12\x16\x1f $.123?@LMNZ[hu\x83\x91\x9f\xaf\xb1\x08\x09" +
	"\x0f\x10\x17\x18\x1e%&-4:<ABIJX\x5cfijvw\x84\x85\x92\xa0\xb0\x00\x01\x0a" +
	"\x0d\x0e\x19\x1c\x1d'(*+,589;CDGHOPQTV]^kltxy\x82\x86\x93\x94\x95\xa1" +
	"\xa2\xa3\x0b\x0c\x1a\x1b)67EFRSUW_`abcdemnopqrsz{|}~\x7f\x80\x81\x87\x88" +
	"\x89\x8a\x8b\x8c\x8d\x8e\x8f\x90\x96\x97\x98\x99\x9a\x9b\x9c\x9d\x9e\xa4" +
	"\xa5\xa6\xa7"

const pclnHuffNodeCnt = "\x00\x01\x01\x01\x01\x02\x00"

const pclnHuffNodeSym = "\x01\x05\x04\x02\x00\x03"

const pclnHuffRngCnt = "\x00\x00\x01\x02\x00\x03\x08\x13\x11\x13\x044"

const pclnHuffRngSym = "yx|\x06\x07z\x08\x0c\x0d\x0e\x180`{\x09\x0a\x0b\x0f\x13\x14\x19\x1a\x1b" +
	"\x1e12Habcfgs\x10\x11\x12\x15\x1f $&*+3Idhlmr\x16\x17\x1c\x1d!%,456<=JTe" +
	"ijnt'7Kp\x00\x01\x02\x03\x04\x05\x22#()-./89:;>?@ABCDEFGLMNOPQRSUVWXYZ[" +
	"\x5c]^_koquvw"

const pclnHuffQSmallCnt = "\x00\x00\x00\x04\x07\x01\x01\x01\x02"

const pclnHuffQSmallSym = "\x00\x01\x02\x0a\x03\x04\x05\x06\x08\x09\x0b\x07\x0c\x0d\x0e\x0f"

const pclnHuffQWideCnt = "\x00\x00\x01\x02\x06\x03\x00\x04\x00"

const pclnHuffQWideSym = "\x0f\x0b\x0c\x02\x08\x09\x0a\x0d\x0e\x00\x04\x06\x01\x03\x05\x07"

type huffCode struct {
	code uint16
	bits uint8
}

var (
	compactDictMap    map[string]byte
	compactDictMaxLen int

	huffEncLine   []huffCode
	huffEncNode   []huffCode
	huffEncRng    []huffCode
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
	huffEncLine = buildCanonicalEncoder(pclnHuffLineCnt, pclnHuffLineSym, 179)
	huffEncNode = buildCanonicalEncoder(pclnHuffNodeCnt, pclnHuffNodeSym, 6)
	huffEncRng = buildCanonicalEncoder(pclnHuffRngCnt, pclnHuffRngSym, 125)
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
