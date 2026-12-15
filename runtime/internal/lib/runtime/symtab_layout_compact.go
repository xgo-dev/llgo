//go:build llgo && llgo.pclntab.compact

package runtime

import "unsafe"

// Keep in sync with pclnpost.ShortSymbolIndexFlag.
const runtimeFuncInfoShortIndexFlag uintptr = 1 << 31

const (
	runtimeFuncInfoShortIDs = 1 << iota
	runtimeFuncInfoShortOffsets
	runtimeFuncInfoPackedRecords
	runtimeFuncInfoPrebuiltOnly
	runtimeFuncInfoFrontCodedStrings
)

func funcInfoPrebuiltOnly() bool {
	return runtimeFuncInfoLayout&runtimeFuncInfoPrebuiltOnly != 0
}

// Keep in sync with buildfuncinfo.FrontCodeBlockSize and
// buildfuncinfo.EncodeFrontCodedStrings.
const (
	runtimeFuncInfoFrontCodeBlockSize  = 16
	runtimeFuncInfoFrontCodeBlockShift = 4
	runtimeFuncInfoFrontCodeBlockMask  = runtimeFuncInfoFrontCodeBlockSize - 1
)

// The synthetic entry object sets these bits for the linked metadata: record
// field widths, string offset widths, packed records, prebuilt-only tables,
// and block-16 front-coded strings. Runtime archives in this profile can
// consume every combination and share the same cache.
//
//go:linkname runtimeFuncInfoLayout C.__llgo_funcinfo_layout
var runtimeFuncInfoLayout uint8

type runtimeCompactFuncInfoRecord struct {
	symbolPkg, symbolName uint16
	namePkg, nameName     uint16
	fileRoot, fileName    uint16
	line                  uint32
}

type runtimePackedFuncInfoRecord struct {
	symbolPkg, symbolName uint16
	name, file            uint8
	line                  uint16
}

func packedFuncInfoAt(index uintptr, scratch *runtimeFuncInfoRecord) *runtimeFuncInfoRecord {
	base := unsafe.Pointer(runtimeFuncInfoTable)
	size := unsafe.Sizeof(runtimePackedFuncInfoRecord{})
	rec := (*runtimePackedFuncInfoRecord)(unsafe.Add(base, index*size))
	pairs := unsafe.Add(base, runtimeFuncInfoCount*size)
	file := *(*[2]uint16)(unsafe.Add(pairs, uintptr(rec.file)*4))
	name := [2]uint16{rec.symbolPkg, rec.symbolName}
	if rec.name != 0 {
		name = *(*[2]uint16)(unsafe.Add(pairs, uintptr(rec.name)*4))
	}
	line := uint32(rec.line & 0x7fff)
	if rec.line&0x8000 != 0 {
		line |= runtimeFuncInfoLineWrapper
	}
	*scratch = runtimeFuncInfoRecord{
		symbolPkg: uint32(rec.symbolPkg), symbolName: uint32(rec.symbolName),
		namePkg: uint32(name[0]), nameName: uint32(name[1]),
		fileRoot: uint32(file[0]), fileName: uint32(file[1]), line: line,
	}
	return scratch
}

// Reuse caller-owned scratch in table scans. The wide layout remains a
// direct view and caller-visible line flags stay 32-bit in either layout.
func funcInfoAt(index uintptr, scratch *runtimeFuncInfoRecord) *runtimeFuncInfoRecord {
	if runtimeFuncInfoLayout&runtimeFuncInfoPackedRecords != 0 {
		return packedFuncInfoAt(index, scratch)
	}
	if runtimeFuncInfoLayout&runtimeFuncInfoShortIDs != 0 {
		rec := (*runtimeCompactFuncInfoRecord)(unsafe.Add(unsafe.Pointer(runtimeFuncInfoTable), index*unsafe.Sizeof(runtimeCompactFuncInfoRecord{})))
		scratch.symbolPkg = uint32(rec.symbolPkg)
		scratch.symbolName = uint32(rec.symbolName)
		scratch.namePkg = uint32(rec.namePkg)
		scratch.nameName = uint32(rec.nameName)
		scratch.fileRoot = uint32(rec.fileRoot)
		scratch.fileName = uint32(rec.fileName)
		scratch.line = rec.line
		return scratch
	}
	return (*runtimeFuncInfoRecord)(unsafe.Add(unsafe.Pointer(runtimeFuncInfoTable), index*unsafe.Sizeof(runtimeFuncInfoRecord{})))
}

func funcInfoStringOffset(index uintptr) uint32 {
	base := unsafe.Pointer(runtimeFuncInfoStringOffsets)
	if runtimeFuncInfoLayout&runtimeFuncInfoShortOffsets != 0 {
		return uint32(*(*uint16)(unsafe.Add(base, index*unsafe.Sizeof(uint16(0)))))
	}
	return *(*uint32)(unsafe.Add(base, index*unsafe.Sizeof(uint32(0))))
}

func funcInfoRecordSize() uintptr {
	if runtimeFuncInfoLayout&runtimeFuncInfoPackedRecords != 0 {
		return unsafe.Sizeof(runtimePackedFuncInfoRecord{})
	}
	if runtimeFuncInfoLayout&runtimeFuncInfoShortIDs != 0 {
		return unsafe.Sizeof(runtimeCompactFuncInfoRecord{})
	}
	return unsafe.Sizeof(runtimeFuncInfoRecord{})
}

func funcInfoStringOffsetSize() uintptr {
	if runtimeFuncInfoLayout&runtimeFuncInfoShortOffsets != 0 {
		return unsafe.Sizeof(uint16(0))
	}
	return unsafe.Sizeof(uint32(0))
}

func funcInfoStringsFrontCoded() bool {
	return runtimeFuncInfoLayout&runtimeFuncInfoFrontCodedStrings != 0
}

func funcInfoStringOffsetCount() uintptr {
	if funcInfoStringsFrontCoded() {
		return (runtimeFuncInfoStringCount + runtimeFuncInfoFrontCodeBlockMask) >> runtimeFuncInfoFrontCodeBlockShift
	}
	return runtimeFuncInfoStringCount
}

func funcInfoFrontCodeBlockBounds(block uintptr) (p, end unsafe.Pointer) {
	base := unsafe.Pointer(runtimeFuncInfoStrings)
	p = unsafe.Add(base, uintptr(funcInfoStringOffset(block)))
	if block+1 < funcInfoStringOffsetCount() {
		end = unsafe.Add(base, uintptr(funcInfoStringOffset(block+1)))
	}
	return p, end
}

func readFuncInfoFrontCodeVarint(p, end unsafe.Pointer) (int, unsafe.Pointer) {
	v := 0
	for shift := uint(0); shift < 35; shift += 7 {
		if end != nil && uintptr(p) >= uintptr(end) {
			return -1, nil
		}
		b := *(*byte)(p)
		p = unsafe.Add(p, 1)
		v |= int(b&0x7f) << shift
		if b < 0x80 {
			return v, p
		}
	}
	return -1, nil
}

func funcInfoAppendFrontCoded(dst []byte, id uint32) []byte {
	if id == 0 || runtimeFuncInfoStrings == nil || runtimeFuncInfoStringOffsets == nil ||
		uintptr(id) >= runtimeFuncInfoStringCount {
		return dst
	}
	start := len(dst)
	p, end := funcInfoFrontCodeBlockBounds(uintptr(id >> runtimeFuncInfoFrontCodeBlockShift))
	for step := 0; step <= int(id&runtimeFuncInfoFrontCodeBlockMask); step++ {
		if end != nil && uintptr(p) >= uintptr(end) {
			return dst[:start]
		}
		lcp := int(*(*byte)(p))
		p = unsafe.Add(p, 1)
		sufLen, next := readFuncInfoFrontCodeVarint(p, end)
		if sufLen < 0 || next == nil || (end != nil && uintptr(next)+uintptr(sufLen) > uintptr(end)) {
			return dst[:start]
		}
		p = next
		if step == 0 {
			dst = dst[:start]
		} else if start+lcp <= len(dst) {
			dst = dst[:start+lcp]
		} else {
			return dst[:start]
		}
		for i := 0; i < sufLen; i++ {
			dst = append(dst, *(*byte)(unsafe.Add(p, i)))
		}
		p = unsafe.Add(p, sufLen)
	}
	return dst
}

func funcInfoFrontCodedLen(id uint32) int {
	if id == 0 || runtimeFuncInfoStrings == nil || runtimeFuncInfoStringOffsets == nil ||
		uintptr(id) >= runtimeFuncInfoStringCount {
		return 0
	}
	p, end := funcInfoFrontCodeBlockBounds(uintptr(id >> runtimeFuncInfoFrontCodeBlockShift))
	curLen := 0
	for step := 0; step <= int(id&runtimeFuncInfoFrontCodeBlockMask); step++ {
		if end != nil && uintptr(p) >= uintptr(end) {
			return 0
		}
		lcp := int(*(*byte)(p))
		p = unsafe.Add(p, 1)
		sufLen, next := readFuncInfoFrontCodeVarint(p, end)
		if sufLen < 0 || next == nil || (end != nil && uintptr(next)+uintptr(sufLen) > uintptr(end)) {
			return 0
		}
		p = unsafe.Add(next, sufLen)
		if step == 0 {
			curLen = sufLen
		} else if lcp <= curLen {
			curLen = lcp + sufLen
		} else {
			return 0
		}
	}
	return curLen
}

func funcInfoFrontCodedByteEnd() uintptr {
	if runtimeFuncInfoStrings == nil || runtimeFuncInfoStringOffsets == nil || runtimeFuncInfoStringCount == 0 {
		return 0
	}
	lastID := runtimeFuncInfoStringCount - 1
	base := unsafe.Pointer(runtimeFuncInfoStrings)
	p := unsafe.Add(base, uintptr(funcInfoStringOffset(lastID>>runtimeFuncInfoFrontCodeBlockShift)))
	for step := uintptr(0); step <= lastID&runtimeFuncInfoFrontCodeBlockMask; step++ {
		p = unsafe.Add(p, 1)
		sufLen, next := readFuncInfoFrontCodeVarint(p, nil)
		if sufLen < 0 || next == nil {
			return 0
		}
		p = unsafe.Add(next, sufLen)
	}
	return uintptr(p) - uintptr(base)
}
