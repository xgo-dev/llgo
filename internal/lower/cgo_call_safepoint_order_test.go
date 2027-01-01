package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TestCCallShadowSpillsOrderedBeforeCStateEnter verifies that blocking C calls
// spill all live GC roots and stack ranges strictly BEFORE storing
// m.cState = CStateInC, emit zero shadow-frame writes while m.cState may be
// InC/DetachedSTW (including before runtime.exitsyscall), and never execute
// runtime.gcPop before m.cState transitions back to CStateGo.
func TestCCallShadowSpillsOrderedBeforeCStateEnter(t *testing.T) {
	src := `package main

import "unsafe"

//llgo:link extSleep C.ext_sleep
func extSleep(p unsafe.Pointer, n int32) int32 { return 0 }

type box struct {
	p *int
	v int
}

var sink int

func CallWithRoots(a, b *int) int {
	var local box
	local.p = a
	local.v = 7
	n := extSleep(unsafe.Pointer(&local), 1)
	return int(n) + *a + *b + *local.p + local.v
}

func main() {
	go func() { sink++ }()
	x, y := 10, 20
	sink = CallWithRoots(&x, &y)
}
`
	for _, tc := range []struct {
		goos, goarch string
	}{
		{"darwin", "arm64"},
		{"linux", "amd64"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			pkg := buildGoIRFromSource(t, "main", src, spec, directive.ScopeUser)
			facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{
				EntryID:           "main",
				EnableLoopPreempt: true,
			})
			cgu, err := lower.Run(pkg, facts, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}
			fn := cgu.Func("main.CallWithRoots")
			if fn == nil {
				t.Fatal("missing main.CallWithRoots")
			}

			// Collect shadow-frame pointer roots (gc_shadow_frame OpStackAlloc + derived addresses).
			shadowDerived := make(map[ssa.ValueID]bool)
			for bi := range fn.NumBlocks() {
				b := fn.Block(ssa.BlockID(bi))
				for vi := range b.NumValues() {
					v := b.Value(vi)
					if v.Op == lir.OpStackAlloc && v.AuxSym == "gc_shadow_frame" {
						shadowDerived[v.ID] = true
					}
				}
			}
			if len(shadowDerived) == 0 {
				t.Fatal("expected gc_shadow_frame allocation in main.CallWithRoots")
			}
			for changed := true; changed; {
				changed = false
				for bi := range fn.NumBlocks() {
					b := fn.Block(ssa.BlockID(bi))
					for vi := range b.NumValues() {
						v := b.Value(vi)
						if shadowDerived[v.ID] {
							continue
						}
						if (v.Op == lir.OpFieldPtr || v.Op == lir.OpGEP || v.Op == lir.OpBitCast) &&
							v.NumArgs() > 0 && shadowDerived[v.ArgID(0)] {
							shadowDerived[v.ID] = true
							changed = true
						}
					}
				}
			}

			isEnterStore := func(v *lir.Value) bool {
				if v.Op != lir.OpAtomicStore || v.AuxSym != "inCSince" || v.NumArgs() < 2 {
					return false
				}
				val := fn.Value(v.ArgID(1))
				return val.Op == lir.OpConstInt && val.AuxInt == int64(gc.CStateInC)
			}
			isExitTransition := func(v *lir.Value) bool {
				if v.Op == lir.OpCall && v.AuxSym == "runtime.exitsyscall" {
					return true
				}
				if v.Op == lir.OpAtomicCmpXchg && v.AuxSym == "inCSince" {
					return true
				}
				if v.Op == lir.OpAtomicStore && v.AuxSym == "inCSince" && v.NumArgs() >= 2 {
					val := fn.Value(v.ArgID(1))
					return val.Op == lir.OpConstInt && val.AuxInt == int64(gc.CStateGo)
				}
				return false
			}

			// Forward BFS tracking whether m.cState may be InC at each block/instruction.
			// State: 0 = Go, 1 = InC. Verify zero writes to gc_shadow_frame and zero
			// gcPush/gcPop calls on any path while in state InC.
			type blkState struct {
				bid ssa.BlockID
				inC bool
			}
			seen := make(map[blkState]bool)
			queue := []blkState{{bid: 0, inC: false}}
			seen[queue[0]] = true
			sawEnter := false
			sawPreEnterShadowWrite := false

			for len(queue) > 0 {
				cur := queue[0]
				queue = queue[1:]
				inC := cur.inC
				b := fn.Block(cur.bid)
				for vi := range b.NumValues() {
					v := b.Value(vi)
					if isEnterStore(v) {
						sawEnter = true
						inC = true
						continue
					}
					if v.Op == lir.OpStore && v.NumArgs() >= 1 && shadowDerived[v.ArgID(0)] {
						if inC {
							t.Fatalf("illegal store to gc_shadow_frame (%s) while m.cState is InC in block %d", v.ID, cur.bid)
						}
						sawPreEnterShadowWrite = true
					}
					if v.Op == lir.OpCall && (v.AuxSym == "runtime.gcPop" || strings.HasPrefix(v.AuxSym, "runtime.gcPush")) {
						// Ignore ex_root_slot manual unwind push (not targeting gc_shadow_frame).
						if v.NumArgs() >= 2 && shadowDerived[v.ArgID(1)] && inC {
							t.Fatalf("illegal %s on gc_shadow_frame while m.cState is InC in block %d", v.AuxSym, cur.bid)
						}
					}
					if isExitTransition(v) {
						if v.Op == lir.OpCall && v.AuxSym == "runtime.exitsyscall" {
							inC = false
						}
					}
				}
				for si := range b.NumSuccs() {
					succ := b.Succ(si)
					nextInC := inC
					// On BlockIf after CAS 1->0 or asym cSlow==0, succ 0 is the fast Go join;
					// succ 1 is the detached slow path (still InC until exitsyscall returns).
					if b.Kind() == lir.BlockIf && b.NumControls() > 0 && si == 0 && inC {
						ctrl := fn.Value(b.Control(0))
						if (ctrl.Op == lir.OpAtomicCmpXchg && ctrl.AuxSym == "inCSince") ||
							(ctrl.Op == lir.OpICmp && ctrl.NumArgs() >= 1 && fn.Value(ctrl.ArgID(0)).AuxSym == "m.cSlow") {
							nextInC = false
						}
					}
					st := blkState{bid: succ, inC: nextInC}
					if !seen[st] {
						seen[st] = true
						queue = append(queue, st)
					}
				}
			}
			if !sawEnter {
				t.Fatal("expected m.cState = CStateInC store in main.CallWithRoots")
			}
			if !sawPreEnterShadowWrite {
				t.Fatal("expected pre-enter shadow-frame root/range stores in main.CallWithRoots")
			}
		})
	}
}
