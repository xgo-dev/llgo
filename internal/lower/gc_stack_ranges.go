package lower

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) registerStackRange(slot ssa.ValueID, offset int64, goT goir.Type) {
	if slot == ssa.NoValue || !goT.Valid() || !goT.HasPointers() {
		return
	}
	sym := reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), goT)
	if sym == "" || !fl.pl.seenGlobals[sym] {
		return
	}
	fl.registerRawStackRange(slot, offset, sym)
}

func (fl *funcLowerer) registerRawStackRange(slot ssa.ValueID, offset int64, rttiSym string) {
	if slot == ssa.NoValue || rttiSym == "" || !fl.pl.seenGlobals[rttiSym] {
		return
	}
	fl.meta.stackRanges = append(fl.meta.stackRanges, gcshadow.StackRange{
		Slot:    slot,
		Offset:  offset,
		RTTISym: rttiSym,
	})
}

// internSyntheticGCRTTI emits a LinkOnceODR abi.Type descriptor carrying only
// Size, PtrBytes, alignment, Kind=Struct, and a GCData pointer bitmap for
// compiler-synthesized GC-tracked buffers (e.g. pointer defer slots or
// oversized multi-result sret buffers).
func (pl *pkgLowerer) internSyntheticGCRTTI(sym string, size, ptrBytes int64, bitmap []byte) string {
	if pl.seenGlobals[sym] {
		return sym
	}
	ws := pl.tl.wordSize
	var gcSym string
	if len(bitmap) <= 16 {
		gcSym = "rtti.gcdata." + hex.EncodeToString(bitmap)
	} else {
		sum := sha256.Sum256(bitmap)
		gcSym = "rtti.gcdata.sha." + hex.EncodeToString(sum[:12])
	}
	if !pl.seenGlobals[gcSym] {
		pl.seenGlobals[gcSym] = true
		pl.cgu.Globals = append(pl.cgu.Globals, lir.Global{
			Sym:         gcSym,
			TypeID:      pl.cgu.AddArrayType(pl.tl.i8T, int64(len(bitmap))),
			Linkage:     lir.LinkOnceODR,
			Vis:         lir.VisHidden,
			Const:       true,
			UnnamedAddr: true,
			Align:       1,
			Data:        bitmap,
		})
	}
	var abiSize, gcDataOff int64
	if ws == 8 {
		abiSize, gcDataOff = 48, 32
	} else {
		abiSize, gcDataOff = 32, 20
	}
	data := make([]byte, abiSize)
	if ws == 8 {
		binary.LittleEndian.PutUint64(data[0:8], uint64(size))
		binary.LittleEndian.PutUint64(data[8:16], uint64(ptrBytes))
		data[21] = 8
		data[22] = 8
		data[23] = 25 // abi.Struct
	} else {
		binary.LittleEndian.PutUint32(data[0:4], uint32(size))
		binary.LittleEndian.PutUint32(data[4:8], uint32(ptrBytes))
		data[13] = 4
		data[14] = 4
		data[15] = 25 // abi.Struct
	}
	pl.seenGlobals[sym] = true
	pl.cgu.Globals = append(pl.cgu.Globals, lir.Global{
		Sym:     sym,
		TypeID:  pl.cgu.AddArrayType(pl.tl.i8T, abiSize),
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Const:   true,
		Align:   int32(ws),
		Data:    data,
		Relocs:  []lir.Reloc{{Offset: gcDataOff, Sym: gcSym, Kind: lir.RelocAbsPtr}},
	})
	return sym
}

// internSinglePtrRTTI returns a synthetic LinkOnceODR abi.Type descriptor for a
// 1-word GC pointer slot (used for oversized >64 KiB defer arg heap pointers).
func (pl *pkgLowerer) internSinglePtrRTTI() string {
	ws := pl.tl.wordSize
	return pl.internSyntheticGCRTTI("rtti.llgo.single_ptr", ws, ws, []byte{0x01})
}

// internMultiSRetRTTI returns a synthetic LinkOnceODR abi.Type descriptor whose
// GCData bitmap marks every pointer word across a multi-result oversized sret
// return buffer.
func (pl *pkgLowerer) internMultiSRetRTTI(resTypes []goir.Type, offsets []int64, totalSize int64) string {
	ws := pl.tl.wordSize
	maxPtrWord := int64(-1)
	for i, rt := range resTypes {
		if !rt.HasPointers() {
			continue
		}
		goir.VisitPtrWords(rt, offsets[i], ws, func(w int64) {
			if w > maxPtrWord {
				maxPtrWord = w
			}
		})
	}
	if maxPtrWord < 0 {
		return ""
	}
	ptrBytes := (maxPtrWord + 1) * ws
	bitmap := make([]byte, max(((maxPtrWord+1)+7)/8, 1))
	for i, rt := range resTypes {
		if !rt.HasPointers() {
			continue
		}
		goir.VisitPtrWords(rt, offsets[i], ws, func(w int64) {
			if w >= 0 && int(w/8) < len(bitmap) {
				bitmap[w/8] |= 1 << (w % 8)
			}
		})
	}
	h := sha256.New()
	var hdr [24]byte
	binary.LittleEndian.PutUint64(hdr[0:8], uint64(ws))
	binary.LittleEndian.PutUint64(hdr[8:16], uint64(totalSize))
	binary.LittleEndian.PutUint64(hdr[16:24], uint64(ptrBytes))
	h.Write(hdr[:])
	h.Write(bitmap)
	sym := "rtti.llgo.sret." + hex.EncodeToString(h.Sum(nil)[:12])
	return pl.internSyntheticGCRTTI(sym, max(totalSize, 1), ptrBytes, bitmap)
}
