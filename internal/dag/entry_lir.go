package dag

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// buildEntryMainCGU synthesizes the minimal OS/Wasm startup entry point
// `main(argc, argv, envp) int32` (or `main(argc, argv) int32` on Wasm) directly
// as a verified Layer-2 *lir.CGU with zero C source, zero stdio headers, and
// zero host libc dependency.
func buildEntryMainCGU(spec *target.Spec, initSyms []string, mainSym string) (*lir.CGU, error) {
	return buildEntryMainCGUWithArgs(spec, initSyms, mainSym, "")
}

func buildEntryMainCGUWithArgs(spec *target.Spec, initSyms []string, mainSym string, initArgsEnvSym string) (*lir.CGU, error) {
	if mainSym == "" {
		return nil, fmt.Errorf("dag: entry main symbol is empty")
	}
	addrSize := int64(8)
	if spec != nil && spec.PtrSize() > 0 {
		addrSize = spec.PtrSize()
	}

	cgu := lir.NewCGU("llgo.entry.main", addrSize)
	tyVoid := cgu.AddType(lir.PhysVoid, 0, 1)
	tyI32 := cgu.AddType(lir.PhysI32, 4, 4)
	tyPtr := cgu.AddType(lir.PhysPtr, addrSize, addrSize)

	declared := make(map[string]bool, len(initSyms)+2)
	declareVoidGoFunc := func(sym string) {
		if sym == "" || declared[sym] {
			return
		}
		declared[sym] = true
		cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Sig:     lir.FuncSig{CallConv: lir.CCGo},
			Linkage: lir.LinkExternal,
			Vis:     lir.VisDefault,
		})
	}
	isEmbedded := spec != nil && spec.IsBareMetal()
	if initArgsEnvSym != "" && !isEmbedded && (spec == nil || !spec.IsWasm()) {
		declared[initArgsEnvSym] = true
		cgu.AddFunc(lir.FuncSpec{
			Sym: initArgsEnvSym,
			Sig: lir.FuncSig{
				CallConv: lir.CCGo,
				Params: []lir.ParamSpec{
					{TypeID: tyI32},
					{TypeID: tyPtr},
					{TypeID: tyPtr},
				},
			},
			Linkage: lir.LinkExternal,
			Vis:     lir.VisDefault,
		})
	}
	for _, sym := range initSyms {
		declareVoidGoFunc(sym)
	}
	declareVoidGoFunc(mainSym)

	var params []lir.ParamSpec
	var mainAttr lir.FuncAttr
	switch {
	case isEmbedded:
		mainAttr = lir.AttrNoUnwind
	case spec != nil && spec.IsWasm():
		params = []lir.ParamSpec{
			{TypeID: tyI32},
			{TypeID: tyPtr},
		}
	default:
		params = []lir.ParamSpec{
			{TypeID: tyI32},
			{TypeID: tyPtr},
			{TypeID: tyPtr},
		}
	}

	mainFn := cgu.AddFunc(lir.FuncSpec{
		Sym: "main",
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params:   params,
			Results:  []lir.TypeID{tyI32},
		},
		Linkage: lir.LinkExternal,
		Vis:     lir.VisDefault,
		Attr:    mainAttr,
	})
	blk := mainFn.NewBlock()
	if initArgsEnvSym != "" && !isEmbedded && (spec == nil || !spec.IsWasm()) {
		pArgc := blk.AddValue(lir.OpParam, tyI32, 0, "")
		pArgv := blk.AddValue(lir.OpParam, tyPtr, 1, "")
		pEnvp := blk.AddValue(lir.OpParam, tyPtr, 2, "")
		blk.AddValue(lir.OpCall, tyVoid, 0, initArgsEnvSym, pArgc.ID, pArgv.ID, pEnvp.ID)
	}
	for _, sym := range initSyms {
		if sym != "" {
			blk.AddValue(lir.OpCall, tyVoid, 0, sym)
		}
	}
	blk.AddValue(lir.OpCall, tyVoid, 0, mainSym)
	zero := blk.AddValue(lir.OpConstInt, tyI32, 0, "")
	blk.Set(lir.BlockRet, []lir.ValueID{zero.ID}, nil)

	if err := cgu.Verify(); err != nil {
		return nil, fmt.Errorf("dag: verify synthesized entry main CGU: %w", err)
	}
	cgu.Hash = cgu.ComputeHash()
	return cgu, nil
}

func (d *Driver) getOrBuildEntryMain(
	diskCache *DiskCache,
	spec *target.Spec,
	initSyms []string,
	mainSym string,
	initArgsEnvSym string,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
) (ArtifactRef, error) {
	cgu, err := buildEntryMainCGUWithArgs(spec, initSyms, mainSym, initArgsEnvSym)
	if err != nil {
		return ArtifactRef{}, err
	}
	if diskCache == nil {
		diskCache = d.diskCache
	}

	key := ObjectKey(d.backend, cgu.Hash, [32]byte{}, baseCodegenCfg)
	if ref, hit, gerr := diskCache.Get(key); gerr == nil && hit {
		return ref, nil
	}
	return d.objFlight.Do(key, func() (ArtifactRef, error) {
		if ref, hit, gerr := diskCache.Get(key); gerr == nil && hit {
			return ref, nil
		}
		out, cerr := d.backend.CompileCGU(cgu, backendOpts)
		if cerr != nil {
			return ArtifactRef{}, fmt.Errorf("dag: compile synthesized entry main CGU: %w", cerr)
		}
		payload, perr := selectBackendArtifact(out, backendOpts)
		if perr != nil {
			return ArtifactRef{}, fmt.Errorf("dag: entry main artifact: %w", perr)
		}
		ref, serr := diskCache.PutBytes(key, payload)
		if serr != nil {
			return ArtifactRef{}, fmt.Errorf("dag: cache entry main artifact: %w", serr)
		}
		return ref, nil
	})
}
