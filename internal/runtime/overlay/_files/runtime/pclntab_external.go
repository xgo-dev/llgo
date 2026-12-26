//go:build llgo && !freestanding

package runtime

import "unsafe"

// Lazy soft-fail external <executable>.pclntab loader.
// In -pclntab=embedded and -pclntab=none builds, the LLVM backend folds
// rtPCLNExternalEnabled() -> false and overrides rtLoadExternalPCLN() -> nil,
// so the linker dead-strips this entire loader, SHA-256, and file I/O helpers.
//
// Security and trust model: the sidecar file is treated as untrusted local
// input. Every header field, entry ordering, payload offset, and ULEB128
// record is strictly bounds-checked before publishing. The binary build-ID
// (Mach-O LC_UUID or ELF NT_GNU_BUILD_ID, with full-file SHA-256 fallback)
// and trailer SHA-256 detect stale, mismatched, or corrupted sidecars rather
// than providing cryptographic authenticity against a local writer who already
// owns the executable. As defense-in-depth in shared directories, the loader
// rejects non-regular files, world-writable sidecars, and sidecars whose owner
// UID differs from the running executable's owner UID.

const (
	extPCLNVersion     uint32  = 1
	extPCLNHeaderSize  uintptr = 64
	extPCLNEntrySize   uintptr = 24
	extPCLNTrailerSize uintptr = 32
	extPCLNMaxSize     int64   = 64 << 20

	extPCLNFPShift      uint32 = 7
	extPCLNFPMask       uint32 = 3 << extPCLNFPShift
	extPCLNFPFileSHA256 uint32 = 0
	extPCLNFPMachOUUID  uint32 = 1
	extPCLNFPELFBuildID uint32 = 2
	extPCLNWorldWrite   uint32 = 0o002
)

var rtPCLNAnchorMarker uint32 = 0x4c4c474f

// rtPCLNAnchor provides a unique linked code symbol whose runtime address
// minus the sidecar header's AnchorPC yields the exact ASLR load slide across
// Darwin, Linux PIE, and non-PIE executables without dyld or dl_iterate_phdr.
//
//go:noinline
func rtPCLNAnchor() {
	_ = rtAtomicLoad32(&rtPCLNAnchorMarker)
}

// rtPCLNAnchorPC is overridden by the LLVM backend in external mode to return
// the runtime address of runtime.rtPCLNAnchor.
//
//go:noinline
func rtPCLNAnchorPC() uintptr { return 0 }

// rtPCLNExternalEnabled is overridden and call-site folded by the LLVM backend.
//
//go:noinline
func rtPCLNExternalEnabled() bool { return false }

func extPCLNExpectedFlags() uint32 {
	var f uint32
	if unsafe.Sizeof(uintptr(0)) == 8 {
		f |= 1 << 0
	}
	var osID uint32
	switch GOOS {
	case "darwin":
		osID = 1
	case "linux":
		osID = 2
	}
	var archID uint32
	switch GOARCH {
	case "amd64":
		archID = 1
	case "arm64":
		archID = 2
	}
	return f | (osID << 1) | (archID << 4)
}

func extReadU32LE(p uintptr) uint32 {
	return uint32(*(*byte)(unsafe.Pointer(p))) |
		uint32(*(*byte)(unsafe.Pointer(p + 1)))<<8 |
		uint32(*(*byte)(unsafe.Pointer(p + 2)))<<16 |
		uint32(*(*byte)(unsafe.Pointer(p + 3)))<<24
}

func extReadU64LE(p uintptr) uint64 {
	return uint64(extReadU32LE(p)) | uint64(extReadU32LE(p+4))<<32
}

func extReadULEB128Checked(p, end uintptr) (uint64, uintptr, bool) {
	var res uint64
	var shift uint
	for p < end {
		b := *(*byte)(unsafe.Pointer(p))
		p++
		if shift >= 64 {
			return 0, p, false
		}
		res |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return res, p, true
		}
		shift += 7
	}
	return 0, p, false
}

func extSkipStringChecked(p, end uintptr) (uintptr, bool) {
	n, next, ok := extReadULEB128Checked(p, end)
	if !ok || n > uint64(end-next) {
		return 0, false
	}
	return next + uintptr(n), true
}

func extValidatePayload(base, length uintptr) bool {
	p := base
	end := base + length
	if end < base {
		return false
	}
	var ok bool
	if p, ok = extSkipStringChecked(p, end); !ok {
		return false
	}
	numFiles, next, ok := extReadULEB128Checked(p, end)
	if !ok {
		return false
	}
	p = next
	for i := uint64(0); i < numFiles; i++ {
		if p, ok = extSkipStringChecked(p, end); !ok {
			return false
		}
	}
	numLines, next, ok := extReadULEB128Checked(p, end)
	if !ok {
		return false
	}
	p = next
	for i := uint64(0); i < numLines; i++ {
		if _, p, ok = extReadULEB128Checked(p, end); !ok {
			return false
		}
		if _, p, ok = extReadULEB128Checked(p, end); !ok {
			return false
		}
		if _, p, ok = extReadULEB128Checked(p, end); !ok {
			return false
		}
	}
	numInlNames, next, ok := extReadULEB128Checked(p, end)
	if !ok {
		return false
	}
	p = next
	for i := uint64(0); i < numInlNames; i++ {
		if p, ok = extSkipStringChecked(p, end); !ok {
			return false
		}
	}
	numInlRanges, next, ok := extReadULEB128Checked(p, end)
	if !ok {
		return false
	}
	p = next
	for i := uint64(0); i < numInlRanges; i++ {
		for k := 0; k < 6; k++ {
			if _, p, ok = extReadULEB128Checked(p, end); !ok {
				return false
			}
		}
	}
	return p == end
}

//go:noinline
func rtLoadExternalPCLN() *rtPCLNTable {
	var pathBuf [4096]byte
	exeLen := rtExtExePath(&pathBuf[0], len(pathBuf)-16)
	if exeLen <= 0 || exeLen+9 >= len(pathBuf) {
		return &rtPCLNTable{}
	}

	// Open the running executable first to record its owner UID and verify
	// its pairing build ID without trusting unowned or world-writable sidecars.
	*(*byte)(unsafe.Add(unsafe.Pointer(&pathBuf[0]), exeLen)) = 0
	exeFD := rtExtOpenNonBlock(&pathBuf[0])
	if exeFD < 0 {
		return &rtPCLNTable{}
	}
	exeSize, _, exeUID, exeOK := rtExtFstatRegMeta(exeFD)
	if !exeOK || exeSize <= 0 {
		rtExtClose(exeFD)
		return &rtPCLNTable{}
	}

	// Build "<exe>.pclntab\x00" in place.
	const suffix = ".pclntab"
	memmove(unsafe.Add(unsafe.Pointer(&pathBuf[0]), exeLen), unsafe.Pointer(unsafe.StringData(suffix)), uintptr(len(suffix)))
	*(*byte)(unsafe.Add(unsafe.Pointer(&pathBuf[0]), exeLen+len(suffix))) = 0

	fd := rtExtOpenNonBlock(&pathBuf[0])
	if fd < 0 {
		rtExtClose(exeFD)
		return &rtPCLNTable{}
	}
	size, sideMode, sideUID, ok := rtExtFstatRegMeta(fd)
	if !ok || size < int64(extPCLNHeaderSize+extPCLNTrailerSize) || size > extPCLNMaxSize ||
		sideMode&extPCLNWorldWrite != 0 || sideUID != exeUID {
		rtExtClose(fd)
		rtExtClose(exeFD)
		return &rtPCLNTable{}
	}
	pageSz := uintptr(osPageSize())
	if pageSz < 4096 {
		pageSz = 4096
	}
	allocSz := (uintptr(size) + pageSz - 1) &^ (pageSz - 1)
	buf := osAllocPages(allocSz)
	if buf == nil {
		rtExtClose(fd)
		rtExtClose(exeFD)
		return &rtPCLNTable{}
	}
	if !rtExtReadFull(fd, buf, uintptr(size)) {
		rtExtClose(fd)
		rtExtClose(exeFD)
		osFreePages(buf, allocSz)
		return &rtPCLNTable{}
	}
	rtExtClose(fd)

	base := uintptr(buf)
	fileLen := uintptr(size)
	verified := extVerifySidecarHeaderAndHash(base, fileLen, exeFD)
	rtExtClose(exeFD)
	if !verified {
		osFreePages(buf, allocSz)
		return &rtPCLNTable{}
	}

	anchorPC := extReadU64LE(base + 48)
	entryCount := uintptr(extReadU32LE(base + 56))
	payloadBytes := uintptr(extReadU32LE(base + 60))
	if entryCount == 0 {
		osFreePages(buf, allocSz)
		return &rtPCLNTable{}
	}
	runtimeAnchor := rtPCLNAnchorPC()
	if anchorPC == 0 || runtimeAnchor == 0 {
		osFreePages(buf, allocSz)
		return &rtPCLNTable{}
	}
	slide := runtimeAnchor - uintptr(anchorPC)

	entBase := base + extPCLNHeaderSize
	payBase := entBase + entryCount*extPCLNEntrySize
	var prevPC uint64
	for i := uintptr(0); i < entryCount; i++ {
		ep := entBase + i*extPCLNEntrySize
		linkedPC := extReadU64LE(ep)
		payOff := uintptr(extReadU32LE(ep + 16))
		payLen := uintptr(extReadU32LE(ep + 20))
		if i > 0 && linkedPC <= prevPC {
			osFreePages(buf, allocSz)
			return &rtPCLNTable{}
		}
		if payOff > payloadBytes || payLen > payloadBytes-payOff || !extValidatePayload(payBase+payOff, payLen) {
			osFreePages(buf, allocSz)
			return &rtPCLNTable{}
		}
		prevPC = linkedPC
	}

	entSz := unsafe.Sizeof(pclnRawEntry{})
	if entryCount > (^uintptr(0))/entSz {
		osFreePages(buf, allocSz)
		return &rtPCLNTable{}
	}
	entries := gcAllocNoScan(entryCount * entSz)
	for i := uintptr(0); i < entryCount; i++ {
		ep := entBase + i*extPCLNEntrySize
		linkedPC := extReadU64LE(ep)
		fnSize := extReadU32LE(ep + 8)
		flags := extReadU32LE(ep + 12)
		payOff := uintptr(extReadU32LE(ep + 16))
		*rtPCLNEntryAt(entries, int(i)) = pclnRawEntry{
			fnAddr:  uintptr(linkedPC) + slide,
			payload: unsafe.Pointer(payBase + payOff),
			fnSize:  fnSize,
			flags:   flags,
		}
	}
	return &rtPCLNTable{entries: entries, count: int(entryCount)}
}

func extVerifySidecarHeaderAndHash(base, fileLen uintptr, exeFD int32) bool {
	if fileLen < extPCLNHeaderSize+extPCLNTrailerSize {
		return false
	}
	// Magic: "LLGOPCLN"
	if *(*byte)(unsafe.Pointer(base + 0)) != 'L' ||
		*(*byte)(unsafe.Pointer(base + 1)) != 'L' ||
		*(*byte)(unsafe.Pointer(base + 2)) != 'G' ||
		*(*byte)(unsafe.Pointer(base + 3)) != 'O' ||
		*(*byte)(unsafe.Pointer(base + 4)) != 'P' ||
		*(*byte)(unsafe.Pointer(base + 5)) != 'C' ||
		*(*byte)(unsafe.Pointer(base + 6)) != 'L' ||
		*(*byte)(unsafe.Pointer(base + 7)) != 'N' {
		return false
	}
	if extReadU32LE(base+8) != extPCLNVersion {
		return false
	}
	flags := extReadU32LE(base + 12)
	if flags&^extPCLNFPMask != extPCLNExpectedFlags() {
		return false
	}
	fpKind := (flags & extPCLNFPMask) >> extPCLNFPShift
	entryCount := uint64(extReadU32LE(base + 56))
	payloadBytes := uint64(extReadU32LE(base + 60))
	bodyLen := fileLen - extPCLNTrailerSize
	if entryCount > uint64(extPCLNMaxSize)/uint64(extPCLNEntrySize) {
		return false
	}
	if uint64(extPCLNHeaderSize)+entryCount*uint64(extPCLNEntrySize)+payloadBytes != uint64(bodyLen) {
		return false
	}

	// Check sidecar trailer SHA-256 checksum for truncation or corruption.
	var scHash rtSHA256
	scHash.init()
	scHash.writePtr(unsafe.Pointer(base), bodyLen)
	gotTrailer := scHash.sum()
	if !memequal(unsafe.Pointer(&gotTrailer[0]), unsafe.Pointer(base+bodyLen), 32) {
		return false
	}

	// Check binary pairing fingerprint to detect stale/mismatched sidecars.
	// Preferred fast paths compare linker-emitted LC_UUID / NT_GNU_BUILD_ID
	// in O(1) I/O without hashing the entire executable; full-file SHA-256 is
	// kept only as a fallback when no build ID is present.
	var gotExe [32]byte
	switch fpKind {
	case extPCLNFPMachOUUID, extPCLNFPELFBuildID:
		if !rtExtReadBinaryBuildID(exeFD, fpKind, &gotExe) {
			return false
		}
	case extPCLNFPFileSHA256:
		var exeHash rtSHA256
		exeHash.init()
		var chunk [8192]byte
		for {
			n := rtExtRead(exeFD, unsafe.Pointer(&chunk[0]), uintptr(len(chunk)))
			if n < 0 {
				return false
			}
			if n == 0 {
				break
			}
			exeHash.writePtr(unsafe.Pointer(&chunk[0]), uintptr(n))
		}
		gotExe = exeHash.sum()
	default:
		return false
	}
	if !memequal(unsafe.Pointer(&gotExe[0]), unsafe.Pointer(base+16), 32) {
		return false
	}
	return true
}

func rtExtReadFull(fd int32, dst unsafe.Pointer, total uintptr) bool {
	var off uintptr
	for off < total {
		n := rtExtRead(fd, unsafe.Add(dst, off), total-off)
		if n <= 0 {
			return false
		}
		off += uintptr(n)
	}
	return true
}

// --- Zero-allocation FIPS 180-4 SHA-256 for sidecar & executable verification ---

type rtSHA256 struct {
	h   [8]uint32
	x   [64]byte
	nx  int
	len uint64
}

var rtSHA256K = [64]uint32{
	0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
	0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
	0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
	0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
	0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
	0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
	0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
	0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
}

//go:nosplit
func (d *rtSHA256) init() {
	d.h[0] = 0x6a09e667
	d.h[1] = 0xbb67ae85
	d.h[2] = 0x3c6ef372
	d.h[3] = 0xa54ff53a
	d.h[4] = 0x510e527f
	d.h[5] = 0x9b05688c
	d.h[6] = 0x1f83d9ab
	d.h[7] = 0x5be0cd19
	d.nx = 0
	d.len = 0
}

//go:nosplit
func (d *rtSHA256) block(p unsafe.Pointer) {
	var w [64]uint32
	for i := 0; i < 16; i++ {
		off := uintptr(i * 4)
		w[i] = uint32(*(*byte)(unsafe.Add(p, off)))<<24 |
			uint32(*(*byte)(unsafe.Add(p, off+1)))<<16 |
			uint32(*(*byte)(unsafe.Add(p, off+2)))<<8 |
			uint32(*(*byte)(unsafe.Add(p, off+3)))
	}
	for i := 16; i < 64; i++ {
		v0 := w[i-15]
		s0 := (v0>>7 | v0<<25) ^ (v0>>18 | v0<<14) ^ (v0 >> 3)
		v1 := w[i-2]
		s1 := (v1>>17 | v1<<15) ^ (v1>>19 | v1<<13) ^ (v1 >> 10)
		w[i] = w[i-16] + s0 + w[i-7] + s1
	}
	a, b, c, dd, e, f, g, h := d.h[0], d.h[1], d.h[2], d.h[3], d.h[4], d.h[5], d.h[6], d.h[7]
	for i := 0; i < 64; i++ {
		s1 := (e>>6 | e<<26) ^ (e>>11 | e<<21) ^ (e>>25 | e<<7)
		ch := (e & f) ^ (^e & g)
		t1 := h + s1 + ch + rtSHA256K[i] + w[i]
		s0 := (a>>2 | a<<30) ^ (a>>13 | a<<19) ^ (a>>22 | a<<10)
		maj := (a & b) ^ (a & c) ^ (b & c)
		t2 := s0 + maj
		h = g
		g = f
		f = e
		e = dd + t1
		dd = c
		c = b
		b = a
		a = t1 + t2
	}
	d.h[0] += a
	d.h[1] += b
	d.h[2] += c
	d.h[3] += dd
	d.h[4] += e
	d.h[5] += f
	d.h[6] += g
	d.h[7] += h
}

//go:nosplit
func (d *rtSHA256) writePtr(p unsafe.Pointer, n uintptr) {
	d.len += uint64(n)
	var off uintptr
	if d.nx > 0 {
		take := uintptr(64 - d.nx)
		if take > n {
			take = n
		}
		memmove(unsafe.Pointer(&d.x[d.nx]), p, take)
		d.nx += int(take)
		off += take
		if d.nx == 64 {
			d.block(unsafe.Pointer(&d.x[0]))
			d.nx = 0
		}
	}
	for off+64 <= n {
		d.block(unsafe.Add(p, off))
		off += 64
	}
	if rem := n - off; rem > 0 {
		memmove(unsafe.Pointer(&d.x[0]), unsafe.Add(p, off), rem)
		d.nx = int(rem)
	}
}

//go:nosplit
func (d *rtSHA256) sum() [32]byte {
	bitLen := d.len << 3
	var pad [64]byte
	pad[0] = 0x80
	rem := d.len % 64
	if rem < 56 {
		d.writePtr(unsafe.Pointer(&pad[0]), uintptr(56-rem))
	} else {
		d.writePtr(unsafe.Pointer(&pad[0]), uintptr(120-rem))
	}
	var lenBuf [8]byte
	lenBuf[0] = byte(bitLen >> 56)
	lenBuf[1] = byte(bitLen >> 48)
	lenBuf[2] = byte(bitLen >> 40)
	lenBuf[3] = byte(bitLen >> 32)
	lenBuf[4] = byte(bitLen >> 24)
	lenBuf[5] = byte(bitLen >> 16)
	lenBuf[6] = byte(bitLen >> 8)
	lenBuf[7] = byte(bitLen)
	d.writePtr(unsafe.Pointer(&lenBuf[0]), 8)
	var out [32]byte
	for i := 0; i < 8; i++ {
		v := d.h[i]
		out[i*4+0] = byte(v >> 24)
		out[i*4+1] = byte(v >> 16)
		out[i*4+2] = byte(v >> 8)
		out[i*4+3] = byte(v)
	}
	return out
}
