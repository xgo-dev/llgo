package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func TestGoIR_InternalWeakAndStaticRelocs(t *testing.T) {
	for _, preset := range []string{"riscv32-none", "aarch64-none-elf"} {
		t.Run(preset, func(t *testing.T) {
			spec, err := target.Resolve("", "", preset)
			if err != nil {
				t.Fatal(err)
			}
			src := `package emb

import "unsafe"

//llgo:cdecl
type isrFn func()

type vecEntry struct {
	sp  unsafe.Pointer
	fn  isrFn
	mm  *uint32
	raw uintptr
}

//go:linkname stackTop C._estack
//llgointernal:weak
var stackTop byte

//go:linkname resetHandler C.Reset_Handler
func resetHandler() {}

//go:linkname weakHook C.Weak_Hook
//llgointernal:weak
func weakHook() {}

var vectors = [3]unsafe.Pointer{
	0: unsafe.Pointer(&stackTop),
	1: unsafe.Pointer(uintptr(0x40000000)),
	2: nil,
}

var handlers = [2]isrFn{resetHandler, weakHook}

var table = vecEntry{
	sp:  unsafe.Pointer(&stackTop),
	fn:  weakHook,
	mm:  (*uint32)(unsafe.Pointer(uintptr(0x40001000))),
	raw: uintptr(unsafe.Pointer(&stackTop)),
}

var (
	scBool  bool       = true
	scBoolF bool       = false
	scI8    int8       = -5
	scU8    uint8      = 7
	scI16   int16      = -100
	scU16   uint16     = 200
	scI32   int32      = -300
	scU32   uint32     = 400
	scI64   int64      = -500
	scU64   uint64     = 600
	scInt   int        = -42
	scUint  uint       = 42
	scF32   float32    = 1.5
	scF64   float64    = 2.5
	scC64   complex64  = 1 + 2i
	scC128  complex128 = 3 + 4i
	scStr   string     = "ok"
	scSlice []uint16   = []uint16{0: 10, 2: 30}
)
`
			pkg := buildFromSource(t, "runtime", src, spec, directive.ScopeRuntime, nil, nil)

			wh := pkg.Func("Weak_Hook")
			if !wh.Valid() || !wh.IsDefined() || !wh.IsWeak() {
				t.Fatalf("Weak_Hook valid=%v def=%v weak=%v", wh.Valid(), wh.IsDefined(), wh.IsWeak())
			}

			// Verify static relocations on vectors, handlers, and struct table.
			var gotStack, gotVec, gotHandlers, gotTable bool
			for gi := range pkg.NumGlobals() {
				g := pkg.Global(gi)
				switch g.Sym {
				case "_estack":
					gotStack = true
					if !g.External || !g.Weak {
						t.Fatalf("_estack expected External=true Weak=true, got %+v", g)
					}
				case "runtime.vectors":
					gotVec = true
					if rels := g.RelocsCopy(); g.RelocsLen() != 1 || len(rels) != 1 || rels[0].Sym != "_estack" {
						t.Fatalf("vectors relocs = %+v", rels)
					}
				case "runtime.handlers":
					gotHandlers = true
					if g.RelocsLen() != 2 {
						t.Fatalf("handlers expected 2 relocs, got %+v", g.RelocsCopy())
					}
				case "runtime.table":
					gotTable = true
					if g.RelocsLen() < 3 {
						t.Fatalf("table expected >= 3 relocs, got %+v", g.RelocsCopy())
					}
				}
			}
			if !gotStack || !gotVec || !gotHandlers || !gotTable {
				t.Fatalf("missing globals: stack=%v vec=%v handlers=%v table=%v", gotStack, gotVec, gotHandlers, gotTable)
			}
		})
	}
}
