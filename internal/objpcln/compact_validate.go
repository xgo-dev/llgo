package objpcln

import (
	"encoding/binary"
	"errors"
)

// ValidateCompactPool checks that the compactPool (v4 or legacy v3) starting
// at poolOff within region is completely in-bounds and structurally valid,
// returning its entry count.
func ValidateCompactPool(region []byte, poolOff uint64) (uint64, error) {
	if poolOff >= uint64(len(region)) || uint64(len(region))-poolOff < 6 {
		return 0, errors.New("objpcln: truncated compact pool")
	}
	if region[poolOff+4]&compactPoolFlagV4 == 0 {
		return validateCompactPoolV3(region, poolOff)
	}
	return validateCompactPoolV4(region, poolOff)
}

func validateCompactPoolV4(region []byte, poolOff uint64) (uint64, error) {
	if poolOff >= uint64(len(region)) || uint64(len(region))-poolOff < 6 {
		return 0, errors.New("objpcln: truncated compact pool")
	}
	buf := region[poolOff:]
	le := binary.LittleEndian
	rootRel := int32(le.Uint32(buf[0:4]))
	if rootRel != 0 {
		rootPos := int64(poolOff) + int64(rootRel)
		if rootPos < 0 || rootPos >= int64(len(region)) {
			return 0, errors.New("objpcln: compact pool rootRel out of bounds")
		}
		if _, ok := readCStringBytes(region[rootPos:]); !ok {
			return 0, errors.New("objpcln: unterminated compact pool root")
		}
	}
	flags := buf[4]
	if flags&compactPoolFlagV4 == 0 || flags&^(compactPoolFlagWide|compactPoolFlagV4) != 0 {
		return 0, errors.New("objpcln: unknown compact pool flags")
	}
	count, n := binary.Uvarint(buf[5:])
	if n <= 0 || count == 0 {
		return 0, errors.New("objpcln: invalid compact pool count")
	}
	p := 5 + n
	numBlocks := (count + compactPoolBlockSz - 1) / compactPoolBlockSz
	offSz := uint64(2)
	if flags&compactPoolFlagWide != 0 {
		offSz = 4
	}
	tableBytes := uint64(0)
	if numBlocks > 1 {
		tableBytes = (numBlocks - 1) * offSz
	}
	if tableBytes > uint64(len(buf)-p) {
		return 0, errors.New("objpcln: compact pool table truncated")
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
			return 0, errors.New("objpcln: compact pool block offset out of bounds")
		}
		cur := blocksBase + int(blkOff)
		limit := min(uint64(compactPoolBlockSz), count-blk*compactPoolBlockSz)
		var out []byte
		for k := uint64(0); k < limit; k++ {
			lcp := 0
			if k > 0 {
				if cur >= len(buf) {
					return 0, errors.New("objpcln: truncated compact pool lcp")
				}
				lcp = int(buf[cur])
				cur++
				if lcp > len(out) {
					return 0, errors.New("objpcln: invalid compact pool lcp")
				}
			}
			encLen, un := binary.Uvarint(buf[cur:])
			if un <= 0 || encLen > uint64(len(buf)-(cur+un)) {
				return 0, errors.New("objpcln: truncated compact pool entry")
			}
			cur += un
			dec, ok := decodeCompactDict(out[:lcp], buf[cur:cur+int(encLen)])
			if !ok {
				return 0, errors.New("objpcln: invalid compact pool dict escape")
			}
			out = dec
			cur += int(encLen)
		}
	}
	return count, nil
}

// ValidateCompactPayload strictly validates an untrusted canonical compact
// payload slice (v4 when FlagCompactV4 is set, or legacy v3 otherwise) at
// payOff within region (used by external .pclntab validation).
// validatedPools caches validated poolOff -> entryCount across entries.
func ValidateCompactPayload(region []byte, payOff, payLen uint64, flags uint32, validatedPools map[uint64]uint64) error {
	if flags&FlagCompactV4 == 0 {
		return validateCompactPayloadV3(region, payOff, payLen, flags, validatedPools)
	}
	if payOff > uint64(len(region)) || payLen > uint64(len(region))-payOff || payLen == 0 {
		return errors.New("objpcln: compact payload out of bounds")
	}
	raw := region[payOff : payOff+payLen]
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
	skipDictStr := func() error {
		n, err := readU()
		if err != nil {
			return err
		}
		if n > uint64(len(raw)-p) {
			return errors.New("objpcln: compact string exceeds bounds")
		}
		for i := 0; i < int(n); i++ {
			if raw[p+i] == 0xff {
				if i+1 >= int(n) {
					return errors.New("objpcln: truncated dict escape")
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
			return errors.New("objpcln: truncated compact poolRel")
		}
		rel := int32(le.Uint32(raw[p : p+4]))
		if rel == 0 {
			return errors.New("objpcln: zero compact poolRel")
		}
		poolPos := int64(payOff+uint64(p)) + int64(rel)
		if poolPos < 0 || poolPos >= int64(len(region)) {
			return errors.New("objpcln: compact poolRel out of bounds")
		}
		pOff := uint64(poolPos)
		if pOff+5 > uint64(len(region)) || region[pOff+4]&compactPoolFlagV4 == 0 {
			return errors.New("objpcln: compact v4 payload references non-v4 pool")
		}
		cnt, ok := validatedPools[pOff]
		if !ok {
			var err error
			cnt, err = validateCompactPoolV4(region, pOff)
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
			return errors.New("objpcln: compact pool index out of range")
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
		return errors.New("objpcln: compact file count exceeds bounds")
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
		inlHdr, err := readU()
		if err != nil {
			return err
		}
		numInl = inlHdr >> 1
		allPool := (inlHdr & 1) == 0
		if numInl > uint64(len(raw)-p) {
			return errors.New("objpcln: compact inline name count exceeds bounds")
		}
		if allPool {
			for range numInl {
				idx, err := readU()
				if err != nil {
					return err
				}
				if err := checkPoolIdx(idx); err != nil {
					return err
				}
			}
		} else {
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
	}

	pcShift := uint(0)
	if flags&FlagPCShift2 != 0 {
		pcShift = 2
	}
	if hdr&(compactHdrHasLines|compactHdrHasInl) == 0 {
		if p != len(raw) {
			return errors.New("objpcln: trailing compact payload bytes")
		}
		return nil
	}
	br := compactBitReader{raw: raw[p:]}
	var initFile uint32
	var initLine int64
	if hdr&compactHdrHasLines != 0 {
		if hdr&compactHdrSingleLine != 0 {
			ln := br.readQuant(pclnHuffQWideCnt, pclnHuffQWideSym)
			if br.err {
				return errors.New("objpcln: truncated compact single line")
			}
			initLine = int64(ln)
		} else {
			var err error
			_, initFile, initLine, err = decodeCompactLinesBits(&br, int(numFiles), pcShift)
			if err != nil {
				return err
			}
		}
	}
	if hdr&compactHdrHasInl != 0 {
		if _, err := decodeCompactInlBits(&br, initFile, initLine, pcShift, int(numFiles), int(numInl)); err != nil {
			return err
		}
	}
	if br.err || br.pos != len(br.raw) {
		return errors.New("objpcln: trailing or truncated compact bitstream bytes")
	}
	return nil
}
