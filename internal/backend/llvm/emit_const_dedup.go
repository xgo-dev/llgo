package llvm

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
)

const machoAlign1ROSection = "__TEXT,__llgo_ro1"

type constDedupEntry struct {
	canonSym    string
	objSize     int64
	align       int64
	privateOnly bool
}

func isContentDedupConstSym(sym string) bool {
	return strings.Contains(sym, ".$str.") ||
		strings.HasSuffix(sym, "$strdata") ||
		strings.Contains(sym, ".$static.") ||
		strings.Contains(sym, ".$mapk.") ||
		strings.Contains(sym, ".$mapv.") ||
		strings.Contains(sym, ".$mapc.") ||
		strings.Contains(sym, ".$gcMask.") ||
		strings.HasSuffix(sym, "$gcCoroBitmaps") ||
		strings.HasSuffix(sym, "$gcdata") ||
		strings.Contains(sym, ".$cbox.")
}

func (e *emitter) shouldUseMachORO1Section(g *lir.Global, align int64) bool {
	return e.rt.isMachO && !e.rt.isEmbedded &&
		g.Const && !g.ExternDecl && g.Linkage != lir.LinkExternWeak &&
		g.TLSModel == lir.TLSNone && len(g.Relocs) == 0 &&
		align == 1 && len(g.Data) > 0 && !isAllZero(g.Data)
}

func (e *emitter) constDedupEligible(g *lir.Global) (int64, int64, bool) {
	if g == nil || g.ExternDecl || !g.Const || len(g.Relocs) > 0 || g.Section != "" || g.TLSModel != lir.TLSNone {
		return 0, 0, false
	}
	if g.Linkage != lir.LinkPrivate && g.Linkage != lir.LinkInternal {
		return 0, 0, false
	}
	if len(g.Data) == 0 || isAllZero(g.Data) || !isContentDedupConstSym(g.Sym) {
		return 0, 0, false
	}
	if e.dbg != nil && e.dbg.globalBySym[g.Sym] != nil {
		return 0, 0, false
	}
	pt := e.cgu.Type(g.TypeID)
	objSize := pt.Size()
	if objSize <= 0 || int64(len(g.Data)) > objSize {
		return 0, 0, false
	}
	align := int64(g.Align)
	if align == 0 {
		align = pt.Align()
	}
	if align <= 0 {
		align = 1
	}
	return objSize, align, true
}

func hashConstDedupContent(data []byte, objSize int64) [sha256.Size]byte {
	h := sha256.New()
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(objSize))
	h.Write(lenBuf[:])
	h.Write(data)
	rem := objSize - int64(len(data))
	if rem > 0 {
		var zeros [256]byte
		for rem >= int64(len(zeros)) {
			h.Write(zeros[:])
			rem -= int64(len(zeros))
		}
		if rem > 0 {
			h.Write(zeros[:rem])
		}
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum
}

func (e *emitter) prepareConstDedup() {
	if len(e.cgu.Globals) == 0 {
		return
	}
	if e.opts.OptLevel != backend.OptOs && e.opts.OptLevel != backend.OptOz {
		return
	}
	// On Mach-O when DWARF debug info is enabled (e.opts.DebugInfo, the default
	// on hosted Darwin builds unless stripped with -ldflags=-w), promoting
	// private literals to linkonce_odr hidden globals causes ld64 to emit
	// per-symbol STABS debug-map entries in __LINKEDIT. Restrict Mach-O
	// debug-info builds to intra-module private deduplication ($lcp$) of
	// duplicate literals, and use cross-module linkonce_odr deduplication
	// ($lc$) when debug info is omitted or on ELF/COFF targets.
	privateOnly := e.rt.isMachO && e.opts.DebugInfo
	type cand struct {
		idx      int
		canonSym string
		objSize  int64
		align    int64
	}
	var cands []cand
	var counts map[string]int
	if privateOnly {
		counts = make(map[string]int, 32)
	}
	prefix := "$lc$"
	if privateOnly {
		prefix = "$lcp$"
	}
	for i := range e.cgu.Globals {
		g := &e.cgu.Globals[i]
		objSize, align, ok := e.constDedupEligible(g)
		if !ok {
			continue
		}
		sum := hashConstDedupContent(g.Data, objSize)
		canonSym := prefix + strconv.FormatInt(align, 10) + "." + hex.EncodeToString(sum[:12])
		if e.definedGlobals[canonSym] {
			continue
		}
		if privateOnly {
			counts[canonSym]++
			cands = append(cands, cand{idx: i, canonSym: canonSym, objSize: objSize, align: align})
			continue
		}
		if e.constDedupByIdx == nil {
			e.constDedupByIdx = make(map[int]constDedupEntry, 32)
			e.constDedupEmitted = make(map[string]bool, 32)
		}
		e.constDedupByIdx[i] = constDedupEntry{
			canonSym: canonSym,
			objSize:  objSize,
			align:    align,
		}
	}
	if privateOnly {
		for _, c := range cands {
			if counts[c.canonSym] < 2 {
				continue
			}
			if e.constDedupByIdx == nil {
				e.constDedupByIdx = make(map[int]constDedupEntry, 16)
				e.constDedupEmitted = make(map[string]bool, 16)
			}
			e.constDedupByIdx[c.idx] = constDedupEntry{
				canonSym:    c.canonSym,
				objSize:     c.objSize,
				align:       c.align,
				privateOnly: true,
			}
		}
	}
}

func (e *emitter) emitConstDedupGlobal(idx int, g *lir.Global) bool {
	ent, ok := e.constDedupByIdx[idx]
	if !ok {
		return false
	}
	if !e.constDedupEmitted[ent.canonSym] {
		e.constDedupEmitted[ent.canonSym] = true
		e.out.WriteString(quoteSym(ent.canonSym))
		if ent.privateOnly {
			e.out.WriteString(" = private unnamed_addr constant [")
		} else {
			e.out.WriteString(" = linkonce_odr hidden unnamed_addr constant [")
		}
		e.out.WriteInt(ent.objSize)
		e.out.WriteString(` x i8] c"`)
		e.writeEscapedGlobalRange(g.Data, 0, ent.objSize)
		e.out.WriteByte('"')
		if e.rt.isMachO && !e.rt.isEmbedded && ent.align == 1 {
			e.out.WriteString(`, section "`)
			e.out.WriteString(machoAlign1ROSection)
			e.out.WriteByte('"')
		}
		if e.rt.isCOFF && !ent.privateOnly {
			e.out.WriteString(", comdat")
		}
		e.out.WriteString(", align ")
		e.out.WriteInt(ent.align)
		e.out.WriteByte('\n')
	}

	e.out.WriteString(quoteSym(g.Sym))
	e.out.WriteString(" = private unnamed_addr alias [")
	e.out.WriteInt(ent.objSize)
	e.out.WriteString(" x i8], ptr ")
	e.out.WriteString(quoteSym(ent.canonSym))
	e.out.WriteByte('\n')
	return true
}
