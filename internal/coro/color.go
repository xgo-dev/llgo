package coro

import (
	"cmp"
	"slices"

	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type rawSlot struct {
	hasPtr         bool
	singlePtr      bool
	preserved      bool
	hubSpecial     bool // deferStateVal or dstackAnchorVal: packed strictly before saveBuf slots
	allSameInt     bool
	cast           slotCastMode
	typ            goir.Type
	size           int64
	align          int64
	trailingNonPtr int64
	values         []ssa.ValueID
}

func isSameWidthIntSlotType(t goir.Type, uintptrEscapes bool) bool {
	if !t.Valid() {
		return false
	}
	k := t.Kind()
	if uintptrEscapes && k == goir.TypeUintptr {
		return false
	}
	return isPureIntKind(k)
}

func colorAndPackSlots(
	fn goir.Func,
	fl *FrameLayout,
	allSpilled []ssa.ValueID,
	siteLiveLists [][]ssa.ValueID,
	maxInterf int,
	allowAddrCast bool,
	preservedVals map[ssa.ValueID]bool,
	inlineVal ssa.ValueID,
	inlineType goir.Type,
	deferStateVal ssa.ValueID,
	dstackAnchorVal ssa.ValueID,
	extraInterf func(a, b ssa.ValueID) bool,
) (map[ssa.ValueID]int, []slotCastMode, bool) {
	valToSlot := make(map[ssa.ValueID]int, len(allSpilled))
	wordSize := fl.ABI.WordSize
	uintptrEscapes := fn.HasUintptrEscapes()

	if len(allSpilled) == 0 {
		fl.useCFrame = fl.Size <= CFrameMaxSize && fl.PtrData <= CFrameMaxPtrData && fl.Align <= CFrameMaxAlign
		return valToSlot, nil, false
	}

	// Build site-membership index: two spilled coroutine values interfere for
	// frame slot reuse iff they are co-live at some suspend site.
	valSites := make(map[ssa.ValueID][]int, len(allSpilled))
	for si, list := range siteLiveLists {
		for _, vid := range list {
			valSites[vid] = append(valSites[vid], si)
		}
	}
	coLive := func(a, b ssa.ValueID) bool {
		sa, sb := valSites[a], valSites[b]
		i, j := 0, 0
		for i < len(sa) && j < len(sb) {
			if sa[i] == sb[j] {
				return true
			}
			if sa[i] < sb[j] {
				i++
			} else {
				j++
			}
		}
		return false
	}

	types := make([]goir.Type, len(allSpilled))
	hasPtr := make([]bool, len(allSpilled))
	singlePtr := make([]bool, len(allSpilled))
	sameInt := make([]bool, len(allSpilled))
	overAligned := make([]bool, len(allSpilled))
	for i, vid := range allSpilled {
		isInline := vid == inlineVal && inlineType.Valid()
		t := fn.Value(vid).Type()
		if isInline {
			t = inlineType
		}
		types[i] = t
		if !isInline && t.Align() > CFrameMaxAlign {
			overAligned[i] = true
			hasPtr[i] = true
			singlePtr[i] = true
			continue
		}
		hp := typeHasFramePtrs(t, uintptrEscapes)
		hasPtr[i] = hp
		singlePtr[i] = !isInline && t.HasPointers() && isSingleWordGCPtr(t, wordSize)
		sameInt[i] = !isInline && !hp && isSameWidthIntSlotType(t, uintptrEscapes)
	}

	// Partition spilled values into explicit equivalence classes for ssa.ColorCompatible:
	//   - Class 0: all single-word GC pointers (shareable via unsafe.Pointer cast).
	//   - Class 1: all over-aligned (> CFrameMaxAlign) values (heap-boxed into unsafe.Pointer).
	//   - Non-pointer values:
	//     * when allowAddrCast: share any non-pointer types with identical (Size, Align)
	//       (via zero-cost int OpConvert when all are same-width ints, or bit-exact
	//       slot pointer cast *slotT -> unsafe.Pointer -> *valT otherwise);
	//     * when !allowAddrCast (shared bSuspCommon Phi mode): share same-width
	//       integers via zero-cost uintN OpConvert, and exact Identical for other scalars.
	//   - Composite pointer-bearing values: exact Identical Go types.
	type sizeAlignKey struct {
		size  int64
		align int64
	}
	classOf := make([]int32, len(allSpilled))
	nextClass := int32(2)
	intWidthClass := make(map[int64]int32)
	scalarSAClass := make(map[sizeAlignKey]int32)
	var typeClasses []goir.Type
	var typeClassIDs []int32

	for i, t := range types {
		vid := allSpilled[i]
		if (vid == inlineVal && inlineType.Valid()) ||
			(deferStateVal != ssa.NoValue && vid == deferStateVal) ||
			(dstackAnchorVal != ssa.NoValue && vid == dstackAnchorVal) {
			classOf[i] = nextClass
			nextClass++
			continue
		}
		if overAligned[i] {
			classOf[i] = 1
			continue
		}
		if singlePtr[i] {
			classOf[i] = 0
			continue
		}
		if !hasPtr[i] {
			if allowAddrCast {
				k := sizeAlignKey{size: t.Size(), align: max(t.Align(), 1)}
				cls, ok := scalarSAClass[k]
				if !ok {
					cls = nextClass
					nextClass++
					scalarSAClass[k] = cls
				}
				classOf[i] = cls
				continue
			}
			if sameInt[i] {
				sz := t.Size()
				if sz == 1 || sz == 2 || sz == 4 || sz == 8 {
					cls, ok := intWidthClass[sz]
					if !ok {
						cls = nextClass
						nextClass++
						intWidthClass[sz] = cls
					}
					classOf[i] = cls
					continue
				}
			}
		}
		cls := int32(-1)
		for ci, ct := range typeClasses {
			if ct.Identical(t) {
				cls = typeClassIDs[ci]
				break
			}
		}
		if cls < 0 {
			cls = nextClass
			nextClass++
			typeClasses = append(typeClasses, t)
			typeClassIDs = append(typeClassIDs, cls)
		}
		classOf[i] = cls
	}

	// Delegate greedy interference-graph coloring + O(N) linear fallback to shared
	// ssa.ColorCompatible (matching verify/lean/SlotAlloc.lean).
	colors, nColors, useLinearFallback := ssa.ColorCompatible(
		len(allSpilled),
		nil,
		classOf,
		maxInterf,
		func(a, b int) bool {
			va, vb := allSpilled[a], allSpilled[b]
			if va == vb {
				return false
			}
			if coLive(va, vb) {
				return true
			}
			return extraInterf != nil && extraInterf(va, vb)
		},
	)

	slots := make([]rawSlot, nColors)
	for i, vid := range allSpilled {
		c := colors[i]
		sl := &slots[c]
		if len(sl.values) == 0 {
			sl.hasPtr = hasPtr[i]
			sl.singlePtr = singlePtr[i]
			sl.allSameInt = sameInt[i]
			sl.typ = types[i]
			sl.size = types[i].Size()
			sl.align = max(types[i].Align(), 1)
			if overAligned[i] {
				sl.cast = slotCastHeapBox
				sl.size = wordSize
				sl.align = wordSize
			}
		} else {
			if !sameInt[i] {
				sl.allSameInt = false
			}
			if sl.cast != slotCastHeapBox && !sl.typ.Identical(types[i]) {
				if sl.singlePtr {
					sl.cast = slotCastValueConvert
				} else if sl.allSameInt && (sl.size == 1 || sl.size == 2 || sl.size == 4 || sl.size == 8) {
					sl.cast = slotCastValueConvert
				} else {
					sl.cast = slotCastAddrPtr
				}
			}
		}
		if preservedVals[vid] {
			sl.preserved = true
		}
		if (deferStateVal != ssa.NoValue && vid == deferStateVal) ||
			(dstackAnchorVal != ssa.NoValue && vid == dstackAnchorVal) {
			sl.hubSpecial = true
		}
		sl.values = append(sl.values, vid)
	}
	for i := range slots {
		if slots[i].cast == slotCastValueConvert && !slots[i].singlePtr && !slots[i].allSameInt {
			slots[i].cast = slotCastAddrPtr
		}
	}

	var ptrSlots []rawSlot
	var scalarSlots []rawSlot
	for i := range slots {
		if slots[i].hasPtr {
			if slots[i].cast == slotCastHeapBox {
				slots[i].trailingNonPtr = 0
			} else {
				slots[i].trailingNonPtr = trailingNonPtrBytes(slots[i].typ, slots[i].size, wordSize, uintptrEscapes, slots[i].singlePtr)
			}
			ptrSlots = append(ptrSlots, slots[i])
		} else {
			scalarSlots = append(scalarSlots, slots[i])
		}
	}

	// Deterministic pointer-first packing:
	// 1. All pointer slots first: preserved slots (deferState / named results)
	//    strictly first so every clearable pointer slot forms one contiguous
	//    byte range, then ascending trailingNonPtr bytes (pure pointers before
	//    string/slice so PtrData stays tight), then largest align, largest size,
	//    and smallest first ValueID.
	// 2. All scalar slots second (largest align first to minimize padding).
	slices.SortFunc(ptrSlots, func(a, b rawSlot) int {
		if a.hubSpecial != b.hubSpecial {
			if a.hubSpecial {
				return -1
			}
			return 1
		}
		if a.preserved != b.preserved {
			if a.preserved {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.trailingNonPtr, b.trailingNonPtr); c != 0 {
			return c
		}
		if c := cmp.Compare(b.align, a.align); c != 0 {
			return c
		}
		if c := cmp.Compare(b.size, a.size); c != 0 {
			return c
		}
		return cmp.Compare(a.values[0], b.values[0])
	})
	slices.SortFunc(scalarSlots, func(a, b rawSlot) int {
		if a.preserved != b.preserved {
			if a.preserved {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(b.align, a.align); c != 0 {
			return c
		}
		if c := cmp.Compare(b.size, a.size); c != 0 {
			return c
		}
		return cmp.Compare(a.values[0], b.values[0])
	})

	totalSlots := len(ptrSlots) + len(scalarSlots)
	fl.Slots = make([]FrameSlot, 0, totalSlots)
	slotCast := make([]slotCastMode, 0, totalSlots)

	offset := fl.HeaderBytes
	maxAlign := fl.Align
	maxPtrWord := int64(0) // Word 0 is always Child @0.
	var ptrWordList []int64

	packGroup := func(group []rawSlot) {
		for _, rs := range group {
			offset = alignUp(offset, rs.align)
			maxAlign = max(maxAlign, rs.align)
			slotIdx := len(fl.Slots)

			fl.Slots = append(fl.Slots, FrameSlot{
				Offset: offset,
				Size:   rs.size,
				Align:  rs.align,
				Type:   rs.typ,
				hasPtr: rs.hasPtr,
				Values: rs.values,
			})
			slotCast = append(slotCast, rs.cast)

			for _, vid := range rs.values {
				valToSlot[vid] = slotIdx
			}
			if rs.hasPtr {
				if rs.cast == slotCastHeapBox || (rs.cast == slotCastValueConvert && rs.singlePtr) {
					w := offset / wordSize
					ptrWordList = append(ptrWordList, w)
					if w > maxPtrWord {
						maxPtrWord = w
					}
				} else {
					visitFramePtrWords(rs.typ, offset, wordSize, uintptrEscapes, func(w int64) {
						ptrWordList = append(ptrWordList, w)
						if w > maxPtrWord {
							maxPtrWord = w
						}
					})
				}
			}
			offset += rs.size
		}
	}

	packGroup(ptrSlots)
	packGroup(scalarSlots)

	fl.Align = maxAlign
	fl.Size = alignUp(offset, maxAlign)
	fl.PtrData = (maxPtrWord + 1) * wordSize

	bv := bitvec.New(int32(maxPtrWord + 1))
	bv.Set(0) // Word 0 (offset 0) is Child unsafe.Pointer.
	for _, w := range ptrWordList {
		bv.Set(int32(w))
	}
	fl.PtrBitmap = bv.Bytes()

	fl.useCFrame = fl.Size <= CFrameMaxSize && fl.PtrData <= CFrameMaxPtrData && fl.Align <= CFrameMaxAlign
	return valToSlot, slotCast, useLinearFallback
}
