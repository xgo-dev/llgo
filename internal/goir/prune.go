package goir

import (
	"errors"
	"maps"
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// PruneOptions selects package-level items to remove or hollow out when
// producing a reduced Stage 2 GoIR snapshot.
type PruneOptions struct {
	DropFuncs      map[string]bool
	DropFuncBodies map[string]bool
	DropGlobals    map[string]bool
}

// ClonePruned returns a new frozen root Package (parent == nil) derived from p
// with the requested functions, function bodies, and globals pruned. The result
// is validated with Package.Verify before sealing so it is always safe to pass
// to EncodePackage. The receiver p is never mutated.
func (p *Package) ClonePruned(opts PruneOptions) (*Package, error) {
	if p == nil || !p.IsFrozen() || len(p.types) == 0 || p.exportOnly || p.parent != nil || len(p.coroFrames) != 0 || len(p.derivedFacts) != 0 {
		return nil, errors.New("goir: ClonePruned requires a frozen, complete Stage 2 package")
	}
	ws, as := p.layoutWidths()
	out := &Package{
		pkgPath:      p.pkgPath,
		wordSize:     ws,
		addrSize:     as,
		types:        cloneTypeRecords(p.types),
		tupleCache:   maps.Clone(p.tupleCache),
		symbols:      slices.Clone(p.symbols),
		symIndex:     maps.Clone(p.symIndex),
		srcFiles:     slices.Clone(p.srcFiles),
		srcFileIndex: maps.Clone(p.srcFileIndex),
		pkgNames:     maps.Clone(p.pkgNames),
		funcIndex:    make(map[string]int, len(p.funcs)),
	}

	if len(p.globals) > 0 {
		out.globals = make([]Global, 0, len(p.globals))
		for _, g := range p.globals {
			if opts.DropGlobals[g.Sym] {
				continue
			}
			cp := g
			cp.data = g.DataCopy()
			cp.relocs = g.RelocsCopy()
			out.globals = append(out.globals, cp)
		}
	}

	if len(p.embeds) > 0 {
		out.embeds = make([]EmbedBlob, len(p.embeds))
		for i, e := range p.embeds {
			cp := e
			cp.data = e.DataCopy()
			out.embeds[i] = cp
		}
	}

	out.funcs = make([]*funcData, 0, len(p.funcs))
	for _, rec := range p.funcs {
		if rec == nil || opts.DropFuncs[rec.sym] {
			continue
		}
		var cp *funcData
		if opts.DropFuncBodies[rec.sym] && len(rec.blocks) > 0 {
			cp = &funcData{
				sym:            rec.sym,
				sigID:          rec.sigID,
				policy:         rec.policy,
				targetFeatures: rec.targetFeatures,
				wasmImportMod:  rec.wasmImportMod,
				wasmImportName: rec.wasmImportName,
				wasmExportName: rec.wasmExportName,
				loc:            rec.loc,
				pkg:            out,
				committed:      true,
			}
		} else {
			cp = cloneFuncDataForRoot(rec, out)
		}
		out.funcIndex[cp.sym] = len(out.funcs)
		out.funcs = append(out.funcs, cp)
	}

	if len(p.initSyms) > 0 {
		out.initSyms = make([]SymID, 0, len(p.initSyms))
		for _, id := range p.initSyms {
			if int(id) < len(p.symbols) && opts.DropFuncs[p.symbols[id]] {
				continue
			}
			out.initSyms = append(out.initSyms, id)
		}
	}

	if p.summary != nil {
		sum := p.summary.Clone()
		if len(sum.Funcs) > 0 {
			kept := make([]FuncSummary, 0, len(sum.Funcs))
			for _, fs := range sum.Funcs {
				if opts.DropFuncs[fs.Sym] {
					continue
				}
				if opts.DropFuncBodies[fs.Sym] {
					fs.InlineCandidate = false
				}
				kept = append(kept, fs)
			}
			sum.Funcs = kept
		}
		out.setOwnedSummary(sum)
	}

	if err := out.Verify(); err != nil {
		return nil, err
	}
	out.frozen.Store(true)
	return out, nil
}

func cloneTypeRecords(src []typeRecord) []typeRecord {
	dst := make([]typeRecord, len(src))
	for i, tr := range src {
		tr.fields = slices.Clone(tr.fields)
		tr.methods = slices.Clone(tr.methods)
		tr.params = slices.Clone(tr.params)
		tr.results = slices.Clone(tr.results)
		tr.tupleElems = slices.Clone(tr.tupleElems)
		dst[i] = tr
	}
	return dst
}

func cloneFuncDataForRoot(src *funcData, dstPkg *Package) *funcData {
	totalArgs := 0
	for i := range src.values {
		totalArgs += int(src.values[i].argLen)
	}
	cpValues := slices.Clone(src.values)
	cpArgs := make([]ssa.ValueID, 0, totalArgs)
	for i := range cpValues {
		v := &cpValues[i]
		if v.argLen == 0 {
			v.argOff = 0
			continue
		}
		off := uint32(len(cpArgs))
		cpArgs = append(cpArgs, src.args[v.argOff:v.argOff+uint32(v.argLen)]...)
		v.argOff = off
	}
	cp := &funcData{
		sym:            src.sym,
		sigID:          src.sigID,
		policy:         src.policy,
		targetFeatures: src.targetFeatures,
		wasmImportMod:  src.wasmImportMod,
		wasmImportName: src.wasmImportName,
		wasmExportName: src.wasmExportName,
		loc:            src.loc,
		vars:           cloneVarDebugs(src.vars),
		inlSites:       slices.Clone(src.inlSites),
		scopes:         slices.Clone(src.scopes),
		retSlots:       slices.Clone(src.retSlots),
		blocks:         make([]blockData, len(src.blocks)),
		values:         cpValues,
		args:           cpArgs,
		pkg:            dstPkg,
		committed:      true,
	}
	for i := range src.blocks {
		b := &src.blocks[i]
		cp.blocks[i] = blockData{
			id:        b.id,
			preds:     slices.Clone(b.preds),
			succs:     slices.Clone(b.succs),
			values:    slices.Clone(b.values),
			kind:      b.kind,
			controls:  slices.Clone(b.controls),
			swCases:   slices.Clone(b.swCases),
			termLoc:   b.termLoc,
			termInl:   b.termInl,
			termScope: b.termScope,
		}
	}
	return cp
}
