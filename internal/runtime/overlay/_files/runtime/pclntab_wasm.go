//go:build llgo && !freestanding && wasm

package runtime

import "unsafe"

// Minimal PCLN and panic-trace stubs for WebAssembly (wasip1/wasm and js/wasm).
// Wasm binaries never carry native embedded .llgo_pcln sections and never load
// external .pclntab sidecars at runtime (FormatFromTarget returns FormatUnknown
// for Wasm), so excluding the native compact PCLN decoder, Huffman tables,
// string interning arena, and panic backtrace rings eliminates ~15+ KiB of
// unreachable Wasm code and ~900 KiB of unused BSS while keeping full
// runtime.Callers/CallersFrames/FuncForPC fallback parity via rtWasmFrameVirt.

const (
	pclnMaxInlineDepth = 16
	rtMaxInlineDepth   = pclnMaxInlineDepth

	pclnFlagSkip         uint32 = 1 << 0
	pclnFlagMainEntry    uint32 = 1 << 1
	pclnFlagCompact      uint32 = 1 << 2
	pclnFlagPCShift2     uint32 = 1 << 3
	pclnFlagWrapper      uint32 = 1 << 4
	pclnFlagCoroBoundary uint32 = 1 << 5
	pclnFlagOutline      uint32 = 1 << 6
	pclnFlagCompactV4    uint32 = 1 << 7
)

type (
	pclnDiskEntry struct {
		fnRel, payRel int32
		sizeAndFlags  uint32
	}
	pclnRawEntry struct {
		fnAddr        uintptr
		payload       unsafe.Pointer
		fnSize, flags uint32
	}
	rtPCLNTable struct {
		entries unsafe.Pointer
		count   int
	}
	rtLogicalFrame struct {
		name, file string
		line       int
		entry      uintptr
		isInl      bool
	}
	rtVirtFrame struct {
		physPC, entry uintptr
		depth         uint32
		file          string
		line          int
		fn            *Func
	}
)

var (
	rtGoexitFunc = Func{name: "runtime.goexit"}
	rtGoexitVirt = rtVirtFrame{fn: &rtGoexitFunc}
)

//go:nosplit
func pclnShadeStr(s string) {
	if s != "" {
		gcShade(unsafe.Pointer(unsafe.StringData(s)))
	}
}

//go:nosplit
func pclnScanRoots() {
	for i := 0; i < pcCacheSize; i++ {
		if e := &rtPCCache[i]; e.fn != nil {
			gcShade(unsafe.Pointer(e.fn))
			pclnShadeStr(e.fn.name)
		}
		pclnShadeStr(rtPCCache[i].file)
	}
}

//go:nosplit
func rtPCLNStart() uintptr { return 0 }

//go:nosplit
func rtPCLNEnd() uintptr { return 0 }

//go:nosplit
func rtPCLNDecodeDiskEntry(slotAddr uintptr) (pclnRawEntry, bool) {
	_ = slotAddr
	return pclnRawEntry{}, false
}

func rtPCLNFindEntry(pc uintptr) *pclnRawEntry {
	_ = pc
	return nil
}

func rtPCLNExpandAt(e *pclnRawEntry, queryPC uintptr, out *[rtMaxInlineDepth]rtLogicalFrame) int {
	_, _, _ = e, queryPC, out
	return 0
}

func rtPCLNEntryName(e *pclnRawEntry) string {
	_ = e
	return ""
}

func rtPCLNSymName(pc uintptr) string {
	_ = pc
	return ""
}

func rtPCLNIsWrapperPC(pc uintptr) bool {
	_ = pc
	return false
}

//go:nosplit
func rtPCLNEntryAddrNoAlloc(pc uintptr) uintptr {
	_ = pc
	return 0
}

func rtPCLNFileLineForPC(pc uintptr) (file string, line int) {
	if pc == 0 {
		return "", 0
	}
	if vf := rtLookupVirtFrame(pc); vf != nil {
		return vf.file, vf.line
	}
	return "", 0
}

func rtGoexitVirtPC() uintptr { return uintptr(unsafe.Pointer(&rtGoexitVirt)) }

func rtLookupVirtFrame(pc uintptr) *rtVirtFrame {
	if pc == uintptr(unsafe.Pointer(&rtGoexitVirt)) {
		return &rtGoexitVirt
	}
	return rtLookupFallbackVirtFrame(pc)
}

func rtInternVirtFrame(physPC uintptr, depth uint32, lf rtLogicalFrame) uintptr {
	_, _ = depth, lf
	return physPC
}

func rtInitPCLNLoad(policy uint32) { _ = policy }

func rtPCLNBackgroundPreload() {}

func rtInitPCLNBackground(fn unsafe.Pointer) { _ = fn }

//go:linkname rtCapturePanicStack __llgo_rt_capture_panic_stack
//go:nosplit
func rtCapturePanicStack(ex unsafe.Pointer) { _ = ex }

//go:nosplit
func rtClearPanicTrace(ex unsafe.Pointer) { _ = ex }

func rtSplicePanicStack(curPCs, curEntries, curFPs []uintptr) ([]uintptr, []uintptr) {
	_ = curFPs
	return curPCs, curEntries
}

func rtIsSingleBodyResumeFunc(name string) bool {
	n := len(name)
	return n > 10 && name[n-10:] == "$sb$resume"
}

func rtIsDeferUnwindSymName(name string) bool {
	n := len(name)
	if (n > 12 && name[n-12:] == "$deferUnwind") ||
		(n > 13 && name[n-13:] == "$resumeUnwind") ||
		(n > 12 && name[n-12:] == ".$deferChain") {
		return true
	}
	for i := 0; i+13 <= n; i++ {
		if name[i:i+13] == "$deferUnwind$" || name[i:i+13] == ".$deferChain$" {
			return true
		}
	}
	return false
}

func rtIsSkipLogicalFunc(name string) bool {
	_ = name
	return false
}
