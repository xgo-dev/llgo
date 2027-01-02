package objpcln

import (
	"encoding/binary"
	"errors"
)

// Legacy compact PCLN v3 static tables and pool codec retained for host-side
// tooling (`llgo symbolize`, `internal/monitor`, `objpcln`) so existing v3
// embedded binaries and external `.pclntab` sidecars (FlagCompact without
// FlagCompactV4) decode cleanly alongside v4 artifacts.
const (
	v3PoolBlockSz       = 16
	v3LineFastMax       = 168
	v3LineEnd           = 168
	v3LineSwapAlt       = 169
	v3LineSetFile0      = 170
	v3LineSetFileN      = 177
	v3LineStepEsc       = 178
	v3RngFastMax        = 120
	v3LastLineCacheSize = 16
)

const pclnDictDataV3 = "teinal.(untime.(*terypinteretnalinternalinternal/totimerecrcrypcryptortr" +
	"uncrypto/lenetruntimeeronhttphttporfiannet/enadartrthpsRenet/httpctolsed" +
	"eli14ingfips140fips140atelompfips140/lectypeisrttirtti.riConflectxtshref" +
	"lectckuncgomatextceroTypecoittringueReadUnConnabsynet/http/unklateostext" +
	"/endritehttp2atrtti.thrtti.thunkrtti.thunk.(lsintratlsarsefuncmplatestin" +
	"d.gorrErrIntemplateedparseangcrypto/tlsigkech.func$reollutValWrite/gUnw"

const pclnDictOffLEV3 = "\x00\x00\x02\x00\x04\x00\x06\x00\x08\x00\x0a\x00\x0c\x00\x0e\x00\x11\x00" +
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

const pclnHuffLineCntV3 = "\x00\x00\x01\x01\x01\x04\x09\x09\x1a\x1d):"

const pclnHuffLineSymV3 = "\xb2\xa9\xa8\x05\x13!\xab\x07\x14\x22/=K\xaa\xac\xad\x03\x06\x15#0>Yg" +
	"\xae\x02\x04\x11\x12\x16\x1f $.123?@LMNZ[hu\x83\x91\x9f\xaf\xb1\x08\x09" +
	"\x0f\x10\x17\x18\x1e%&-4:<ABIJX\x5cfijvw\x84\x85\x92\xa0\xb0\x00\x01\x0a" +
	"\x0d\x0e\x19\x1c\x1d'(*+,589;CDGHOPQTV]^kltxy\x82\x86\x93\x94\x95\xa1" +
	"\xa2\xa3\x0b\x0c\x1a\x1b)67EFRSUW_`abcdemnopqrsz{|}~\x7f\x80\x81\x87\x88" +
	"\x89\x8a\x8b\x8c\x8d\x8e\x8f\x90\x96\x97\x98\x99\x9a\x9b\x9c\x9d\x9e\xa4" +
	"\xa5\xa6\xa7"

const pclnHuffNodeCntV3 = "\x00\x01\x01\x01\x01\x02\x00"
const pclnHuffNodeSymV3 = "\x01\x05\x04\x02\x00\x03"

const pclnHuffRngCntV3 = "\x00\x00\x01\x02\x00\x03\x08\x13\x11\x13\x044"

const pclnHuffRngSymV3 = "yx|\x06\x07z\x08\x0c\x0d\x0e\x180`{\x09\x0a\x0b\x0f\x13\x14\x19\x1a\x1b" +
	"\x1e12Habcfgs\x10\x11\x12\x15\x1f $&*+3Idhlmr\x16\x17\x1c\x1d!%,456<=JTe" +
	"ijnt'7Kp\x00\x01\x02\x03\x04\x05\x22#()-./89:;>?@ABCDEFGLMNOPQRSUVWXYZ[" +
	"\x5c]^_koquvw"

const pclnHuffQSmallCntV3 = "\x00\x00\x00\x04\x07\x01\x01\x01\x02"
const pclnHuffQSmallSymV3 = "\x00\x01\x02\x0a\x03\x04\x05\x06\x08\x09\x0b\x07\x0c\x0d\x0e\x0f"

const pclnHuffQWideCntV3 = "\x00\x00\x01\x02\x06\x03\x00\x04\x00"
const pclnHuffQWideSymV3 = "\x0f\x0b\x0c\x02\x08\x09\x0a\x0d\x0e\x00\x04\x06\x01\x03\x05\x07"

func dictOffAtV3(idx int) int {
	return int(pclnDictOffLEV3[idx*2]) | int(pclnDictOffLEV3[idx*2+1])<<8
}

func decodeCompactDictV3(dst []byte, raw []byte) ([]byte, bool) {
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
			dst = append(dst, pclnDictDataV3[dictOffAtV3(idx):dictOffAtV3(idx+1)]...)
		}
	}
	return dst, true
}

func resolveCompactPoolEntryV3(poolAddr uint64, idx uint64, readAtVM func(uint64) ([]byte, bool)) (string, error) {
	buf, ok := readAtVM(poolAddr)
	if !ok || len(buf) < 6 {
		return "", errors.New("objpcln: compact v3 pool out of bounds")
	}
	le := binary.LittleEndian
	rootRel := int32(le.Uint32(buf[0:4]))
	flags := buf[4]
	if flags&^compactPoolFlagWide != 0 {
		return "", errors.New("objpcln: compact v3 pool has unexpected flags")
	}
	count, n := binary.Uvarint(buf[5:])
	if n <= 0 || idx >= count {
		return "", errors.New("objpcln: compact v3 pool index out of range")
	}
	p := 5 + n
	numBlocks := (count + v3PoolBlockSz - 1) / v3PoolBlockSz
	offSz := uint64(2)
	if flags&compactPoolFlagWide != 0 {
		offSz = 4
	}
	tableBytes := uint64(0)
	if numBlocks > 1 {
		tableBytes = (numBlocks - 1) * offSz
	}
	if tableBytes > uint64(len(buf)-p) {
		return "", errors.New("objpcln: compact v3 pool block table truncated")
	}
	blocksBase := p + int(tableBytes)
	blk := idx / v3PoolBlockSz
	step := idx % v3PoolBlockSz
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
		return "", errors.New("objpcln: compact v3 pool block offset out of bounds")
	}
	cur := blocksBase + int(blkOff)
	var out []byte
	for k := uint64(0); k <= step; k++ {
		lcp := 0
		if k > 0 {
			if cur >= len(buf) {
				return "", errors.New("objpcln: truncated v3 pool lcp")
			}
			lcp = int(buf[cur])
			cur++
			if lcp > len(out) {
				return "", errors.New("objpcln: invalid v3 pool lcp")
			}
		}
		encLen, un := binary.Uvarint(buf[cur:])
		if un <= 0 || encLen > uint64(len(buf)-(cur+un)) {
			return "", errors.New("objpcln: truncated v3 pool entry")
		}
		cur += un
		dec, dok := decodeCompactDictV3(out[:lcp], buf[cur:cur+int(encLen)])
		if !dok {
			return "", errors.New("objpcln: invalid dict escape in v3 pool")
		}
		out = dec
		cur += int(encLen)
	}
	if len(out) > 0 && out[0] == 0x01 && rootRel != 0 {
		rootAddr := uint64(int64(poolAddr) + int64(rootRel))
		rbuf, rok := readAtVM(rootAddr)
		if !rok {
			return "", errors.New("objpcln: compact v3 pool root out of bounds")
		}
		root, cok := readCStringBytes(rbuf)
		if !cok {
			return "", errors.New("objpcln: unterminated v3 pool root string")
		}
		if root == "/" {
			return "/" + string(out[1:]), nil
		}
		return root + "/" + string(out[1:]), nil
	}
	return string(out), nil
}

func validateCompactPoolV3(region []byte, poolOff uint64) (uint64, error) {
	if poolOff >= uint64(len(region)) || uint64(len(region))-poolOff < 6 {
		return 0, errors.New("objpcln: truncated compact v3 pool")
	}
	buf := region[poolOff:]
	le := binary.LittleEndian
	rootRel := int32(le.Uint32(buf[0:4]))
	if rootRel != 0 {
		rootPos := int64(poolOff) + int64(rootRel)
		if rootPos < 0 || rootPos >= int64(len(region)) {
			return 0, errors.New("objpcln: compact v3 pool rootRel out of bounds")
		}
		if _, ok := readCStringBytes(region[rootPos:]); !ok {
			return 0, errors.New("objpcln: unterminated compact v3 pool root")
		}
	}
	flags := buf[4]
	if flags&^compactPoolFlagWide != 0 {
		return 0, errors.New("objpcln: unknown compact v3 pool flags")
	}
	count, n := binary.Uvarint(buf[5:])
	if n <= 0 || count == 0 {
		return 0, errors.New("objpcln: invalid compact v3 pool count")
	}
	p := 5 + n
	numBlocks := (count + v3PoolBlockSz - 1) / v3PoolBlockSz
	offSz := uint64(2)
	if flags&compactPoolFlagWide != 0 {
		offSz = 4
	}
	tableBytes := uint64(0)
	if numBlocks > 1 {
		tableBytes = (numBlocks - 1) * offSz
	}
	if tableBytes > uint64(len(buf)-p) {
		return 0, errors.New("objpcln: compact v3 pool table truncated")
	}
	blocksBase := p + int(tableBytes)
	for blk := uint64(0); blk < numBlocks; blk++ {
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
			return 0, errors.New("objpcln: compact v3 pool block offset out of bounds")
		}
		cur := blocksBase + int(blkOff)
		limit := min(uint64(v3PoolBlockSz), count-blk*v3PoolBlockSz)
		var out []byte
		for k := uint64(0); k < limit; k++ {
			lcp := 0
			if k > 0 {
				if cur >= len(buf) {
					return 0, errors.New("objpcln: truncated compact v3 pool lcp")
				}
				lcp = int(buf[cur])
				cur++
				if lcp > len(out) {
					return 0, errors.New("objpcln: invalid compact v3 pool lcp")
				}
			}
			encLen, un := binary.Uvarint(buf[cur:])
			if un <= 0 || encLen > uint64(len(buf)-(cur+un)) {
				return 0, errors.New("objpcln: truncated compact v3 pool entry")
			}
			cur += un
			dec, ok := decodeCompactDictV3(out[:lcp], buf[cur:cur+int(encLen)])
			if !ok {
				return 0, errors.New("objpcln: invalid compact v3 pool dict escape")
			}
			out = dec
			cur += int(encLen)
		}
	}
	return count, nil
}
