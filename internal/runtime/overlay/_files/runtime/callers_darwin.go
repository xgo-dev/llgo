//go:build llgo && darwin && !freestanding

package runtime

import "unsafe"

type darwinDlInfo struct {
	fname *byte
	fbase unsafe.Pointer
	sname *byte
	saddr unsafe.Pointer
}

//llgo:nonblocking
//go:noescape
//go:linkname darwinDladdr C.dladdr
func darwinDladdr(addr unsafe.Pointer, info *darwinDlInfo) int32

var (
	darwinLocalSymChecked uint32
	darwinHasLocalSyms    uint32
	darwinMainFBase       uintptr
)

func darwinCheckLocalSyms() (hasLocal bool, mainFBase uintptr) {
	if rtAtomicLoad32(&darwinLocalSymChecked) != 0 {
		return rtAtomicLoadRelaxed32(&darwinHasLocalSyms) != 0, uintptr(rtAtomicLoadRelaxedPtr((*unsafe.Pointer)(unsafe.Pointer(&darwinMainFBase))))
	}
	probeAddr := rtLocalSymProbeAddr()
	var info darwinDlInfo
	var has uint32
	var fbase uintptr
	if probeAddr != 0 && darwinDladdr(unsafe.Pointer(probeAddr), &info) != 0 {
		fbase = uintptr(info.fbase)
		if uintptr(info.saddr) == probeAddr && info.sname != nil {
			n := 0
			for *(*byte)(unsafe.Add(unsafe.Pointer(info.sname), n)) != 0 {
				n++
			}
			const want = "runtime.rtLocalSymProbeAnchor"
			if n == len(want) && unsafe.String(info.sname, n) == want {
				has = 1
			}
		}
	}
	rtAtomicStoreRelaxedPtr((*unsafe.Pointer)(unsafe.Pointer(&darwinMainFBase)), unsafe.Pointer(fbase))
	rtAtomicStoreRelaxed32(&darwinHasLocalSyms, has)
	rtAtomicStore32(&darwinLocalSymChecked, 1)
	return has != 0, fbase
}

func osSymbolForPC(pc uintptr) (name string, entry uintptr) {
	if pc == 0 {
		return "", 0
	}
	hasLocal, mainFBase := darwinCheckLocalSyms()
	var info darwinDlInfo
	if darwinDladdr(unsafe.Pointer(pc), &info) == 0 {
		return "", 0
	}
	if !hasLocal && mainFBase != 0 && uintptr(info.fbase) == mainFBase && uintptr(info.saddr) != pc {
		return "", 0
	}
	if info.sname != nil {
		name = rtCStringToGo(info.sname)
	}
	return name, uintptr(info.saddr)
}

// osSymbolNameViewForPC returns a zero-allocation view into the immutable OS
// symbol string table for non-escaping Callers filtering.
func osSymbolNameViewForPC(pc uintptr) (name string, entry uintptr) {
	if pc == 0 {
		return "", 0
	}
	var info darwinDlInfo
	if darwinDladdr(unsafe.Pointer(pc), &info) == 0 {
		return "", 0
	}
	if info.sname != nil {
		n := 0
		for *(*byte)(unsafe.Add(unsafe.Pointer(info.sname), n)) != 0 {
			n++
		}
		if n > 0 {
			name = unsafe.String(info.sname, n)
		}
	}
	return name, uintptr(info.saddr)
}
