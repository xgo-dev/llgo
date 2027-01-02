package inline

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// inlineDebugCtx maps callee source locations and nested InlSite chains into
// the caller's package source-file table and FuncBuilder InlSite table.
type inlineDebugCtx struct {
	pkg      *goir.Package
	callee   goir.Func
	crossPkg bool
	fileMemo map[uint32]uint32
	rootSite int32 // 1-based index of this inline site in caller fb.inlSites
}

func newInlineDebugCtx(
	pkg *goir.Package,
	fb *goir.FuncBuilder,
	callee goir.Func,
	callVal goir.Value,
	crossPkg bool,
) *inlineDebugCtx {
	ctx := &inlineDebugCtx{
		pkg:      pkg,
		callee:   callee,
		crossPkg: crossPkg,
	}
	if crossPkg {
		ctx.fileMemo = make(map[uint32]uint32, 4)
	}
	parent := callVal.InlSite() - 1 // 0 -> -1 (direct), k>0 -> k-1 (0-based parent)
	var callScope int32
	if parent < 0 {
		callScope = callVal.Scope()
	}
	ctx.rootSite = fb.AddInlSite(goir.InlSite{
		CalleeSym: callee.Sym(),
		CalleeLoc: ctx.mapLoc(callee.Loc()),
		CallLoc:   callVal.Loc(),
		Parent:    parent,
		CallScope: callScope,
	})
	for i := range callee.NumInlSites() {
		ns := callee.InlSite(i)
		np := ctx.rootSite - 1
		if ns.Parent >= 0 {
			np = ctx.rootSite + ns.Parent
		}
		fb.AddInlSite(goir.InlSite{
			CalleeSym: ns.CalleeSym,
			CalleeLoc: ctx.mapLoc(ns.CalleeLoc),
			CallLoc:   ctx.mapLoc(ns.CallLoc),
			Parent:    np,
		})
	}
	return ctx
}

func (c *inlineDebugCtx) mapLoc(loc goir.SrcLoc) goir.SrcLoc {
	if c == nil || !c.crossPkg || loc.FileIdx == 0 {
		return loc
	}
	if mapped, ok := c.fileMemo[loc.FileIdx]; ok {
		loc.FileIdx = mapped
		return loc
	}
	file, _, _ := c.callee.ResolveLoc(goir.SrcLoc{FileIdx: loc.FileIdx, Line: 1})
	mapped := c.pkg.InternSrcFile(file)
	c.fileMemo[loc.FileIdx] = mapped
	loc.FileIdx = mapped
	return loc
}

func (c *inlineDebugCtx) mapInlSite(site int32) int32 {
	if c == nil {
		return site
	}
	if site <= 0 {
		return c.rootSite
	}
	return c.rootSite + site
}

func stampDebug(fb *goir.FuncBuilder, id ssa.ValueID, src goir.Value, dbg *inlineDebugCtx) {
	loc := src.Loc()
	site := src.InlSite()
	if dbg != nil {
		loc = dbg.mapLoc(loc)
		site = dbg.mapInlSite(site)
	}
	if loc.FileIdx != 0 || loc.Line != 0 || loc.Col != 0 {
		fb.Value(id).SetLoc(loc)
	}
	if site != 0 {
		fb.Value(id).SetInlSite(site)
		fb.Value(id).SetScope(0)
	}
}

func stampBlockDebug(fb *goir.FuncBuilder, blk ssa.BlockID, ob goir.Block, dbg *inlineDebugCtx) {
	loc := ob.TermLoc()
	site := ob.TermInlSite()
	if dbg != nil {
		loc = dbg.mapLoc(loc)
		site = dbg.mapInlSite(site)
	}
	if loc.FileIdx != 0 || loc.Line != 0 || loc.Col != 0 || site != 0 {
		fb.SetBlockLoc(blk, loc, site)
	}
}
