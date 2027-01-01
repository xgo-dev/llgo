//go:build llgo && (darwin || linux || (windows && amd64))

package runtime

import "unsafe"

// Zero-allocation, non-unwinding fatal panic traceback PCLN lookup and
// inline-frame expander delegating to the single canonical compact decoder
// in pclntab_decode.go.

const (
	ehMaxInlineDepth = pclnMaxInlineDepth
	ehStrBufCap      = pclnStrBufCap
)

type ehPCLNFrameRef = pclnFrameRef

var ehInlNodeScratch [pclnInlStackCap]pclnInlNode

//go:nosplit
//go:nowritebarrierrec
//go:norace
func ehPCLNFindEntryNoAlloc(pc uintptr) (pclnRawEntry, bool) {
	if pc == 0 {
		return pclnRawEntry{}, false
	}
	if raw := rtAtomicLoadPtr(&rtPCLNTablePtr); raw != nil {
		if e := rtPCLNBSearch((*rtPCLNTable)(raw), pc); e != nil {
			return *e, true
		}
		return pclnRawEntry{}, false
	}
	start, end := rtPCLNStart(), rtPCLNEnd()
	entSz := unsafe.Sizeof(pclnDiskEntry{})
	if start == 0 || end <= start {
		return pclnRawEntry{}, false
	}
	count := int((end - start) / entSz)
	var best pclnRawEntry
	found := false
	for i := 0; i < count; i++ {
		e, ok := rtPCLNDecodeDiskEntry(start + uintptr(i)*entSz)
		if !ok {
			continue
		}
		if (e.fnSize == 0 && pc == e.fnAddr) || (e.fnSize != 0 && pc >= e.fnAddr && pc < e.fnAddr+uintptr(e.fnSize)) {
			if !found || e.fnSize > best.fnSize {
				best = e
				found = true
			}
		}
	}
	return best, found
}

//go:nosplit
//go:nowritebarrierrec
func ehPCLNExpandNoAlloc(e pclnRawEntry, queryPC uintptr, out *[ehMaxInlineDepth]ehPCLNFrameRef) int {
	return pclnExpandCore(e, queryPC, true, &ehInlNodeScratch, out)
}
