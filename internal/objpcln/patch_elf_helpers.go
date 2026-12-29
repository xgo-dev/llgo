package objpcln

import (
	"debug/elf"
	"encoding/binary"
	"fmt"
)

func readELFSymMeta(is64 bool, bo binary.ByteOrder, symData []byte, idx uint32) (info, other byte, val uint64, ok bool) {
	entSz := 16
	if is64 {
		entSz = 24
	}
	off := int(idx) * entSz
	if off < 0 || off+entSz > len(symData) {
		return 0, 0, 0, false
	}
	if is64 {
		return symData[off+4], symData[off+5], bo.Uint64(symData[off+8 : off+16]), true
	}
	return symData[off+12], symData[off+13], uint64(bo.Uint32(symData[off+4 : off+8])), true
}

func isELFPreemptibleSym(info, other byte) bool {
	bind := elf.ST_BIND(info)
	vis := elf.ST_VISIBILITY(other)
	return bind != elf.STB_LOCAL && vis == elf.STV_DEFAULT
}

func remapELFAddrSigSyms(data []byte, symMap []uint32) ([]byte, error) {
	if len(data) == 0 {
		return data, nil
	}
	out := make([]byte, 0, len(data))
	for pos := 0; pos < len(data); {
		idx, n := binary.Uvarint(data[pos:])
		if n <= 0 {
			return nil, fmt.Errorf("invalid ULEB128 symbol index at offset %d", pos)
		}
		pos += n
		if idx >= uint64(len(symMap)) {
			return nil, fmt.Errorf("addrsig symbol index %d out of range [0,%d)", idx, len(symMap))
		}
		if mapped := symMap[idx]; mapped != 0 {
			out = binary.AppendUvarint(out, uint64(mapped))
		}
	}
	return out, nil
}

func appendELFAddrSigSyms(existing []byte, add []uint32) ([]byte, error) {
	if len(add) == 0 {
		return existing, nil
	}
	seen := make(map[uint32]bool, len(add))
	for pos := 0; pos < len(existing); {
		idx, n := binary.Uvarint(existing[pos:])
		if n <= 0 {
			return nil, fmt.Errorf("invalid ULEB128 symbol index at offset %d", pos)
		}
		pos += n
		seen[uint32(idx)] = true
	}
	out := existing
	for _, sym := range add {
		if sym == 0 || seen[sym] {
			continue
		}
		seen[sym] = true
		out = binary.AppendUvarint(out, uint64(sym))
	}
	return out, nil
}

func remapELFRelocSyms(is64 bool, bo binary.ByteOrder, isRela bool, data []byte, remap func(uint32) (uint32, error)) error {
	entSz := 8
	if is64 {
		if isRela {
			entSz = 24
		} else {
			entSz = 16
		}
	} else if isRela {
		entSz = 12
	}
	for off := 0; off+entSz <= len(data); off += entSz {
		if is64 {
			info := bo.Uint64(data[off+8 : off+16])
			sym, err := remap(uint32(info >> 32))
			if err != nil {
				return err
			}
			bo.PutUint64(data[off+8:off+16], (uint64(sym)<<32)|(info&0xffffffff))
		} else {
			info := bo.Uint32(data[off+4 : off+8])
			sym, err := remap(info >> 8)
			if err != nil {
				return err
			}
			bo.PutUint32(data[off+4:off+8], (sym<<8)|(info&0xff))
		}
	}
	return nil
}

func writeELFReloc(is64 bool, bo binary.ByteOrder, isRela bool, dst []byte, rOff uint64, symIdx, rType uint32) {
	writeELFRelocAddend(is64, bo, isRela, dst, rOff, symIdx, rType, 0)
}

func writeELFRelocAddend(is64 bool, bo binary.ByteOrder, isRela bool, dst []byte, rOff uint64, symIdx, rType uint32, addend int64) {
	if is64 {
		bo.PutUint64(dst[0:8], rOff)
		bo.PutUint64(dst[8:16], (uint64(symIdx)<<32)|uint64(rType))
		if isRela {
			bo.PutUint64(dst[16:24], uint64(addend))
		}
	} else {
		bo.PutUint32(dst[0:4], uint32(rOff))
		bo.PutUint32(dst[4:8], (symIdx<<8)|(rType&0xff))
		if isRela {
			bo.PutUint32(dst[8:12], uint32(int32(addend)))
		}
	}
}
