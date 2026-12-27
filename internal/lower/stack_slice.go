package lower

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// maxStackSliceBytes caps backing-array stack allocation for bounded,
// non-escaping OpSliceMake instructions (matching both pointer-free and
// pointer-bearing element types).
const maxStackSliceBytes int64 = 4096

func (fl *funcLowerer) tryAllocStackSliceSlot(v goir.Value, allocSlot func(size, align int64, name string) ssa.ValueID) {
	if fl.fusedMakeSlice[v.ID()] || !v.HasFlag(goir.FlagDStack) {
		return
	}
	if v.NumArgs() < 1 || v.NumArgs() > 2 {
		return
	}
	if k := v.Arg(0).Type().Kind(); k == goir.TypePointer || k == goir.TypeUnsafePtr {
		return
	}

	var elemT goir.Type
	if v.AuxType() != 0 {
		elemT = fl.pl.pkg.Type(v.AuxType())
		if elemT.Kind() == goir.TypeSlice {
			elemT = elemT.Elem()
		}
	}
	if !elemT.Valid() {
		if resTypes := fl.dataResultTypes(v); len(resTypes) > 0 && resTypes[0].Kind() == goir.TypeSlice {
			elemT = resTypes[0].Elem()
		}
	}
	if !elemT.Valid() || elemT.Size() <= 0 {
		return
	}

	capArg := v.Arg(0)
	if v.NumArgs() >= 2 {
		capArg = v.Arg(1)
	}
	if capArg.Op() != goir.OpConstInt || capArg.AuxInt() <= 0 || capArg.AuxInt() > maxStackSliceBytes/elemT.Size() {
		return
	}
	capN := capArg.AuxInt()

	var rttiSym string
	if elemT.HasPointers() {
		rttiSym = fl.pl.internSliceBackingRTTI(elemT, capN)
		if rttiSym == "" {
			return
		}
	}

	slot := allocSlot(capN*elemT.Size(), elemT.Align(), fmt.Sprintf("slice_%d", v.ID()))
	fl.preAllocSlot[v.ID()] = slot
	if rttiSym != "" {
		fl.registerRawStackRange(slot, 0, rttiSym)
	}
}

// internSliceBackingRTTI returns a synthetic LinkOnceODR abi.Type descriptor
// whose GCData bitmap marks every pointer word across a stack-allocated
// [capN]elemT slice backing array.
func (pl *pkgLowerer) internSliceBackingRTTI(elemT goir.Type, capN int64) string {
	ws := pl.tl.wordSize
	elemSize := elemT.Size()
	if !elemT.Valid() || !elemT.HasPointers() || ws <= 0 || elemSize <= 0 || capN <= 0 || elemSize%ws != 0 {
		return ""
	}
	if capN > maxStackSliceBytes/elemSize {
		return ""
	}

	var elemWords []int64
	maxElemWord := int64(-1)
	goir.VisitPtrWords(elemT, 0, ws, func(w int64) {
		if w < 0 {
			return
		}
		elemWords = append(elemWords, w)
		if w > maxElemWord {
			maxElemWord = w
		}
	})
	if len(elemWords) == 0 || maxElemWord < 0 {
		return ""
	}

	totalSize := capN * elemSize
	elemStrideWords := elemSize / ws
	maxPtrWord := (capN-1)*elemStrideWords + maxElemWord
	ptrBytes := (maxPtrWord + 1) * ws
	bitmap := make([]byte, max(((maxPtrWord+1)+7)/8, 1))
	for i := int64(0); i < capN; i++ {
		baseWord := i * elemStrideWords
		for _, ew := range elemWords {
			w := baseWord + ew
			bitmap[w/8] |= 1 << (w % 8)
		}
	}

	h := sha256.New()
	var hdr [24]byte
	binary.LittleEndian.PutUint64(hdr[0:8], uint64(ws))
	binary.LittleEndian.PutUint64(hdr[8:16], uint64(totalSize))
	binary.LittleEndian.PutUint64(hdr[16:24], uint64(ptrBytes))
	h.Write(hdr[:])
	h.Write(bitmap)
	sym := "rtti.llgo.slice." + hex.EncodeToString(h.Sum(nil)[:12])
	return pl.internSyntheticGCRTTI(sym, max(totalSize, 1), ptrBytes, bitmap)
}
