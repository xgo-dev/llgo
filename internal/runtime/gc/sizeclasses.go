package gc

import "unsafe"

const (
	numSizeClasses    = 32
	maxSmallSize      = 4096
	pageSize          = 8192 // 8 KiB default span / large-object page size (precise)
	linearPageSize    = 4096 // 4 KiB span / page size (linear, tiny)
	minPageShift      = 12   // 4096 B minimum page granularity for O(1) pageSpans map
	arenaChunkSize    = 8192 // default monotonic bump chunk size (nogc, arena)
	ptrSize           = unsafe.Sizeof(unsafe.Pointer(nil))
	maxUintptr        = ^uintptr(0)
	maxInt64          = int64(^uint64(0) >> 1)
	minGCTrigger      = uint64(32 * 1024)
	maxIdleSmallSpans = 64
	maxIdleLargeBytes = uintptr(8 * 1024 * 1024)
	maxIdleLargeSpans = 64
)

// sizeClasses holds the exact 32 GC small size classes (8..4096 B) formally
// verified in verify/lean/SliceGrow.lean. Every class >= 16 B is 16-byte
// aligned for SIMD vectors.
var sizeClasses = [numSizeClasses]uintptr{
	8, 16, 32, 48, 64, 80, 96, 112,
	128, 144, 160, 176, 192, 208, 224, 256,
	288, 320, 384, 448, 512, 576, 640, 768,
	896, 1024, 1280, 1536, 1792, 2048, 3072, 4096,
}

// sizeToClass16 maps ceil(size/16) in [1..256] to the smallest class >= 16*k.
// Because every class 1..31 is a multiple of 16, ceil(size/16) uniquely
// determines the class for every size in (8, 4096].
var sizeToClass16 [maxSmallSize/16 + 1]uint8

func init() {
	cls := uint8(1)
	for k := uintptr(1); k <= maxSmallSize/16; k++ {
		bytes := k * 16
		for int(cls) < numSizeClasses-1 && sizeClasses[cls] < bytes {
			cls++
		}
		sizeToClass16[k] = cls
	}
}

// sizeToClass maps a small object byte size in [1, 4096] to its size class
// index in [0, 31]. Sizes 0 or > 4096 return (-1, false).
func sizeToClass(size uintptr) (int, bool) {
	if size == 0 || size > maxSmallSize {
		return -1, false
	}
	if size <= 8 {
		return 0, true
	}
	return int(sizeToClass16[(size+15)>>4]), true
}

// alignUp rounds n up to the next multiple of power-of-two align without
// uintptr overflow.
func alignUp(n, align uintptr) (uintptr, bool) {
	if align <= 1 {
		return n, true
	}
	mask := align - 1
	if n > maxUintptr-mask {
		return 0, false
	}
	return (n + mask) &^ mask, true
}

// roundUpPage rounds size up to a multiple of power-of-two pageBytes without
// uintptr overflow.
func roundUpPage(size, pageBytes uintptr) (uintptr, bool) {
	if size == 0 {
		return 0, true
	}
	return alignUp(size, pageBytes)
}

// roundUpSize rounds size according to the verified 32-class table for small
// objects (<= 4096 B) and up to pageSize (8192 B) multiples for large objects.
// Returns (0, false) if rounding would overflow uintptr.
func roundUpSize(size uintptr) (uintptr, bool) {
	if size == 0 {
		return 0, true
	}
	if size <= maxSmallSize {
		cls, _ := sizeToClass(size)
		return sizeClasses[cls], true
	}
	return alignUp(size, pageSize)
}

// checkedAllocBytes computes roundUpSize(count * elemSize) while verifying
// that neither the raw product nor the final rounded byte count overflows
// uintptr (closing both 32-bit and 64-bit wrap-around windows).
func checkedAllocBytes(count, elemSize uintptr) (uintptr, bool) {
	if count == 0 || elemSize == 0 {
		return 0, true
	}
	if count > maxUintptr/elemSize {
		return 0, false
	}
	return roundUpSize(count * elemSize)
}

// memzero zeroes n bytes starting at p without overflowing int on 32-bit targets.
func memzero(p unsafe.Pointer, n uintptr) {
	if p == nil || n == 0 {
		return
	}
	const maxChunk = uintptr(1 << 28) // 256 MiB, fits signed int on 32-bit and 64-bit
	var off uintptr
	for off < n {
		chunk := min(n-off, maxChunk)
		clear(unsafe.Slice((*byte)(unsafe.Add(p, off)), chunk))
		off += chunk
	}
}

// trailingZeros64 returns the number of trailing zero bits in x (64 if x == 0).
func trailingZeros64(x uint64) uint16 {
	if x == 0 {
		return 64
	}
	var n uint16
	if x&0xFFFFFFFF == 0 {
		n += 32
		x >>= 32
	}
	if x&0xFFFF == 0 {
		n += 16
		x >>= 16
	}
	if x&0xFF == 0 {
		n += 8
		x >>= 8
	}
	if x&0xF == 0 {
		n += 4
		x >>= 4
	}
	if x&0x3 == 0 {
		n += 2
		x >>= 2
	}
	if x&0x1 == 0 {
		n++
	}
	return n
}
