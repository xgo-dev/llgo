package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestUnsafeStringAndSliceRootedAcrossSafepoint(t *testing.T) {
	spec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	src := `package unsaferoot

import "unsafe"

//go:noinline
func allocBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('A' + (i % 26))
	}
	return b
}

//go:noinline
func triggerSafepoint() {}

func KeepUnsafeString(n int) string {
	b := allocBytes(n)
	s := unsafe.String(unsafe.SliceData(b), len(b))
	triggerSafepoint()
	return s
}

func KeepUnsafeSlice(n int) []byte {
	b := allocBytes(n)
	sl := unsafe.Slice(unsafe.SliceData(b), len(b))
	triggerSafepoint()
	return sl
}

func AppendUnsafeString(dst []string, n int) []string {
	b := allocBytes(n)
	s := unsafe.String(unsafe.SliceData(b), len(b))
	return append(dst, s)
}

func KeepConstUnsafeString() string {
	s := unsafe.String(unsafe.StringData("const-literal"), 13)
	triggerSafepoint()
	return s
}
`
	cgu, err := lower.Run(buildMapPkg(t, spec, "example.com/unsaferoot", src), nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	// Count shadow-frame root slots spilled (non-null pointer stores into the
	// shadow frame passed to runtime.gcPush*) before the target safepoint.
	countShadowSpills := func(fn *lir.Func, beforeCallee string) (pushSym string, spills int) {
		var frameSlot ssa.ValueID = ssa.NoValue
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op == lir.OpCall && strings.HasPrefix(v.AuxSym, "runtime.gcPush") && v.NumArgs() >= 2 {
					pushSym = v.AuxSym
					frameSlot = v.ArgID(1)
				}
			}
		}
		if pushSym == "" || frameSlot == ssa.NoValue {
			return "", 0
		}
		fromFrame := map[ssa.ValueID]bool{frameSlot: true}
		seenCall := false
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op == lir.OpFieldPtr && v.NumArgs() >= 1 && fromFrame[v.ArgID(0)] {
					fromFrame[v.ID] = true
				}
				if v.Op == lir.OpCall && strings.Contains(v.AuxSym, beforeCallee) {
					seenCall = true
				}
				if !seenCall && v.Op == lir.OpStore && v.NumArgs() >= 2 && fromFrame[v.ArgID(0)] {
					dst := fn.Value(v.ArgID(0))
					if dst.Op == lir.OpFieldPtr && dst.AuxInt >= 16 {
						val := fn.Value(v.ArgID(1))
						if val.Op != lir.OpConstNull {
							spills++
						}
					}
				}
			}
		}
		return pushSym, spills
	}

	for _, tc := range []struct {
		sym       string
		callee    string
		minSpills int
	}{
		{"example.com/unsaferoot.KeepUnsafeString", "triggerSafepoint", 1},
		{"example.com/unsaferoot.KeepUnsafeSlice", "triggerSafepoint", 1},
		{"example.com/unsaferoot.AppendUnsafeString", "runtime.growslice", 2},
	} {
		fn := cgu.Func(tc.sym)
		if fn == nil {
			t.Fatalf("missing lowered function %s", tc.sym)
		}
		pushSym, spills := countShadowSpills(fn, tc.callee)
		if pushSym == "" || spills < tc.minSpills {
			t.Fatalf("%s before %s: pushSym=%q spills=%d, want non-empty pushSym and spills>=%d",
				tc.sym, tc.callee, pushSym, spills, tc.minSpills)
		}
	}

	// Verify a constant-string unsafe.String does not create spurious shadow frames.
	fnConst := cgu.Func("example.com/unsaferoot.KeepConstUnsafeString")
	if fnConst == nil {
		t.Fatal("missing KeepConstUnsafeString")
	}
	if pushSym, _ := countShadowSpills(fnConst, "triggerSafepoint"); pushSym != "" {
		t.Fatalf("KeepConstUnsafeString must not allocate a shadow frame for rodata unsafe.StringData literal, got %s", pushSym)
	}
}
