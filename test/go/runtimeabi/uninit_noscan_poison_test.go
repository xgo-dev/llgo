package runtimeabi

import (
	"bytes"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

const poisonByte byte = 0xA5

//go:noinline
func escapeBytes(b []byte) []byte { return b }

//go:noinline
func escapeAny(v any) any { return v }

//go:noinline
func escapeMakeBytes(n, c int) []byte { return make([]byte, n, c) }

//go:noinline
func escapeSliceByteToString(b []byte) string { return string(b) }

//go:noinline
func escapeStringToSliceByte(s string) []byte { return []byte(s) }

//go:noinline
func escapeConcat(a, b string) string { return a + b }

//go:noinline
func escapeGrowFused(s []byte, n int) []byte { return append(s, make([]byte, n)...) }

var poisonSizes = []int{
	1, 7, 8, 9, 15, 16, 24, 31, 32, 48, 63, 64, 96, 127, 128,
	192, 255, 256, 384, 511, 512,
	513, 768, 1024, 1536, 2048, 3072, 4096, 6144, 8192, 12288, 16384, 24576, 32768,
	32769, 49152, 65536, 98304, 131072,
}

var partialAnchors [][]byte

// poisonHeap fills recycled idle spans (100%-dead) and partial spans (50%-live)
// across tiny, small, medium, and large classes with 0xA5, then collects them.
func poisonHeap() {
	partialAnchors = nil
	for _, sz := range poisonSizes {
		count := 32
		if sz >= 16384 {
			count = 6
		}
		if sz > 32768 {
			count = 3
		}
		// 1. Fully dead spans -> recycled via gcIdleSmall* / gcIdleLarge.
		for i := 0; i < count; i++ {
			b := escapeMakeBytes(sz, sz)
			for j := range b {
				b[j] = poisonByte
			}
		}
		// 2. Half-live partial spans -> recycled via gcPartialSpans.
		if sz <= 32768 {
			for i := 0; i < count; i++ {
				b := escapeMakeBytes(sz, sz)
				for j := range b {
					b[j] = poisonByte
				}
				if i%2 == 0 {
					partialAnchors = append(partialAnchors, b)
				}
			}
		}
	}
	runtime.GC()
	runtime.GC()
}

func assertAllZero(t *testing.T, label string, b []byte) {
	t.Helper()
	for i, v := range b {
		if v != 0 {
			t.Fatalf("%s: leaked non-zero byte 0x%02x at offset %d (len=%d cap=%d)", label, v, i, len(b), cap(b))
		}
	}
}

func TestUninitNoScanDirtyHeapPoison(t *testing.T) {
	poisonHeap()
	defer func() { partialAnchors = nil }()

	// 1. Mix uninit allocations (which refill dirty noscan TLABs) immediately
	//    before needZero allocations in the exact same size classes.
	for _, sz := range poisonSizes {
		src := bytes.Repeat([]byte{'K'}, sz)
		s := escapeSliceByteToString(src)
		if len(s) != sz || s[0] != 'K' || s[sz-1] != 'K' {
			t.Fatalf("string([]byte) len=%d mismatch", sz)
		}
		// Mutate source after conversion; string must remain immutable.
		src[0] = 'X'
		if s[0] != 'K' {
			t.Fatalf("string([]byte) aliased source slice at sz=%d", sz)
		}

		// Immediately allocate zeroed slice from the same class & verify all zeros.
		z := escapeMakeBytes(0, sz)
		assertAllZero(t, "make(0,cap) after uninit", z[:cap(z)])
		z2 := escapeMakeBytes(sz, sz)
		assertAllZero(t, "make(sz,sz) after uninit", z2[:cap(z2)])
	}

	poisonHeap()

	// 2. Verify []byte(s), reslice-to-cap, string concatenation, and rune conversions.
	for _, sz := range poisonSizes {
		srcStr := strings.Repeat("Z", sz)
		bs := escapeStringToSliceByte(srcStr)
		if len(bs) != sz || cap(bs) < sz {
			t.Fatalf("[]byte(s) sz=%d got len=%d cap=%d", sz, len(bs), cap(bs))
		}
		for i := 0; i < sz; i++ {
			if bs[i] != 'Z' {
				t.Fatalf("[]byte(s) sz=%d byte[%d]=0x%02x want 'Z'", sz, i, bs[i])
			}
		}
		if cap(bs) > len(bs) {
			assertAllZero(t, "[]byte(s) tail [len:cap]", bs[len(bs):cap(bs)])
		}

		half := sz / 2
		a := strings.Repeat("A", half)
		b := strings.Repeat("B", sz-half)
		cat := escapeConcat(a, b)
		if len(cat) != sz || (half > 0 && cat[0] != 'A') || (sz-half > 0 && cat[sz-1] != 'B') {
			t.Fatalf("concat sz=%d mismatch", sz)
		}
	}

	// Rune conversions across small/medium/large dirty spans.
	poisonHeap()
	for _, n := range []int{4, 16, 128, 1024, 12000} {
		in := strings.Repeat("a", n)
		rs := []rune(in)
		if len(rs) != n || cap(rs) != n {
			t.Fatalf("[]rune(s) n=%d len=%d cap=%d", n, len(rs), cap(rs))
		}
		for i, r := range rs {
			if r != 'a' {
				t.Fatalf("[]rune(s) n=%d rs[%d]=%d", n, i, r)
			}
		}
		out := string(rs)
		if out != in {
			t.Fatalf("string([]rune) n=%d mismatch", n)
		}
	}

	// 3. Verify append / growsliceNoScan + reslice-to-cap across all sizes,
	//    including fused append(s, make([]byte, n)...), slices.Grow, and reflect.Append.
	poisonHeap()
	for _, sz := range poisonSizes {
		base := escapeBytes([]byte{1, 2, 3})
		add := bytes.Repeat([]byte{7}, sz)
		grown := append(base, add...)
		if grown[0] != 1 || grown[1] != 2 || grown[2] != 3 {
			t.Fatalf("growslice prefix corrupted at sz=%d", sz)
		}
		for i := 3; i < 3+sz; i++ {
			if grown[i] != 7 {
				t.Fatalf("growslice payload corrupted at sz=%d idx=%d", sz, i)
			}
		}
		assertAllZero(t, "growslice tail [len:cap]", grown[len(grown):cap(grown)])

		// Fused append(s, make([]byte, sz)...) relies on growslice zeroing [oldLen:cap].
		fused := escapeGrowFused(escapeBytes([]byte{9, 8}), sz)
		if fused[0] != 9 || fused[1] != 8 {
			t.Fatalf("fused append prefix corrupted at sz=%d", sz)
		}
		assertAllZero(t, "fused append [oldLen:cap]", fused[2:cap(fused)])

		// slices.Grow must never expose poison when resliced to cap.
		sg := slices.Grow(escapeBytes([]byte{4, 5}), sz)
		if sg[0] != 4 || sg[1] != 5 {
			t.Fatalf("slices.Grow prefix corrupted at sz=%d", sz)
		}
		assertAllZero(t, "slices.Grow [len:cap]", sg[len(sg):cap(sg)])
	}

	// reflect.Append on noscan and scan slices.
	poisonHeap()
	rv := reflect.ValueOf(escapeBytes([]byte{11, 22}))
	for i := 0; i < 200; i++ {
		rv = reflect.Append(rv, reflect.ValueOf(byte(33)))
	}
	rb := rv.Bytes()
	if rb[0] != 11 || rb[1] != 22 || rb[201] != 33 {
		t.Fatal("reflect.Append corrupted payload")
	}
	assertAllZero(t, "reflect.Append tail [len:cap]", rb[len(rb):cap(rb)])

	// 4. Verify strings.Builder (bytealg.MakeNoZero), bytes.Buffer, and convT boxing.
	poisonHeap()
	for _, sz := range []int{16, 64, 512, 4096, 65536} {
		var sb strings.Builder
		chunk := strings.Repeat("q", 13)
		for sb.Len() < sz {
			sb.WriteString(chunk)
		}
		got := sb.String()
		for i := 0; i < len(got); i++ {
			if got[i] != 'q' {
				t.Fatalf("strings.Builder sz=%d byte[%d]=0x%02x", sz, i, got[i])
			}
		}

		var bb bytes.Buffer
		for bb.Len() < sz {
			bb.WriteString(chunk)
		}
		bGot := bb.Bytes()
		for i := 0; i < len(bGot); i++ {
			if bGot[i] != 'q' {
				t.Fatalf("bytes.Buffer sz=%d byte[%d]=0x%02x", sz, i, bGot[i])
			}
		}
	}

	type bigNoScan struct {
		a [64]uint64
		b [32]byte
	}
	var wantBox bigNoScan
	wantBox.a[0] = 0x1122334455667788
	wantBox.a[63] = 0x8877665544332211
	wantBox.b[31] = 0x7E
	boxed := escapeAny(wantBox)
	if gotBox := boxed.(bigNoScan); gotBox != wantBox {
		t.Fatalf("convT noscan mismatch: got %+v want %+v", gotBox, wantBox)
	}

	// 5. Verify pointer-bearing (scan) allocations remain strictly zeroed.
	type scanNode struct {
		next *scanNode
		ptr  *int
		pad  [48]byte
	}
	for i := 0; i < 256; i++ {
		n := new(scanNode)
		for j := range n.pad {
			n.pad[j] = poisonByte
		}
		v := i
		n.ptr = &v
		_ = escapeAny(n)
	}
	runtime.GC()
	runtime.GC()
	for i := 0; i < 256; i++ {
		n := new(scanNode)
		if n.next != nil || n.ptr != nil {
			t.Fatalf("scan struct leaked non-nil pointer")
		}
		assertAllZero(t, "scan struct pad", n.pad[:])
	}
	for _, n := range []int{4, 32, 256, 4096} {
		ps := make([]*int, 0, n)
		full := ps[:cap(ps)]
		for i, p := range full {
			if p != nil {
				t.Fatalf("make([]*int, 0, %d) leaked non-nil pointer at %d", n, i)
			}
		}
	}
}

func TestUninitNoScanConcurrentGCStress(t *testing.T) {
	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)

	var stop atomic.Bool
	var wg sync.WaitGroup

	// Background concurrent GC hammer.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 25; i++ {
			runtime.GC()
		}
		stop.Store(true)
	}()

	sizes := []int{16, 48, 256, 1024, 8192, 49152}
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			type ptrWrap struct {
				p   *int
				tag [24]byte
			}
			for iter := 0; !stop.Load() && iter < 400; iter++ {
				sz := sizes[(iter+id)%len(sizes)]

				// Poison allocation.
				p := escapeMakeBytes(sz, sz)
				for i := range p {
					p[i] = poisonByte
				}

				// Uninit allocations under concurrent GC.
				s := escapeSliceByteToString(p)
				if len(s) != sz || s[0] != poisonByte || s[sz-1] != poisonByte {
					t.Errorf("concurrent string([]byte) corrupted sz=%d", sz)
					return
				}
				b := escapeStringToSliceByte(s)
				if len(b) != sz || b[0] != poisonByte || b[sz-1] != poisonByte {
					t.Errorf("concurrent []byte(string) corrupted sz=%d", sz)
					return
				}
				c := escapeConcat(s[:sz/2], s[sz/2:])
				if len(c) != sz || c[0] != poisonByte || c[sz-1] != poisonByte {
					t.Errorf("concurrent concat corrupted sz=%d", sz)
					return
				}

				// Zeroed allocation immediately after uninit on same class.
				z := escapeMakeBytes(0, sz)
				zf := z[:cap(z)]
				for i, v := range zf {
					if v != 0 {
						t.Errorf("concurrent make leaked 0x%02x at sz=%d off=%d", v, sz, i)
						return
					}
				}

				// GrowSlice tail zero check.
				g := append(escapeBytes([]byte{1, 2}), b[:min(sz, 64)]...)
				for i, v := range g[len(g):cap(g)] {
					if v != 0 {
						t.Errorf("concurrent growslice tail leaked 0x%02x at sz=%d off=%d", v, sz, i)
						return
					}
				}

				// Pointer-bearing allocation under concurrent GC.
				pw := new(ptrWrap)
				if pw.p != nil || pw.tag[0] != 0 || pw.tag[23] != 0 {
					t.Errorf("concurrent scan alloc not zeroed")
					return
				}
				x := iter
				pw.p = &x
				_ = escapeAny(pw)
			}
		}(w)
	}
	wg.Wait()
}
