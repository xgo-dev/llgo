package lower

import (
	"github.com/xgo-dev/llgo/internal/goir"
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
