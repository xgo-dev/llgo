//go:build llgo && (darwin || linux) && (amd64 || arm64) && hybridgc && go1.24

package hybridgc_test

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
	"weak"
)

//go:linkname hgcBase C.llgo_hgc_base
func hgcBase(ptr unsafe.Pointer) unsafe.Pointer

//go:linkname hgcSpanStart C.llgo_hgc_span_start
func hgcSpanStart(ptr unsafe.Pointer) unsafe.Pointer

//go:linkname hgcUsableSize C.llgo_hgc_usable_size
func hgcUsableSize(ptr unsafe.Pointer) uintptr

func TestExactSmallNoScanSizeClassBoundaries(t *testing.T) {
	cases := []struct {
		req       int
		wantClass uintptr
	}{
		{4095, 4096},
		{4096, 4096},
		{4097, 4864},
		{8191, 8192},
		{8192, 8192},
		{8193, 9472},
		{16383, 16384},
		{16384, 16384},
		{16385, 18432},
		{24575, 24576},
		{24576, 24576},
		{24577, 27264},
		{32767, 32768},
		{32768, 32768},
		{32769, 40959}, // > MAX_SMALL_SIZE -> large span (5 pages, reserves 1 trailing byte inside 5th page)
		{40960, 40960}, // exact 5-page large span -> virtual 6th guard page, full 40960 usable
	}
	for _, tc := range cases {
		buf := make([]byte, tc.req)
		if len(buf) != tc.req || cap(buf) != tc.req {
			t.Fatalf("req=%d: len=%d cap=%d", tc.req, len(buf), cap(buf))
		}
		p := unsafe.Pointer(&buf[0])
		usable := hgcUsableSize(p)
		if usable != tc.wantClass {
			t.Fatalf("req=%d: UsableSize=%d, want %d", tc.req, usable, tc.wantClass)
		}
		// GrowSlice via append rounds up to the exact size class (no -1 slop waste).
		if tc.req <= 32768 {
			grown := append([]byte(nil), buf...)
			if cap(grown) != int(tc.wantClass) {
				t.Fatalf("req=%d: grown cap=%d, want %d", tc.req, cap(grown), tc.wantClass)
			}
		}
		// Base identity at start and last byte inside object.
		if got := hgcBase(p); got != p {
			t.Fatalf("req=%d: Base(start)=%p, want %p", tc.req, got, p)
		}
		last := unsafe.Add(p, tc.req-1)
		if got := hgcBase(last); got != p {
			t.Fatalf("req=%d: Base(last)=%p, want %p", tc.req, got, p)
		}
		// Go zero-capacity end slice preserves base and never points into next slot.
		endSlice := buf[len(buf):len(buf)]
		if len(endSlice) != 0 || cap(endSlice) != 0 {
			t.Fatalf("req=%d: endSlice len=%d cap=%d", tc.req, len(endSlice), cap(endSlice))
		}
		if unsafe.SliceData(endSlice) != unsafe.SliceData(buf) {
			t.Fatalf("req=%d: endSlice data=%p, want original base %p", tc.req, unsafe.SliceData(endSlice), unsafe.SliceData(buf))
		}
		buf[0] = 0x5A
		buf[tc.req-1] = 0xA5
		runtime.KeepAlive(buf)
	}
}

func TestExactSmallNoScanAdjacentSlotsAndCrossSpanIdentity(t *testing.T) {
	// 1. Intra-span adjacent slots: 4096 B (2 slots per 8 KiB span)
	//    and cross-span adjacent objects: 8192 B, 16384 B, 24576 B, 32768 B (1 slot per span).
	for _, sz := range []int{4096, 8192, 16384, 24576, 32768} {
		const n = 32
		bufs := make([][]byte, n)
		for i := range bufs {
			b := make([]byte, sz)
			b[0] = byte(i + 1)
			b[sz-1] = byte(0xF0 ^ i)
			bufs[i] = b
		}
		foundAdjacent := false
		for i := 0; i < n; i++ {
			pi := uintptr(unsafe.Pointer(&bufs[i][0]))
			for j := 0; j < n; j++ {
				if i == j {
					continue
				}
				pj := uintptr(unsafe.Pointer(&bufs[j][0]))
				if pj-pi == uintptr(sz) {
					foundAdjacent = true
					if got := uintptr(hgcBase(unsafe.Pointer(pi + uintptr(sz) - 1))); got != pi {
						t.Fatalf("sz=%d: Base(pi+sz-1)=%x, want %x", sz, got, pi)
					}
					if got := uintptr(hgcBase(unsafe.Pointer(pi + uintptr(sz)))); got != pj {
						t.Fatalf("sz=%d: Base(pi+sz)=%x, want adjacent object %x", sz, got, pj)
					}
				}
			}
		}
		if !foundAdjacent {
			t.Fatalf("sz=%d: expected at least one adjacent pair with exact %d B spacing", sz, sz)
		}
		runtime.KeepAlive(bufs)
	}

	// 2. Holding live pointer to slot B (== A + 4096 inside same span) MUST NOT
	//    falsely retain dead slot A: A's weak.Pointer clears and finalizer runs!
	type box4k [4096]byte
	var finFired atomic.Int32
	var liveB *box4k
	var weakA weak.Pointer[box4k]

	func() {
		arr := make([]*box4k, 16)
		for i := range arr {
			arr[i] = new(box4k)
			arr[i][0] = byte(i + 1)
		}
		var pairA, pairB *box4k
		for i := 0; i < len(arr) && pairA == nil; i++ {
			pi := uintptr(unsafe.Pointer(arr[i]))
			si := hgcSpanStart(unsafe.Pointer(arr[i]))
			for j := 0; j < len(arr); j++ {
				if uintptr(unsafe.Pointer(arr[j])) == pi+4096 && hgcSpanStart(unsafe.Pointer(arr[j])) == si {
					pairA, pairB = arr[i], arr[j]
					break
				}
			}
		}
		if pairA == nil || pairB == nil {
			t.Fatal("failed to find intra-span adjacent 4096-byte boxes")
		}
		weakA = weak.Make(pairA)
		runtime.SetFinalizer(pairA, func(*box4k) {
			finFired.Add(1)
		})
		liveB = pairB
	}()

	for i := 0; i < 12 && (weakA.Value() != nil || finFired.Load() == 0); i++ {
		churnHeap(4)
		runtime.GC()
		time.Sleep(5 * time.Millisecond)
	}
	if weakA.Value() != nil {
		t.Fatal("adjacent slot B (== A+4096) falsely retained dead slot A's weak.Pointer")
	}
	if finFired.Load() != 1 {
		t.Fatalf("dead slot A finalizer count = %d, want 1", finFired.Load())
	}
	if liveB == nil || liveB[0] == 0 {
		t.Fatal("live adjacent slot B corrupted")
	}
	runtime.KeepAlive(liveB)

	// 3. Cross-span 8192 B adjacent boxes: explicitly require pairA and pairB to
	//    belong to DIFFERENT spans (6 slots/span = 48 KiB) while pairB == pairA + 8192,
	//    and verify live next span B does NOT retain dead previous span A.
	type box8k [8192]byte
	var fin8k atomic.Int32
	var live8B *box8k
	var weak8A weak.Pointer[box8k]

	func() {
		byAddr := make(map[uintptr]*box8k, 256)
		var pairA, pairB *box8k
		for i := 0; i < 4096 && pairA == nil; i++ {
			b := new(box8k)
			b[0] = byte(i + 1)
			p := uintptr(unsafe.Pointer(b))
			byAddr[p] = b
			sb := hgcSpanStart(unsafe.Pointer(b))
			if prev, ok := byAddr[p-8192]; ok {
				sp := hgcSpanStart(unsafe.Pointer(prev))
				if sp != nil && sb != nil && sp != sb {
					pairA, pairB = prev, b
					break
				}
			}
			if next, ok := byAddr[p+8192]; ok {
				sn := hgcSpanStart(unsafe.Pointer(next))
				if sb != nil && sn != nil && sb != sn {
					pairA, pairB = b, next
					break
				}
			}
		}
		if pairA == nil || pairB == nil {
			t.Fatal("failed to find cross-span adjacent 8192-byte objects (distinct span starts)")
		}
		if hgcSpanStart(unsafe.Pointer(pairA)) == hgcSpanStart(unsafe.Pointer(pairB)) {
			t.Fatal("pairA and pairB unexpectedly share the same span")
		}
		if got := hgcBase(unsafe.Pointer(uintptr(unsafe.Pointer(pairA)) + 8192)); got != unsafe.Pointer(pairB) {
			t.Fatalf("cross-span Base(pairA+8192)=%p, want pairB %p", got, pairB)
		}
		weak8A = weak.Make(pairA)
		runtime.SetFinalizer(pairA, func(*box8k) {
			fin8k.Add(1)
		})
		live8B = pairB
	}()

	for i := 0; i < 12 && (weak8A.Value() != nil || fin8k.Load() == 0); i++ {
		churnHeap(4)
		runtime.GC()
		time.Sleep(5 * time.Millisecond)
	}
	if weak8A.Value() != nil {
		t.Fatal("adjacent 8 KiB span B falsely retained dead span A's weak.Pointer")
	}
	if fin8k.Load() != 1 {
		t.Fatalf("dead 8 KiB span A finalizer count = %d, want 1", fin8k.Load())
	}
	if live8B == nil || live8B[0] == 0 {
		t.Fatal("live adjacent 8 KiB span B corrupted")
	}
	runtime.KeepAlive(live8B)
}
