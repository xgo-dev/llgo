package runtimeabi

import (
	"bytes"
	"strings"
	"testing"
)

//go:noinline
func makeCopyBytes(src []byte) []byte {
	dst := make([]byte, len(src))
	copy(dst, src)
	return dst
}

//go:noinline
func makeCopyString(s string) []byte {
	dst := make([]byte, len(s))
	copy(dst, s)
	return dst
}

//go:noinline
func makeCopyInt64(src []int64) []int64 {
	dst := make([]int64, len(src))
	copy(dst, src)
	return dst
}

//go:noinline
func makeCopyConst4096(src []byte) []byte {
	if len(src) >= 4096 {
		dst := make([]byte, 4096)
		copy(dst, src)
		return dst
	}
	return nil
}

//go:noinline
func makeCopyPartialGuard(src []byte) []byte {
	dst := make([]byte, len(src)+17)
	copy(dst, src)
	return dst
}

//go:noinline
func makeCopyExtraCapGuard(src []byte) []byte {
	dst := make([]byte, len(src), len(src)+32)
	copy(dst, src)
	return dst
}

//go:noinline
func makeCopyDynamicLen(src []byte, n int) []byte {
	dst := make([]byte, n)
	copy(dst, src)
	return dst
}

func TestUninitMakeCopyDirtyHeapPoison(t *testing.T) {
	poisonHeap()
	defer func() { partialAnchors = nil }()

	// Zero-length make([]byte, len(empty)) must stay non-nil with len=cap=0.
	if empty := makeCopyBytes(nil); empty == nil || len(empty) != 0 || cap(empty) != 0 {
		t.Fatalf("makeCopyBytes(nil) = nil:%v len:%d cap:%d, want non-nil empty", empty == nil, len(empty), cap(empty))
	}
	if emptyStr := makeCopyString(""); emptyStr == nil || len(emptyStr) != 0 || cap(emptyStr) != 0 {
		t.Fatalf("makeCopyString(\"\") = nil:%v len:%d cap:%d, want non-nil empty", emptyStr == nil, len(emptyStr), cap(emptyStr))
	}

	// Positive full-overwrite make+copy across tiny, small, medium, and large classes.
	for _, sz := range poisonSizes {
		src := bytes.Repeat([]byte{byte(sz&0x3f) + 1}, sz)
		dst := makeCopyBytes(src)
		if len(dst) != sz || cap(dst) != sz || !bytes.Equal(dst, src) {
			t.Fatalf("makeCopyBytes(%d): mismatch len=%d cap=%d", sz, len(dst), cap(dst))
		}
		src[0] ^= 0xff
		if dst[0] == src[0] {
			t.Fatalf("makeCopyBytes(%d): aliased source buffer", sz)
		}

		s := strings.Repeat("Q", sz)
		if sb := makeCopyString(s); len(sb) != sz || cap(sb) != sz || string(sb) != s {
			t.Fatalf("makeCopyString(%d): mismatch len=%d cap=%d", sz, len(sb), cap(sb))
		}
		if sz >= 8 && sz%8 == 0 {
			n64 := sz / 8
			in64 := make([]int64, n64)
			for i := range in64 {
				in64[i] = int64(i)*31 + 7
			}
			out64 := makeCopyInt64(in64)
			if len(out64) != n64 || cap(out64) != n64 || out64[0] != in64[0] || out64[n64-1] != in64[n64-1] {
				t.Fatalf("makeCopyInt64(%d): mismatch", n64)
			}
		}
	}

	// Guarded constant-length copy(make([]byte, 4096), src).
	poisonHeap()
	src4k := bytes.Repeat([]byte{0x5C}, 4096+64)
	if dst4k := makeCopyConst4096(src4k); len(dst4k) != 4096 || cap(dst4k) != 4096 || !bytes.Equal(dst4k, src4k[:4096]) {
		t.Fatalf("makeCopyConst4096 mismatch")
	}

	// Partial-overwrite & extra-capacity allocations must still zero uncovered tails.
	poisonHeap()
	for _, sz := range []int{16, 512, 4096, 65536} {
		src := bytes.Repeat([]byte{0x33}, sz)
		part := makeCopyPartialGuard(src)
		if !bytes.Equal(part[:sz], src) {
			t.Fatalf("makeCopyPartialGuard(%d): prefix mismatch", sz)
		}
		assertAllZero(t, "makeCopyPartialGuard tail", part[sz:])

		ecap := makeCopyExtraCapGuard(src)
		if !bytes.Equal(ecap, src) {
			t.Fatalf("makeCopyExtraCapGuard(%d): prefix mismatch", sz)
		}
		assertAllZero(t, "makeCopyExtraCapGuard [len:cap]", ecap[len(ecap):cap(ecap)])
	}

	// Negative length must still panic.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("makeCopyDynamicLen(-1) did not panic")
			}
		}()
		_ = makeCopyDynamicLen([]byte{1, 2, 3}, -1)
	}()
}
