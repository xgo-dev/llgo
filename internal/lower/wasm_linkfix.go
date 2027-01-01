package lower

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func wasmReflectFuncSigs(spec *target.Spec) map[string]reflectdata.FuncRelocSig {
	if spec != nil && spec.IsWasm() {
		return make(map[string]reflectdata.FuncRelocSig)
	}
	return nil
}

func isWasmLikelyFuncSym(sym string) bool {
	if sym == "" || strings.HasPrefix(sym, "rtti.") || strings.HasPrefix(sym, "itab.") ||
		strings.HasPrefix(sym, "__llgo.") || strings.Contains(sym, "$funcval") ||
		strings.Contains(sym, "$static.") || strings.Contains(sym, "$str.") ||
		strings.Contains(sym, "$gc.") || strings.HasSuffix(sym, "$gcCoroNode") ||
		strings.HasPrefix(sym, "wasi_snapshot_preview1.") ||
		strings.HasPrefix(sym, gojsRawImportPrefix) || strings.HasPrefix(sym, "gojs.") {
		return false
	}
	return strings.HasPrefix(sym, "(") ||
		strings.Contains(sym, "$func") ||
		strings.HasSuffix(sym, "$eq") ||
		strings.HasSuffix(sym, "$thunk") ||
		strings.HasSuffix(sym, "$resume") ||
		strings.HasSuffix(sym, "$registerTypelinks")
}

// finalizeWasmCGU applies Wasm-specific link compatibility adjustments:
//  1. Weakens GOROOT internal/runtime/maps `runtime.*` linkname pushes so
//     freestanding.go's pure-Go map implementation wins without duplicate-symbol
//     conflicts when reflect imports internal/runtime/maps for Map/Iter types.
//  2. Emits explicit external function declarations for functions referenced
//     across packages or shards via data relocations / OpSymAddr so wasm-ld
//     always sees WASM_SYMBOL_TYPE_FUNCTION rather than WASM_SYMBOL_TYPE_DATA.
func finalizeWasmCGU(cgu *lir.CGU, pkg *goir.Package, facts *ipa.ProgramFacts, pl *pkgLowerer, reflectFuncSigs map[string]reflectdata.FuncRelocSig) {
	if pkg != nil && pkg.PkgPath() == "internal/runtime/maps" {
		for _, fn := range cgu.Funcs {
			if fn != nil && fn.NumBlocks() > 0 && strings.HasPrefix(fn.Spec.Sym, "runtime.") {
				fn.Spec.Linkage = lir.LinkWeak
			}
		}
	}
	if pkg != nil && pkg.PkgPath() == "reflect" {
		for _, fn := range cgu.Funcs {
			if fn != nil && fn.NumBlocks() > 0 &&
				(fn.Spec.Sym == "reflect.mapIterStart" || fn.Spec.Sym == "reflect.mapIterNext") {
				fn.Spec.Linkage = lir.LinkWeak
			}
		}
	}

	existingFuncs := make(map[string]bool, len(cgu.Funcs))
	for _, fn := range cgu.Funcs {
		if fn != nil && fn.Spec.Sym != "" {
			existingFuncs[fn.Spec.Sym] = true
		}
	}
	existingGlobals := make(map[string]bool, len(cgu.Globals))
	for i := range cgu.Globals {
		if sym := cgu.Globals[i].Sym; sym != "" {
			existingGlobals[sym] = true
		}
	}

	type callSigRec struct {
		ret    lir.TypeID
		cc     lir.CallConv
		params []lir.ParamSpec
	}
	called := make(map[string]callSigRec)
	mismatched := make(map[string]bool)
	var calledOrder []string
	addrRefs := make(map[string]bool)

	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.AuxSym == "" {
					continue
				}
				switch v.Op {
				case lir.OpCall:
					if existingFuncs[v.AuxSym] || pl.seenFuncs[v.AuxSym] || mismatched[v.AuxSym] {
						continue
					}
					cc := lir.CallConv(v.AuxInt)
					var params []lir.ParamSpec
					if cs, hasSig := fn.CallSig(v.ID); hasSig {
						if cs.CallConv != lir.CCGo {
							cc = cs.CallConv
						}
						if len(cs.Params) == v.NumArgs() {
							params = slices.Clone(cs.Params)
						}
					}
					if params == nil {
						params = make([]lir.ParamSpec, v.NumArgs())
						for ai := range v.NumArgs() {
							params[ai] = lir.ParamSpec{TypeID: v.Arg(ai).TypeID}
						}
					}
					if prev, ok := called[v.AuxSym]; ok {
						if !lirTypesEqual(cgu, prev.ret, v.TypeID) || prev.cc != cc || !lirParamSpecsEqual(cgu, prev.params, params) {
							mismatched[v.AuxSym] = true
						}
					} else {
						called[v.AuxSym] = callSigRec{ret: v.TypeID, cc: cc, params: params}
						calledOrder = append(calledOrder, v.AuxSym)
					}
				case lir.OpSymAddr:
					addrRefs[v.AuxSym] = true
				}
			}
		}
	}
	for i := range cgu.Globals {
		for _, rel := range cgu.Globals[i].Relocs {
			if rel.Sym != "" {
				addrRefs[rel.Sym] = true
			}
		}
	}

	// Declare cross-shard/cross-package directly called functions that are also
	// referenced by address (or inlined WASI/gojs imports needing wasm-import-module)
	// so every shard and module shares the exact function signature and import attrs.
	for _, sym := range calledOrder {
		var importMod, importName string
		if name, ok := strings.CutPrefix(sym, "wasi_snapshot_preview1."); ok {
			importMod, importName = "wasi_snapshot_preview1", name
		} else if name, ok := strings.CutPrefix(sym, gojsRawImportPrefix); ok {
			importMod, importName = "gojs", name
		} else if name, ok := strings.CutPrefix(sym, "gojs."); ok && pl.tl.addrSize != 4 {
			importMod, importName = "gojs", name
		}
		if (!addrRefs[sym] && importMod == "") || mismatched[sym] || existingFuncs[sym] || pl.seenFuncs[sym] {
			continue
		}
		dc := called[sym]
		var results []lir.TypeID
		if cgu.Type(dc.ret).Kind() != lir.PhysVoid {
			results = []lir.TypeID{dc.ret}
		}
		spec := lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{CallConv: dc.cc, Params: dc.params, Results: results},
		}
		if importMod != "" {
			spec.Platform.WasmImportMod = importMod
			spec.Platform.WasmImportName = importName
		}
		cgu.AddFunc(spec)
		existingFuncs[sym] = true
		pl.seenFuncs[sym] = true
	}

	// Collect exact Go function signatures for address-only cross-package
	// functions (e.g. ignoringEINTRIO(syscall.Write, ...)) so wasm-ld sees the
	// matching Wasm function type when -O2 devirtualizes an indirect call.
	addrFuncSigs := collectWasmAddrFuncSigs(pkg)

	// Declare address-only external function symbols so wasm-ld sees FUNCTION
	// with the exact Go function signature when known.
	var extFuncs []string
	for sym := range addrRefs {
		if existingFuncs[sym] || existingGlobals[sym] || pl.seenFuncs[sym] || pl.seenGlobals[sym] ||
			strings.HasPrefix(sym, "wasi_snapshot_preview1.") ||
			strings.HasPrefix(sym, gojsRawImportPrefix) ||
			strings.HasPrefix(sym, "gojs.") {
			continue
		}
		if _, isCalled := called[sym]; isCalled {
			continue
		}
		isFn := (facts != nil && facts.HasFunc(sym)) ||
			(pkg != nil && pkg.Func(sym).Valid()) ||
			addrFuncSigs[sym].Valid() ||
			reflectFuncSigs[sym].Sig.Valid() ||
			isWasmLikelyFuncSym(sym)
		if isFn {
			extFuncs = append(extFuncs, sym)
		}
	}
	slices.Sort(extFuncs)
	for _, sym := range extFuncs {
		sig := lir.FuncSig{CallConv: lir.CCGo}
		if ft, ok := addrFuncSigs[sym]; ok && ft.Valid() && ft.Kind() == goir.TypeFunc {
			if lsig, err := pl.tl.lowerFuncSig(ft, ipa.EscapeSummary{}, pl.opts.CallConv); err == nil {
				sig = lsig.sig
			}
		} else if rs, ok := reflectFuncSigs[sym]; ok && rs.Sig.Valid() && rs.Sig.Kind() == goir.TypeFunc {
			if lsig, ok := lowerWasmReflectFuncSig(pl, rs); ok {
				sig = lsig
			}
		} else if pkg != nil {
			if gf := pkg.Func(sym); gf.Valid() && gf.Sig().Valid() && gf.Sig().Kind() == goir.TypeFunc {
				if lsig, err := pl.tl.lowerFuncSig(gf.Sig(), ipa.EscapeSummary{}, pl.opts.CallConv); err == nil {
					sig = lsig.sig
				}
			}
		}
		cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Sig:     sig,
		})
		existingFuncs[sym] = true
		pl.seenFuncs[sym] = true
	}
}

func lowerWasmReflectFuncSig(pl *pkgLowerer, rs reflectdata.FuncRelocSig) (lir.FuncSig, bool) {
	if !rs.Recv.Valid() {
		lsig, err := pl.tl.lowerFuncSig(rs.Sig, ipa.EscapeSummary{}, pl.opts.CallConv)
		return lsig.sig, err == nil
	}
	nParams := rs.Sig.NumParams()
	params := make([]goir.Type, 0, nParams+1)
	params = append(params, rs.Recv)
	for i := range nParams {
		params = append(params, rs.Sig.Param(i))
	}
	results := make([]goir.Type, rs.Sig.NumResults())
	for i := range results {
		results[i] = rs.Sig.Result(i)
	}
	lsig, err := pl.tl.lowerCallSig(params, results, pl.opts.CallConv, false)
	return lsig.sig, err == nil
}

func findFuncTypeAtOffset(t goir.Type, off int64) goir.Type {
	if !t.Valid() || off < 0 || off >= t.Size() {
		return goir.Type{}
	}
	switch t.Kind() {
	case goir.TypeFunc:
		if off == 0 {
			return t
		}
	case goir.TypeStruct:
		for i := range t.NumFields() {
			f := t.Field(i)
			ft := t.FieldType(i)
			if off >= f.Offset && off < f.Offset+ft.Size() {
				return findFuncTypeAtOffset(ft, off-f.Offset)
			}
		}
	case goir.TypeArray:
		elem := t.Elem()
		if sz := elem.Size(); sz > 0 {
			return findFuncTypeAtOffset(elem, off%sz)
		}
	}
	return goir.Type{}
}

func collectWasmAddrFuncSigs(pkg *goir.Package) map[string]goir.Type {
	if pkg == nil {
		return nil
	}
	sigs := make(map[string]goir.Type)
	mismatched := make(map[string]bool)
	record := func(sym string, ft goir.Type) {
		if sym == "" || !ft.Valid() || ft.Kind() != goir.TypeFunc || mismatched[sym] {
			return
		}
		if prev, ok := sigs[sym]; ok {
			if prev.ID() != ft.ID() {
				delete(sigs, sym)
				mismatched[sym] = true
			}
			return
		}
		sigs[sym] = ft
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
				if v.Op() == goir.OpFuncAddr {
					record(v.SymName(), v.Type())
				}
			}
		}
	}
	for gi := range pkg.NumGlobals() {
		g := pkg.Global(gi)
		nRel := g.RelocsLen()
		if nRel == 0 {
			continue
		}
		gt := pkg.Type(g.TypeID)
		for ri := range nRel {
			rel := g.Reloc(ri)
			if rel.Kind != goir.GlobalRelocFuncVal && rel.Kind != goir.GlobalRelocFuncAddr {
				continue
			}
			if ft := findFuncTypeAtOffset(gt, rel.Offset); ft.Valid() {
				record(rel.Sym, ft)
			}
		}
	}
	return sigs
}
