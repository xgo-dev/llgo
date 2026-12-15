//go:build !llgo || !llgo.pclntab.compact

package runtime

import "unsafe"

const runtimeFuncInfoShortIndexFlag uintptr = 0

func funcInfoPrebuiltOnly() bool { return false }

func funcInfoAt(index uintptr, _ *runtimeFuncInfoRecord) *runtimeFuncInfoRecord {
	return (*runtimeFuncInfoRecord)(unsafe.Add(unsafe.Pointer(runtimeFuncInfoTable), index*unsafe.Sizeof(runtimeFuncInfoRecord{})))
}

func funcInfoStringOffset(index uintptr) uint32 {
	return *(*uint32)(unsafe.Add(unsafe.Pointer(runtimeFuncInfoStringOffsets), index*unsafe.Sizeof(uint32(0))))
}

func funcInfoRecordSize() uintptr {
	return unsafe.Sizeof(runtimeFuncInfoRecord{})
}

func funcInfoStringOffsetSize() uintptr {
	return unsafe.Sizeof(uint32(0))
}

func funcInfoStringsFrontCoded() bool { return false }

func funcInfoStringOffsetCount() uintptr { return runtimeFuncInfoStringCount }

func funcInfoAppendFrontCoded(dst []byte, _ uint32) []byte { return dst }

func funcInfoFrontCodedLen(_ uint32) int { return 0 }

func funcInfoFrontCodedByteEnd() uintptr { return 0 }
