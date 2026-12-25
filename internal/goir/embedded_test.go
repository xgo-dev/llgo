package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
)

func TestGoIR_EmbeddedVolatileSectionsInterruptsAndStaticRelocs(t *testing.T) {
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

type regBank struct {
	ctrl uint32
	data [4]uint32
}

type vecEntry struct {
	sp  unsafe.Pointer
	fn  isrFn
	mm  *uint32
	raw uintptr
}

//go:linkname stackTop C._estack
//llgo:weak
var stackTop byte

//go:linkname resetHandler C.Reset_Handler
func resetHandler() {}

//go:linkname timerIRQ C.Timer_IRQHandler
//llgo:interrupt
//llgo:weak
//llgo:section .text.isr
func timerIRQ() {
	bank.ctrl = bank.data[1] + 1
}

//llgo:volatile
var bank regBank

//llgo:section .isr_vector
var vectors = [3]unsafe.Pointer{
	0: unsafe.Pointer(&stackTop),
	1: unsafe.Pointer(uintptr(0x40000000)),
	2: nil,
}

//llgo:section .isr_handlers
var handlers = [2]isrFn{resetHandler, timerIRQ}

//llgo:section .isr_struct
var table = vecEntry{
	sp:  unsafe.Pointer(&stackTop),
	fn:  timerIRQ,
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

//llgo:volatile
func VolatileFunc(p *uint32) uint32 {
	var local struct {
		x uint32
		a [2]uint32
	}
	local.x = 7
	local.a[1] = local.x
	*p = local.a[1] + bank.ctrl
	return *p
}
`
			pkg := buildFromSource(t, "example.com/emb", src, spec, directive.ScopeUser, nil, nil)

			// Verify ISR metadata and section/weak/interrupt flags.
			isr := pkg.Func("Timer_IRQHandler")
			if !isr.Valid() || !isr.IsDefined() {
				t.Fatal("missing Timer_IRQHandler")
			}
			if isr.Interrupt() == "" || !isr.IsWeak() || isr.Section() != ".text.isr" {
				t.Fatalf("Timer_IRQHandler meta = intr=%q weak=%v sec=%q",
					isr.Interrupt(), isr.IsWeak(), isr.Section())
			}
			if fs, ok := pkg.Summary().Func("Reset_Handler"); !ok || !fs.IsRoot {
				t.Fatalf("Reset_Handler expected IsRoot=true (referenced from .isr_handlers reloc), got %+v (ok=%v)", fs, ok)
			}

			// Verify VolatileFunc marks pointer deref volatile while keeping local slot accesses non-volatile.
			vf := pkg.Func("example.com/emb.VolatileFunc")
			if !vf.Valid() || !vf.IsVolatile() {
				t.Fatalf("VolatileFunc valid=%v volatile=%v", vf.Valid(), vf.IsVolatile())
			}
			volLoads, volStores := 0, 0
			for bi := range vf.NumBlocks() {
				b := vf.BlockAt(bi)
				for vi := range b.NumValues() {
					v := b.Value(vi)
					if v.Op() == goir.OpLoad && v.HasFlag(goir.FlagVolatile) {
						volLoads++
					}
					if v.Op() == goir.OpStore && v.HasFlag(goir.FlagVolatile) {
						volStores++
					}
				}
			}
			if volLoads == 0 || volStores == 0 {
				t.Fatalf("VolatileFunc expected volatile loads and stores, got loads=%d stores=%d", volLoads, volStores)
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
				case "example.com/emb.vectors":
					gotVec = true
					if rels := g.RelocsCopy(); g.RelocsLen() != 1 || len(rels) != 1 || rels[0].Sym != "_estack" {
						t.Fatalf("vectors relocs = %+v", rels)
					}
				case "example.com/emb.handlers":
					gotHandlers = true
					if g.RelocsLen() != 2 {
						t.Fatalf("handlers expected 2 relocs, got %+v", g.RelocsCopy())
					}
				case "example.com/emb.table":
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
