package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestInPlacePrefixResliceWriteBarrierElision(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	const src = `package reslicewb

type Buffer struct {
	buf   []byte
	other []byte
	str   string
}

//go:noinline
func clobber(b *Buffer) {
	b.buf = nil
}

// Positive 1: exact bytes.(*Buffer).tryGrowByReslice cross-block pattern.
func (b *Buffer) TryGrowByReslice(n int) (int, bool) {
	if l := len(b.buf); n <= cap(b.buf)-l {
		b.buf = b.buf[:l+n]
		return l, true
	}
	return 0, false
}

// Positive 2: same-block 2-index slice prefix reslice.
func (b *Buffer) ShrinkSlice2(n int) {
	b.buf = b.buf[:n]
}

// Positive 3: same-block 3-index slice prefix reslice (low == 0).
func (b *Buffer) ShrinkSlice3(n, m int) {
	b.buf = b.buf[:n:m]
}

// Positive 4: same-block string prefix reslice.
func (b *Buffer) ShrinkString(n int) {
	b.str = b.str[:n]
}

// Negative 1: non-zero low index changes base pointer -> must emit WB.
func (b *Buffer) AdvanceSlice(n int) {
	b.buf = b.buf[1:n]
}

// Negative 2: intervening call may clobber b.buf -> must emit WB.
func (b *Buffer) ClobberedReslice(n int) {
	s := b.buf
	clobber(b)
	b.buf = s[:n]
}

// Negative 3: different destination slot -> must emit WB.
func (b *Buffer) CopyPrefixToOther(n int) {
	b.other = b.buf[:n]
}
`
	pkg := buildGoIRFromSource(t, "example.com/reslicewb", src, spec, directive.ScopeUser)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target:             spec,
		GCCaps:             gc.ProfilePrecise.Caps(),
		InlineRuntimeHooks: true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	hasWBOps := func(fn *lir.Func) bool {
		for bi := range fn.NumBlocks() {
			blk := fn.Block(ssa.BlockID(bi))
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op == lir.OpCall && strings.Contains(v.AuxSym, "gcWriteBarrier") {
					return true
				}
				if v.Op == lir.OpSymAddr && v.AuxSym == "runtime.gcPhase" {
					return true
				}
			}
		}
		return false
	}

	countFieldStores := func(fn *lir.Func) (lenStores, capStores int) {
		for bi := range fn.NumBlocks() {
			blk := fn.Block(ssa.BlockID(bi))
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op == lir.OpStore && v.NumArgs() >= 1 {
					dst := v.Arg(0)
					if dst.Op == lir.OpFieldPtr {
						switch dst.AuxSym {
						case "slice.len", "str.len":
							lenStores++
						case "slice.cap":
							capStores++
						}
					}
				}
			}
		}
		return lenStores, capStores
	}

	for _, tc := range []struct {
		sym       string
		wantWB    bool
		wantLenSt int
		wantCapSt int
	}{
		{"(*example.com/reslicewb.Buffer).TryGrowByReslice", false, 1, 0},
		{"(*example.com/reslicewb.Buffer).ShrinkSlice2", false, 1, 0},
		{"(*example.com/reslicewb.Buffer).ShrinkSlice3", false, 1, 1},
		{"(*example.com/reslicewb.Buffer).ShrinkString", false, 1, 0},
		{"(*example.com/reslicewb.Buffer).AdvanceSlice", true, 0, 0},
		{"(*example.com/reslicewb.Buffer).ClobberedReslice", true, 0, 0},
		{"(*example.com/reslicewb.Buffer).CopyPrefixToOther", true, 0, 0},
	} {
		fn := cgu.Func(tc.sym)
		if fn == nil {
			t.Fatalf("missing LIR function %s", tc.sym)
		}
		if gotWB := hasWBOps(fn); gotWB != tc.wantWB {
			t.Errorf("%s: hasWBOps = %v, want %v", tc.sym, gotWB, tc.wantWB)
		}
		if !tc.wantWB {
			lenSt, capSt := countFieldStores(fn)
			if lenSt != tc.wantLenSt || capSt != tc.wantCapSt {
				t.Errorf("%s: field stores (len=%d, cap=%d), want (%d, %d)",
					tc.sym, lenSt, capSt, tc.wantLenSt, tc.wantCapSt)
			}
		}
	}
}
