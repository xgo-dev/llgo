package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
)

// TestStaticConstByteSliceAndArrayFolding verifies constant string->[]byte
// conversions and pure-constant global composite tables fold cleanly.
func TestStaticConstByteSliceAndArrayFolding(t *testing.T) {
	const src = `package fold

var table = [4]byte{1, 2, 3, 4}
var bytesSlice = []byte{9, 8, 7}

type buf []byte

func ConvertAndAppend(b *buf) []byte {
	const hello = "hello"
	p := []byte(hello)
	*b = append(*b, p...)
	return []byte(*b)
}
`
	pkg := buildFromSource(t, "example.com/fold", src, nil, directive.ScopeUser, nil, nil)
	var sawTable, sawSlice bool
	for i := range pkg.NumGlobals() {
		g := pkg.Global(i)
		switch g.Sym {
		case "example.com/fold.table":
			sawTable = true
			if got := string(g.DataCopy()); got != "\x01\x02\x03\x04" {
				t.Fatalf("folded array global data = %x, want 01020304", g.DataCopy())
			}
		case "example.com/fold.bytesSlice":
			sawSlice = true
			if got := string(g.DataCopy()); got != "\x09\x08\x07" {
				t.Fatalf("folded slice global data = %x, want 090807", g.DataCopy())
			}
		}
	}
	if !sawTable || !sawSlice {
		t.Fatalf("missing folded globals: table=%v slice=%v", sawTable, sawSlice)
	}
	fn := pkg.Func("example.com/fold.ConvertAndAppend")
	if !fn.IsDefined() {
		t.Fatal("missing ConvertAndAppend")
	}
	// Verify named-slice ellipsis append marks auxInt=1 on OpSliceAppend.
	sawEllipsisAppend := false
	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op() == goir.OpSliceAppend && v.AuxInt() == 1 {
				sawEllipsisAppend = true
			}
		}
	}
	if !sawEllipsisAppend {
		t.Fatalf("expected OpSliceAppend with ellipsis auxInt=1 in:\n%s", fn.String())
	}
}

// TestSummaryDeclFlagAndPublishLeafFrameSuspend verifies that bodyless external
// declarations set FuncSummary.IsDecl=true (so Stage 3 IPA lets cross-package
// //go:linkname definitions override them) and that runtime.rtPublishLeafFrame
// seeds LocalSuspend=true for stackless scheduler leaf primitives.
func TestSummaryDeclFlagAndPublishLeafFrameSuspend(t *testing.T) {
	declPkg := buildFromSource(t, "sync", `package sync

func runtime_notifyListWait(l uintptr, t uint32)

func Wait(l uintptr, t uint32) {
	runtime_notifyListWait(l, t)
}
`, nil, directive.ScopeUser, nil, nil)
	declSum := declPkg.Summary()
	fsDecl, ok := declSum.Func("sync.runtime_notifyListWait")
	if !ok || !fsDecl.IsDecl {
		t.Fatalf("expected bodyless sync.runtime_notifyListWait to have IsDecl=true, got %+v (ok=%v)", fsDecl, ok)
	}
	fsWait, ok := declSum.Func("sync.Wait")
	if !ok || fsWait.IsDecl {
		t.Fatalf("expected defined sync.Wait to have IsDecl=false, got %+v (ok=%v)", fsWait, ok)
	}

	rtPkg := buildFromSource(t, "runtime", `package runtime

//go:nosplit
func rtPublishLeafFrame(frame uintptr, pc uintptr) {
	_, _ = frame, pc
}

//go:nosplit
func rtNotifyWait(l uintptr, t uint32) {
	rtPublishLeafFrame(l, uintptr(t))
}
`, nil, directive.ScopeRuntime, nil, nil)
	rtSum := rtPkg.Summary()
	fsPub, ok := rtSum.Func("runtime.rtPublishLeafFrame")
	if !ok || !fsPub.LocalSuspend || fsPub.IsDecl {
		t.Fatalf("expected runtime.rtPublishLeafFrame LocalSuspend=true IsDecl=false, got %+v (ok=%v)", fsPub, ok)
	}
	fsNotify, ok := rtSum.Func("runtime.rtNotifyWait")
	if !ok || !fsNotify.LocalSuspend {
		t.Fatalf("expected caller of rtPublishLeafFrame to have LocalSuspend=true, got %+v (ok=%v)", fsNotify, ok)
	}
}

// TestGenericUnsafeSizeofAlignofOffsetof verifies that unsafe.Sizeof,
// unsafe.Alignof, and unsafe.Offsetof inside generic instantiations (where
// go/types leaves tv.Value == nil on the uninstantiated AST, as in Go 1.27
// internal/strconv.shortFloat[F]) resolve against the substituted concrete type.
func TestGenericUnsafeSizeofAlignofOffsetof(t *testing.T) {
	const src = `package genunsafe

import "unsafe"

type pair[T any] struct {
	Tag byte
	Val T
}

func sizeOf[T float32 | float64]() uintptr {
	return unsafe.Sizeof(T(0))
}

func alignOf[T float32 | float64]() uintptr {
	return unsafe.Alignof(T(0))
}

func offsetOf[T float32 | float64]() uintptr {
	var p pair[T]
	return unsafe.Offsetof(p.Val)
}

func Use() uintptr {
	return sizeOf[float64]() + alignOf[float64]() + offsetOf[float64]() + sizeOf[float32]()
}
`
	pkg := buildFromSource(t, "example.com/genunsafe", src, nil, directive.ScopeUser, nil, nil)
	assertConstRet := func(sym string, want int64) {
		t.Helper()
		fn := pkg.Func(sym)
		if !fn.IsDefined() {
			t.Fatalf("missing instantiated func %s", sym)
		}
		found := false
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op() == goir.OpConstInt && v.AuxInt() == want {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("%s did not emit OpConstInt(%d):\n%s", sym, want, fn.String())
		}
	}
	assertConstRet("example.com/genunsafe.sizeOf[float64]", 8)
	assertConstRet("example.com/genunsafe.alignOf[float64]", 8)
	assertConstRet("example.com/genunsafe.offsetOf[float64]", 8)
	assertConstRet("example.com/genunsafe.sizeOf[float32]", 4)
}

// TestClosureEnvEmittedBeforeParamAllocs verifies that OpClosureEnv is emitted
// in b0 before any parameter OpAlloc/OpHeapAlloc so runtime.getClosureCtx reads
// gTLS.closureCtx before any entry allocation can trigger GC or clobber TLS.
func TestClosureEnvEmittedBeforeParamAllocs(t *testing.T) {
	const src = `package cloord

var sink *int

func Make(x int) func(p int) int {
	return func(p int) int {
		sink = &p
		return x + p
	}
}
`
	pkg := buildFromSource(t, "example.com/cloord", src, nil, directive.ScopeUser, nil, nil)
	fn := pkg.Func("example.com/cloord.Make$func1")
	if !fn.IsDefined() {
		t.Fatalf("missing closure func")
	}
	b0 := fn.BlockAt(0)
	envIdx := -1
	firstAllocIdx := -1
	for vi := range b0.NumValues() {
		op := b0.Value(vi).Op()
		if op == goir.OpClosureEnv && envIdx < 0 {
			envIdx = vi
		}
		if (op == goir.OpAlloc || op == goir.OpHeapAlloc) && firstAllocIdx < 0 {
			firstAllocIdx = vi
		}
	}
	if envIdx < 0 {
		t.Fatalf("expected OpClosureEnv in b0:\n%s", fn.String())
	}
	if firstAllocIdx >= 0 && envIdx > firstAllocIdx {
		t.Fatalf("OpClosureEnv (idx %d) must precede first entry alloc (idx %d):\n%s", envIdx, firstAllocIdx, fn.String())
	}
}

// TestSmallStructMem2RegPromoted verifies that non-address-taken small structs
// (<= 64B) accessed strictly via whole-value load/store are promoted out of
// OpAlloc by Stage 2 runMem2Reg instead of leaving redundant stack ranges.
func TestSmallStructMem2RegPromoted(t *testing.T) {
	const src = `package ssaagg

type Pair struct {
	A *int
	B int
}

func PassThrough(p Pair) Pair {
	q := p
	return q
}
`
	pkg := buildFromSource(t, "example.com/ssaagg", src, nil, directive.ScopeUser, nil, nil)
	fn := pkg.Func("example.com/ssaagg.PassThrough")
	if got := countOp(fn, goir.OpAlloc); got != 0 {
		t.Fatalf("PassThrough should promote small whole-value struct slots via mem2reg, got %d OpAlloc:\n%s", got, fn.String())
	}
}

// TestBoxedImplsRetainsFullMethodSetForI2ISoundness verifies that boxing a
// concrete type into a non-empty interface records its full method set in
// RawSummary.BoxedImpls (not only the initial interface's methods), keeping
// closed-world devirtualization sound across downstream I2I assertions such as
// `r.(flate.Reader)` on an `io.Reader` holding `*bytes.Reader`.
func TestBoxedImplsRetainsFullMethodSetForI2ISoundness(t *testing.T) {
	const src = `package i2isound

type Reader interface {
	Read([]byte) (int, error)
}

type Buf struct{}

func (*Buf) Read(p []byte) (int, error) { return 0, nil }
func (*Buf) ReadByte() (byte, error)    { return 0, nil }

func BoxAsReader(b *Buf) Reader { return b }
`
	pkg := buildFromSource(t, "example.com/i2isound", src, nil, directive.ScopeUser, nil, nil)
	sum := pkg.Summary()
	if sum == nil {
		t.Fatal("missing RawSummary")
	}
	var sawRead, sawReadByte bool
	for _, bi := range sum.BoxedImpls {
		if bi.ConcreteMethod == "(*example.com/i2isound.Buf).Read" {
			sawRead = true
		}
		if bi.ConcreteMethod == "(*example.com/i2isound.Buf).ReadByte" {
			sawReadByte = true
		}
	}
	if !sawRead || !sawReadByte {
		t.Fatalf("expected both Read and ReadByte in BoxedImpls (sawRead=%v, sawReadByte=%v): %+v",
			sawRead, sawReadByte, sum.BoxedImpls)
	}
}
