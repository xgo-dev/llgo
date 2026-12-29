package dag

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func isGoJSWasmSpec(spec *target.Spec) bool {
	if spec == nil || !spec.IsWasm() || !strings.EqualFold(spec.GOOS, "js") || spec.PtrSize() != 4 {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(spec.WasmProvider), "emscripten") &&
		!slices.Contains(spec.BuildTags, "llgo.wasm.emscripten") &&
		!slices.Contains(spec.BuildTags, "llgo.wasm.emscripten.memory64")
}

func declareGoJSRuntimeHooks(cgu *lir.CGU, declared map[string]bool, tyI32, tyPtr lir.TypeID) {
	declared["runtime.rtJSInitArgsEnv"] = true
	cgu.AddFunc(lir.FuncSpec{
		Sym: "runtime.rtJSInitArgsEnv",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: tyI32}, {TypeID: tyPtr}},
		},
		Linkage: lir.LinkExternal,
		Vis:     lir.VisDefault,
	})
	declared["runtime.rtJSRunMain"] = true
	cgu.AddFunc(lir.FuncSpec{
		Sym: "runtime.rtJSRunMain",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: tyPtr}},
		},
		Linkage: lir.LinkExternal,
		Vis:     lir.VisDefault,
	})
	declared["runtime.rtJSResume"] = true
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.rtJSResume",
		Sig:     lir.FuncSig{CallConv: lir.CCGo},
		Linkage: lir.LinkExternal,
		Vis:     lir.VisDefault,
	})
	declared["runtime.rtJSGetSP"] = true
	cgu.AddFunc(lir.FuncSpec{
		Sym: "runtime.rtJSGetSP",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Results:  []lir.TypeID{tyI32},
		},
		Linkage: lir.LinkExternal,
		Vis:     lir.VisDefault,
		Attr:    lir.AttrNoUnwind,
	})
}

func emitGoJSWasmExports(cgu *lir.CGU, mainAttr lir.FuncAttr, tyVoid, tyI32, tyPtr lir.TypeID) {
	runFn := cgu.AddFunc(lir.FuncSpec{
		Sym: "__llgo_wasm_export_run",
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params:   []lir.ParamSpec{{TypeID: tyI32}, {TypeID: tyPtr}},
		},
		Linkage:  lir.LinkExternal,
		Vis:      lir.VisDefault,
		Attr:     mainAttr,
		Platform: lir.PlatformAttr{WasmExportName: "run"},
	})
	rblk := runFn.NewBlock()
	rArgc := rblk.AddValue(lir.OpParam, tyI32, 0, "")
	rArgv := rblk.AddValue(lir.OpParam, tyPtr, 1, "")
	rblk.AddValue(lir.OpCall, tyI32, 0, "main", rArgc.ID, rArgv.ID)
	rblk.Set(lir.BlockRet, nil, nil)

	resumeFn := cgu.AddFunc(lir.FuncSpec{
		Sym:      "__llgo_wasm_export_resume",
		Sig:      lir.FuncSig{CallConv: lir.CCC},
		Linkage:  lir.LinkExternal,
		Vis:      lir.VisDefault,
		Attr:     mainAttr,
		Platform: lir.PlatformAttr{WasmExportName: "resume"},
	})
	resBlk := resumeFn.NewBlock()
	resBlk.AddValue(lir.OpCall, tyVoid, 0, "runtime.rtJSResume")
	resBlk.Set(lir.BlockRet, nil, nil)

	getspFn := cgu.AddFunc(lir.FuncSpec{
		Sym: "__llgo_wasm_export_getsp",
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Results:  []lir.TypeID{tyI32},
		},
		Linkage:  lir.LinkExternal,
		Vis:      lir.VisDefault,
		Attr:     lir.AttrNoUnwind,
		Platform: lir.PlatformAttr{WasmExportName: "getsp"},
	})
	spBlk := getspFn.NewBlock()
	spVal := spBlk.AddValue(lir.OpCall, tyI32, 0, "runtime.rtJSGetSP")
	spBlk.Set(lir.BlockRet, []lir.ValueID{spVal.ID}, nil)
}
