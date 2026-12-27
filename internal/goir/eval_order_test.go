package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func TestEvalOrderReturnCallBeforePlainVarLoad(t *testing.T) {
	src := `package evalorder

type OID struct {
	der []byte
}

func (o *OID) unmarshal(s string) bool {
	o.der = []byte(s)
	return true
}

func ParseOID(s string) (OID, bool) {
	var o OID
	return o, o.unmarshal(s)
}

func MultiAssign(s string) (OID, bool) {
	var o OID
	var res OID
	var ok bool
	res, ok = o, o.unmarshal(s)
	return res, ok
}
`
	pkg := buildGoIRPkg(t, "example.com/evalorder", src, nil)

	for _, fnName := range []string{"example.com/evalorder.ParseOID", "example.com/evalorder.MultiAssign"} {
		fn := pkg.Func(fnName)
		if !fn.Valid() {
			t.Fatalf("missing %s", fnName)
		}
		callPos := -1
		loadAfterCall := false
		loadBeforeCall := false
		idx := 0
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpCall && v.SymName() == "(*example.com/evalorder.OID).unmarshal" {
					callPos = idx
				}
				if v.Op() == goir.OpLoad && v.Type().Name() == "example.com/evalorder.OID" {
					if callPos < 0 {
						loadBeforeCall = true
					} else {
						loadAfterCall = true
					}
				}
				idx++
			}
		}
		if callPos < 0 {
			t.Fatalf("%s: missing call to (*OID).unmarshal", fnName)
		}
		if loadBeforeCall || !loadAfterCall {
			t.Fatalf("%s: OID must be loaded AFTER (*OID).unmarshal call (loadBefore=%v, loadAfter=%v)\n%s",
				fnName, loadBeforeCall, loadAfterCall, fn.String())
		}
	}
}

func TestEvalOrderRangeParallelAssignPreparesBothLHSBeforeStore(t *testing.T) {
	src := `package rangeparallel

func RangeAssign(x []int, y []int) int {
	i := 1
	for i, x[i] = range y {
		break
	}
	return i + x[1]
}
`
	pkg := buildGoIRPkg(t, "example.com/rangeparallel", src, nil)
	fn := pkg.Func("example.com/rangeparallel.RangeAssign")
	if !fn.Valid() {
		t.Fatal("missing RangeAssign")
	}

	// Across every block containing an OpStore, any OpBoundsCheck for x[i] must
	// index using the pre-store value of i (ConstInt 1) rather than the
	// post-store range induction variable.
	foundBodyBounds := false
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		hasStore := false
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpStore {
				hasStore = true
				break
			}
		}
		if !hasStore {
			continue
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpBoundsCheck {
				foundBodyBounds = true
				idxArg := v.Arg(0)
				if idxArg.Op() != goir.OpConstInt || idxArg.AuxInt() != 1 {
					t.Fatalf("for i, x[i] = range y indexed x with %s (want pre-store ConstInt 1)\n%s",
						idxArg.String(), fn.String())
				}
			}
		}
	}
	if !foundBodyBounds {
		t.Fatalf("expected OpBoundsCheck for x[i] in loop body\n%s", fn.String())
	}
}

func TestEvalOrderMultiAssignDefersLHSChecksToStorePhase(t *testing.T) {
	src := `package multiassign

type S struct{ i int }

func MapThenDeref(m map[int]int, p *int) {
	m[2], *p = 42, 2
}

func MapThenSlice(m map[int]int, s []int) {
	m[2], s[1] = 2, 2
}

func MapThenField(m map[int]int, p *S) {
	m[2], p.i = 3, 2
}
`
	pkg := buildGoIRPkg(t, "example.com/multiassign", src, nil)

	checkOrder := func(fnName string, secondOp goir.Op) {
		t.Helper()
		fn := pkg.Func(fnName)
		if !fn.Valid() {
			t.Fatalf("missing %s", fnName)
		}
		mapAssignPos := -1
		checkPos := -1
		idx := 0
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpMapAssign && mapAssignPos < 0 {
					mapAssignPos = idx
				}
				if v.Op() == secondOp && checkPos < 0 {
					checkPos = idx
				}
				idx++
			}
		}
		if mapAssignPos < 0 || checkPos < 0 {
			t.Fatalf("%s: expected OpMapAssign (%d) and %s (%d)\n%s", fnName, mapAssignPos, secondOp, checkPos, fn.String())
		}
		if mapAssignPos > checkPos {
			t.Fatalf("%s: %s (%d) emitted before OpMapAssign (%d): LHS panics must be deferred to Phase 2\n%s",
				fnName, secondOp, checkPos, mapAssignPos, fn.String())
		}
	}

	checkOrder("example.com/multiassign.MapThenDeref", goir.OpNilCheck)
	checkOrder("example.com/multiassign.MapThenSlice", goir.OpBoundsCheck)
	checkOrder("example.com/multiassign.MapThenField", goir.OpNilCheck)
}

func TestEvalOrderAdditionalLHSAndRHSForms(t *testing.T) {
	src := `package evalextra

type Inner struct{ Y int }
type Outer struct {
	*Inner
	Arr [4]int
}

var glob int

func (o *Outer) Mut() int {
	o.Arr[0] = 77
	return 1
}

func VarDeclOrder(o *Outer) (int, int) {
	var a, b = o.Arr[0], o.Mut()
	return a, b
}

func ReturnWithPureConvAndRecv(ch chan int, x int) (int, int, int) {
	return int(x), len([]int{1, 2}), <-ch
}

func ReturnWithMapAndAssert(m map[int]int, iface any) (int, int, int) {
	var v int
	return v, m[1], iface.(int)
}

func ReturnWithClosure(x int) (func() int, int) {
	return func() int { return x }, x
}

func MultiAssignAllTargets(m map[int]int, o *Outer, pa *[4]int, s []int, idx int) {
	var arr [4]int
	m[1], o.Y = 1, 2
	m[2], o.Arr[idx] = 3, 4
	m[3], pa[idx] = 5, 6
	m[4], arr[idx] = 7, 8
	m[5], glob = 9, 10
	o.Arr[0] += 1
	s[0]++
	m[1] += 2
	m[1]++
}
`
	pkg := buildGoIRPkg(t, "example.com/evalextra", src, nil)
	for _, name := range []string{
		"example.com/evalextra.VarDeclOrder",
		"example.com/evalextra.ReturnWithPureConvAndRecv",
		"example.com/evalextra.ReturnWithMapAndAssert",
		"example.com/evalextra.ReturnWithClosure",
		"example.com/evalextra.MultiAssignAllTargets",
	} {
		if !pkg.Func(name).Valid() {
			t.Fatalf("missing %s", name)
		}
	}
}

func TestEvalOrderEmbeddedPtrLHSLoadBeforeStore(t *testing.T) {
	src := `package embeddedlhs

type Inner struct{ Y int }
type O struct{ *Inner }
type Mid struct{ *Inner }
type Wrap struct{ Mid }
type O2 struct{ *O }

func AssignStructBase(o O) {
	o.Inner, o.Y = &Inner{}, 2
}

func AssignPtrBase(p *O) {
	p.Inner, p.Y = &Inner{}, 2
}

func AssignNestedValueThenPtr(w Wrap) {
	w.Inner, w.Y = &Inner{}, 2
}

func AssignTwoLevelEmbeddedPtr(o2 O2) {
	o2.O, o2.Y = &O{Inner: &Inner{}}, 2
}
`
	pkg := buildGoIRPkg(t, "example.com/embeddedlhs", src, nil)

	// For o.Inner, o.Y = &Inner{}, 2 (value struct base), the implicit load of
	// o.Inner for o.Y must happen in Phase 1 (BEFORE storing &Inner{} to
	// o.Inner), while the OpNilCheck on that loaded *Inner must remain deferred
	// to Phase 2 (AFTER storing &Inner{} to o.Inner).
	t.Run("StructBase", func(t *testing.T) {
		fn := pkg.Func("example.com/embeddedlhs.AssignStructBase")
		if !fn.Valid() {
			t.Fatal("missing AssignStructBase")
		}
		var loadedInnerVal goir.Value
		var loadPos, innerStorePos, nilCheckPos = -1, -1, -1
		idx := 0
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpLoad && v.Type().Kind() == goir.TypePointer && v.Type().Elem().Name() == "example.com/embeddedlhs.Inner" {
					loadedInnerVal = v
					loadPos = idx
				}
				if v.Op() == goir.OpStore && v.NumArgs() >= 2 &&
					v.Arg(1).Type().Kind() == goir.TypePointer &&
					v.Arg(1).Type().Elem().Name() == "example.com/embeddedlhs.Inner" &&
					v.Arg(0).Op() == goir.OpFieldAddr &&
					innerStorePos < 0 {
					innerStorePos = idx
				}
				if v.Op() == goir.OpNilCheck && v.NumArgs() >= 1 && loadedInnerVal.Valid() && v.Arg(0).ID() == loadedInnerVal.ID() {
					nilCheckPos = idx
				}
				idx++
			}
		}
		if loadPos < 0 || innerStorePos < 0 || nilCheckPos < 0 {
			t.Fatalf("missing expected ops (load=%d, innerStore=%d, nilCheck=%d)\n%s",
				loadPos, innerStorePos, nilCheckPos, fn.String())
		}
		if !(loadPos < innerStorePos && innerStorePos < nilCheckPos) {
			t.Fatalf("expected load (%d) < innerStore (%d) < deferred nilCheck (%d)\n%s",
				loadPos, innerStorePos, nilCheckPos, fn.String())
		}
	})

	for _, fnName := range []string{
		"example.com/embeddedlhs.AssignPtrBase",
		"example.com/embeddedlhs.AssignNestedValueThenPtr",
		"example.com/embeddedlhs.AssignTwoLevelEmbeddedPtr",
	} {
		fn := pkg.Func(fnName)
		if !fn.Valid() {
			t.Fatalf("missing %s", fnName)
		}
		var innerLoadPos, storePos, finalNilPos = -1, -1, -1
		idx := 0
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpLoad && v.Type().Kind() == goir.TypePointer && v.Type().Elem().Name() == "example.com/embeddedlhs.Inner" {
					innerLoadPos = idx
				}
				if v.Op() == goir.OpStore && v.NumArgs() >= 1 && v.Arg(0).Op() == goir.OpFieldAddr && storePos < 0 {
					storePos = idx
				}
				if v.Op() == goir.OpNilCheck {
					finalNilPos = idx
				}
				idx++
			}
		}
		if !(innerLoadPos >= 0 && innerLoadPos < storePos && storePos < finalNilPos) {
			t.Fatalf("%s: expected innerLoad (%d) < firstFieldStore (%d) < deferredNilCheck (%d)\n%s",
				fnName, innerLoadPos, storePos, finalNilPos, fn.String())
		}
	}
}

func TestNilFieldArrayAddressEvalOrder(t *testing.T) {
	src := `package addrorder

type S struct {
	i int
	x [2]int
}

var sp *S

func idx() int { return 0 }

func FieldArrayAddr() *int {
	return &sp.x[idx()]
}

func ArrayPtrAddr(p *[2]int) *int {
	return &p[idx()]
}
`
	pkg := buildGoIRPkg(t, "example.com/addrorder", src, nil)
	for _, name := range []string{"example.com/addrorder.FieldArrayAddr", "example.com/addrorder.ArrayPtrAddr"} {
		fn := pkg.Func(name)
		if !fn.Valid() {
			t.Fatalf("missing %s", name)
		}
		callPos, nilPos, boundsPos := -1, -1, -1
		pos := 0
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				switch v.Op() {
				case goir.OpCall:
					if v.SymName() == "example.com/addrorder.idx" && callPos < 0 {
						callPos = pos
					}
				case goir.OpNilCheck:
					if nilPos < 0 {
						nilPos = pos
					}
				case goir.OpBoundsCheck:
					if boundsPos < 0 {
						boundsPos = pos
					}
				}
				pos++
			}
		}
		if !(callPos >= 0 && callPos < nilPos && nilPos < boundsPos) {
			t.Fatalf("%s: expected idx() call (%d) < OpNilCheck (%d) < OpBoundsCheck (%d)\n%s",
				name, callPos, nilPos, boundsPos, fn.String())
		}
	}
}
