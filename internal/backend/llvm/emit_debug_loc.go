package llvm

import (
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
)

func (e *emitter) emitParamHomeReload(fs *funcState, h *paramHome, locID int, dstName string) string {
	ptrExpr := h.slot
	if h.isIndirectPtr {
		pTmp := fs.nextTmp("dbg.rp")
		e.out.WriteString("  ")
		e.out.WriteString(pTmp)
		e.out.WriteString(" = load ptr, ptr ")
		e.out.WriteString(h.slot)
		e.out.WriteString(", align ")
		e.out.WriteString(strconv.FormatInt(e.rt.addrSize, 10))
		e.out.WriteString(", !dbg !")
		e.out.WriteString(strconv.Itoa(locID))
		e.out.WriteByte('\n')
		ptrExpr = pTmp
	}
	tmp := dstName
	if tmp == "" {
		tmp = fs.nextTmp("dbg.r")
	}
	e.out.WriteString("  ")
	e.out.WriteString(tmp)
	e.out.WriteString(" = load ")
	e.out.WriteString(h.tyStr)
	e.out.WriteString(", ptr ")
	e.out.WriteString(ptrExpr)
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(max(h.align, 1), 10))
	e.out.WriteString(", !dbg !")
	e.out.WriteString(strconv.Itoa(locID))
	e.out.WriteByte('\n')
	return tmp
}

func (e *emitter) reloadHomedParamArgs(fs *funcState, argIDs []int, locID int) func() {
	if fs.dbg == nil || len(fs.dbg.paramHomes) == 0 || len(argIDs) == 0 {
		return nil
	}
	type savedExpr struct {
		id   int
		expr string
	}
	var saved []savedExpr
	for _, id := range argIDs {
		h, ok := fs.dbg.paramHomes[id]
		if !ok || !h.needsReload {
			continue
		}
		already := false
		for _, s := range saved {
			if s.id == id {
				already = true
				break
			}
		}
		if already {
			continue
		}
		reloaded := e.emitParamHomeReload(fs, h, locID, "")
		saved = append(saved, savedExpr{id: id, expr: fs.valExpr[id]})
		fs.valExpr[id] = reloaded
	}
	if len(saved) == 0 {
		return nil
	}
	return func() {
		for _, s := range saved {
			fs.valExpr[s.id] = s.expr
		}
	}
}

func (e *emitter) emitPhiParamReloadsForBlock(fs *funcState, bi int, locID int) {
	if fs.dbg == nil || len(fs.dbg.phiParamReloads) == 0 {
		return
	}
	ids := fs.dbg.phiParamReloads[bi]
	for _, id := range ids {
		h := fs.dbg.paramHomes[id]
		if h == nil || !h.needsReload {
			continue
		}
		key := (uint64(uint32(bi)) << 32) | uint64(uint32(id))
		e.emitParamHomeReload(fs, h, locID, fs.dbg.phiReloadName[key])
	}
}

func (e *emitter) debugLocFor(fs *funcState, loc lir.SrcLoc, inlSite int32) int {
	if fs.dbg == nil {
		return -1
	}
	fds := fs.dbg
	scope := fds.spID
	baseFileID := fds.fileID
	inlinedAt := -1
	if inlSite > 0 && int(inlSite) <= len(fds.inlScopeIDs) {
		scope = fds.inlScopeIDs[inlSite-1]
		baseFileID = fds.inlFileIDs[inlSite-1]
		inlinedAt = fds.inlCallLocIDs[inlSite-1]
	}
	if !loc.IsValid() {
		if inlinedAt >= 0 {
			return e.dbg.internLoc(0, 0, scope, inlinedAt)
		}
		return fds.line0LocID
	}
	scope = e.dbg.internFileScope(scope, loc.FileIdx, baseFileID)
	return e.dbg.internLoc(loc.Line, loc.Col, scope, inlinedAt)
}

func (e *emitter) debugLocForValue(fs *funcState, v *lir.Value) int {
	if fs.dbg == nil || v == nil {
		return -1
	}
	if e.lineTableOnly && !v.Loc.IsValid() && v.InlSite == 0 &&
		v.Op != lir.OpCall && v.Op != lir.OpCallIndirect {
		return -1
	}
	return e.debugLocFor(fs, v.Loc, v.InlSite)
}

func (e *emitter) debugLocForBlock(fs *funcState, b *lir.Block) int {
	if fs.dbg == nil || b == nil {
		return -1
	}
	if b.Kind() == lir.BlockInvoke && b.NumControls() > 0 {
		return e.debugLocForValue(fs, fs.fn.Value(b.Control(0)))
	}
	if e.lineTableOnly && !b.TermLoc().IsValid() && b.TermInlSite() == 0 {
		return -1
	}
	return e.debugLocFor(fs, b.TermLoc(), b.TermInlSite())
}

// emitWithDbgLoc runs fn while capturing its emitted LLVM IR into e.dbgBuf,
// then appends `, !dbg !<locID>` to every emitted instruction line (respecting
// multi-line invoke, switch, and landingpad syntax and skipping labels/allocas).
func (e *emitter) emitWithDbgLoc(locID int, fn func() error) error {
	if locID < 0 {
		return fn()
	}
	e.dbgBuf.Reset()
	e.out, e.dbgBuf = e.dbgBuf, e.out
	err := fn()
	e.out, e.dbgBuf = e.dbgBuf, e.out
	if err != nil {
		return err
	}
	e.writeWithDbgLoc(e.dbgBuf.String(), locID)
	return nil
}

func (e *emitter) writeWithDbgLoc(chunk string, locID int) {
	if chunk == "" {
		return
	}
	var suffixBuf [32]byte
	suffix := append(suffixBuf[:0], ", !dbg !"...)
	suffix = strconv.AppendInt(suffix, int64(locID), 10)

	rest := chunk
	for len(rest) > 0 {
		nl := strings.IndexByte(rest, '\n')
		var line, nextRest string
		if nl < 0 {
			line = rest
			nextRest = ""
		} else {
			line = rest[:nl]
			nextRest = rest[nl+1:]
		}
		if nextRest == "" && nl < 0 && line == "" {
			break
		}
		attach := false
		if strings.HasPrefix(line, "  ") {
			if strings.HasPrefix(line, "    ") {
				// Continuation line of invoke, landingpad, or switch case.
				if strings.HasPrefix(line, "          to label ") || strings.HasPrefix(line, "          catch ") {
					attach = true
				} else if line == "          cleanup" {
					nextIsCatch := strings.HasPrefix(nextRest, "          catch ")
					attach = !nextIsCatch
				}
			} else {
				trimmed := line[2:]
				rhs := trimmed
				if eq := strings.Index(trimmed, " = "); eq >= 0 {
					rhs = trimmed[eq+3:]
				}
				switch {
				case trimmed == "]":
					attach = true
				case strings.HasPrefix(rhs, "switch "),
					strings.HasPrefix(rhs, "invoke "),
					strings.HasPrefix(rhs, "landingpad "),
					strings.HasPrefix(rhs, "alloca "),
					strings.HasPrefix(rhs, "phi "):
					attach = false
				default:
					attach = true
				}
			}
		}
		e.out.WriteString(line)
		if attach {
			e.out.Write(suffix)
		}
		e.out.WriteByte('\n')
		rest = nextRest
	}
}
