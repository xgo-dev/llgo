package lower

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func isWasmLikelyFuncSym(sym string) bool {
	if sym == "" || strings.HasPrefix(sym, "rtti.") || strings.HasPrefix(sym, "itab.") ||
		strings.HasPrefix(sym, "__llgo.") || strings.Contains(sym, "$funcval") ||
		strings.Contains(sym, "$static.") || strings.Contains(sym, "$str.") ||
		strings.Contains(sym, "$gc.") || strings.HasPrefix(sym, "wasi_snapshot_preview1.") ||
		strings.HasPrefix(sym, "gojs.") {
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
func finalizeWasmCGU(cgu *lir.CGU, pkg *goir.Package, facts *ipa.ProgramFacts, pl *pkgLowerer) {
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
		} else if name, ok := strings.CutPrefix(sym, "gojs."); ok {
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

	// Declare address-only external function symbols so wasm-ld sees FUNCTION.
	var extFuncs []string
	for sym := range addrRefs {
		if existingFuncs[sym] || pl.seenFuncs[sym] || pl.seenGlobals[sym] ||
			strings.HasPrefix(sym, "wasi_snapshot_preview1.") || strings.HasPrefix(sym, "gojs.") {
			continue
		}
		if _, isCalled := called[sym]; isCalled {
			continue
		}
		isFn := (facts != nil && facts.HasFunc(sym)) ||
			(pkg != nil && pkg.Func(sym).Valid()) ||
			isWasmLikelyFuncSym(sym)
		if isFn {
			extFuncs = append(extFuncs, sym)
		}
	}
	slices.Sort(extFuncs)
	for _, sym := range extFuncs {
		cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{CallConv: lir.CCGo},
		})
		existingFuncs[sym] = true
		pl.seenFuncs[sym] = true
	}
}
