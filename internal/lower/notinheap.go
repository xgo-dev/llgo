package lower

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
)

// validateNotInHeapAllocs enforces Go's compile-time prohibition against
// Go-heap allocating any NotInHeap type T (internal/runtime/sys.NotInHeap,
// runtime/cgo.Incomplete, or any struct/array containing them).
//
// Allowed:
//   - Stack-only non-escaping OpAlloc of T (`var x T`)
//   - Global variables of type T (`var g T`)
//   - Pointers *T (including heap-allocated `new(*T)`, `[]*T`, `map[*T]V`,
//     and direct-iface boxing `any(&x)`)
//   - Header-wrapping 3-arg OpSliceMake(ptr, len, cap) (`unsafe.Slice`)
//   - Zero-sized or static zero-value interface boxing
//     (`reflect.TypeOf(cgo.Incomplete{})`, `any(T{})` when <=64B), which lowers
//     to static rodata / runtime.gcZeroBase with zero heap allocation
//
// Rejected:
//   - OpHeapAlloc of T (escaping `new(T)`, `&T{}`, or escaping `var x T`)
//   - Allocating OpSliceMake (`make([]T, ...)` / `[]T{...}`)
//   - OpSliceAppend (`append([]T, ...)`)
//   - OpChanMake (`make(chan T)`)
//   - OpMapMake (`make(map[K]V)` when K or V is NotInHeap)
//   - Heap-allocating OpMakeIface (`any(t)` boxing a NotInHeap value via convT)
func validateNotInHeapAllocs(pkg *goir.Package) error {
	if pkg == nil {
		return nil
	}
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.IsDefined() {
			continue
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if err := checkOpNotInHeapAlloc(pkg, fn.Sym(), v); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func checkOpNotInHeapAlloc(pkg *goir.Package, fnSym string, v goir.Value) error {
	switch v.Op() {
	case goir.OpHeapAlloc:
		elemT := notInHeapAllocElemType(pkg, v)
		if elemT.Valid() && elemT.IsNotInHeap() {
			return fmt.Errorf("lower: %s: cannot heap-allocate not-in-heap type %s", fnSym, elemT)
		}

	case goir.OpSliceMake:
		// 3-arg OpSliceMake(ptr, len, cap) wraps an existing backing pointer
		// without allocating (e.g. unsafe.Slice over unmanaged memory).
		if v.NumArgs() == 3 {
			return nil
		}
		if v.NumArgs() >= 2 {
			arg0K := v.Arg(0).Type().Kind()
			if arg0K == goir.TypePointer || arg0K == goir.TypeUnsafePtr {
				return nil
			}
		}
		elemT := notInHeapSliceElemType(pkg, v)
		if elemT.Valid() && elemT.IsNotInHeap() {
			return fmt.Errorf("lower: %s: cannot allocate slice of not-in-heap type %s", fnSym, elemT)
		}

	case goir.OpSliceAppend:
		if v.NumArgs() >= 1 {
			slT := v.Arg(0).Type()
			if slT.Valid() && slT.Kind() == goir.TypeSlice && slT.Elem().Valid() && slT.Elem().IsNotInHeap() {
				return fmt.Errorf("lower: %s: cannot grow slice of not-in-heap type %s", fnSym, slT.Elem())
			}
		}

	case goir.OpChanMake:
		chT := notInHeapAuxOrResultType(pkg, v)
		if chT.Valid() && chT.Kind() == goir.TypeChan && chT.Elem().Valid() && chT.Elem().IsNotInHeap() {
			return fmt.Errorf("lower: %s: cannot allocate chan of not-in-heap type %s", fnSym, chT.Elem())
		}

	case goir.OpMapMake:
		mapT := notInHeapAuxOrResultType(pkg, v)
		if mapT.Valid() && mapT.Kind() == goir.TypeMap {
			if mapT.Key().Valid() && mapT.Key().IsNotInHeap() {
				return fmt.Errorf("lower: %s: cannot allocate map with not-in-heap key type %s", fnSym, mapT.Key())
			}
			if mapT.Elem().Valid() && mapT.Elem().IsNotInHeap() {
				return fmt.Errorf("lower: %s: cannot allocate map with not-in-heap value type %s", fnSym, mapT.Elem())
			}
		}

	case goir.OpMakeIface:
		var srcT goir.Type
		if v.AuxType() != 0 && uint64(v.AuxType()) < uint64(pkg.NumTypes()) {
			srcT = pkg.Type(v.AuxType())
		} else if v.NumArgs() >= 1 {
			srcT = v.Arg(0).Type()
		}
		if srcT.Valid() && srcT.Kind() != goir.TypeInterface && srcT.IsNotInHeap() &&
			!goir.IsStaticBoxedConcreteMakeIface(v) {
			return fmt.Errorf("lower: %s: cannot box not-in-heap type %s into interface", fnSym, srcT)
		}
	}
	return nil
}

func (fl *funcLowerer) lowerValueChecked(v goir.Value) error {
	if err := fl.lowerValue(v); err != nil {
		return err
	}
	return fl.firstErr
}

func (fl *funcLowerer) recordErr(err error) {
	if fl.firstErr == nil {
		fl.firstErr = err
	}
}

func (fl *funcLowerer) notInHeapAllocErr(t goir.Type) error {
	return fmt.Errorf("lower: %s: cannot heap-allocate not-in-heap type %s", fl.goFn.Sym(), t)
}

func (fl *funcLowerer) notInHeapBoxErr(t goir.Type) error {
	return fmt.Errorf("lower: %s: cannot box not-in-heap type %s into interface", fl.goFn.Sym(), t)
}

func checkHeapClosureNotInHeap(fnSym string, v goir.Value, nCaps int) error {
	for i := range nCaps {
		if ft := v.Arg(i).Type(); ft.Valid() && ft.IsNotInHeap() {
			return fmt.Errorf("lower: %s: cannot heap-capture not-in-heap type %s in closure", fnSym, ft)
		}
	}
	return nil
}

func notInHeapAuxOrResultType(pkg *goir.Package, v goir.Value) goir.Type {
	if v.AuxType() != 0 && uint64(v.AuxType()) < uint64(pkg.NumTypes()) {
		return pkg.Type(v.AuxType())
	}
	t := v.Type()
	if goir.IsTupleWithTrailingMem(t) {
		return t.TupleElem(0)
	}
	return t
}

func notInHeapAllocElemType(pkg *goir.Package, v goir.Value) goir.Type {
	if v.AuxType() != 0 && uint64(v.AuxType()) < uint64(pkg.NumTypes()) {
		return pkg.Type(v.AuxType())
	}
	t := notInHeapAuxOrResultType(pkg, v)
	if t.Valid() && t.Kind() == goir.TypePointer {
		return t.Elem()
	}
	return goir.Type{}
}

func notInHeapSliceElemType(pkg *goir.Package, v goir.Value) goir.Type {
	t := notInHeapAuxOrResultType(pkg, v)
	if t.Valid() && t.Kind() == goir.TypeSlice {
		return t.Elem()
	}
	return t
}
