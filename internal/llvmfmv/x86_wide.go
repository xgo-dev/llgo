package llvmfmv

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// x86TypeWideBits returns the widest x86 vector ABI width required to pass or
// return tid by value: 512 for >=512-bit vectors, 256 for >=256-bit vectors,
// or 0 for scalar/pointer/128-bit types.
func x86TypeWideBits(cgu *lir.CGU, tid lir.TypeID) int {
	t := cgu.Type(tid)
	switch t.Kind() {
	case lir.PhysVec:
		bits := t.Size() * 8
		if bits >= 512 {
			return 512
		}
		if bits >= 256 {
			return 256
		}
		return 0
	case lir.PhysStruct:
		w := 0
		for i := range t.NumFields() {
			if fw := x86TypeWideBits(cgu, t.FieldID(i)); fw > w {
				w = fw
			}
		}
		return w
	case lir.PhysArray:
		if t.ArrayLen() > 0 {
			return x86TypeWideBits(cgu, t.Elem().ID())
		}
		return 0
	default:
		return 0
	}
}

// x86SigWideBits returns the widest x86 vector ABI width (0, 256, or 512)
// required by non-ByVal/non-SRet parameters or return values in sig.
func x86SigWideBits(cgu *lir.CGU, sig lir.FuncSig) int {
	w := 0
	for _, p := range sig.Params {
		if p.IsByVal() || p.IsSRet() {
			continue
		}
		if pw := x86TypeWideBits(cgu, p.TypeID); pw > w {
			w = pw
		}
	}
	for _, rt := range sig.Results {
		if rw := x86TypeWideBits(cgu, rt); rw > w {
			w = rw
		}
	}
	return w
}

// x86CallWideBits returns the widest x86 vector ABI width (0, 256, or 512)
// required by an OpCall or OpCallIndirect instruction v inside fn.
func x86CallWideBits(cgu *lir.CGU, fn *lir.Func, v *lir.Value) int {
	if v.Op != lir.OpCall && v.Op != lir.OpCallIndirect {
		return 0
	}
	if v.Op == lir.OpCall && x86QuerySymToBit[v.AuxSym] != 0 {
		return 0
	}
	w := x86TypeWideBits(cgu, v.TypeID)
	if cs, ok := fn.CallSig(v.ID); ok {
		if sw := x86SigWideBits(cgu, cs); sw > w {
			w = sw
		}
		return w
	}
	start := 0
	if v.Op == lir.OpCallIndirect {
		start = 1
	}
	for i := start; i < v.NumArgs(); i++ {
		if aw := x86TypeWideBits(cgu, v.Arg(i).TypeID); aw > w {
			w = aw
		}
	}
	return w
}

func x86WidthFeatureString(bits int) string {
	switch {
	case bits >= 512:
		return "+avx,+avx512f"
	case bits >= 256:
		return "+avx"
	default:
		return ""
	}
}

func x86TargetRegBits(spec *target.Spec, extraFeatures string) int {
	w := 128
	if spec != nil {
		switch strings.ToLower(strings.TrimSpace(spec.CPU)) {
		case "x86-64-v3", "haswell", "broadwell", "skylake", "znver1", "znver2", "znver3":
			w = max(w, 256)
		case "x86-64-v4", "skylake-avx512", "cascadelake", "icelake-client", "icelake-server", "sapphirerapids", "znver4", "znver5":
			w = max(w, 512)
		}
		w = max(w, x86FeaturesRegBits(spec.Features))
	}
	w = max(w, x86FeaturesRegBits(extraFeatures))
	return w
}

func x86FeaturesRegBits(features string) int {
	w := 128
	for _, raw := range strings.Split(features, ",") {
		switch strings.TrimSpace(raw) {
		case "+avx512f":
			w = max(w, 512)
		case "+avx", "+avx2", "+fma", "+vaes", "+avxvnni":
			w = max(w, 256)
		}
	}
	return w
}

func x86MaskRegBits(mask uint64) int {
	w := 128
	for _, p := range x86Predicates {
		if mask&p.bit != 0 && p.regBits > w {
			w = p.regBits
		}
	}
	return w
}

type wideAdapterKey struct {
	isIndirect bool
	targetSym  string
	features   string
	noUnwind   bool
	callConv   lir.CallConv
	sigKey     string
}

type wideAdapterCache struct {
	cgu      *lir.CGU
	adapters map[wideAdapterKey]string
	nextID   int
}

func newWideAdapterCache(cgu *lir.CGU) *wideAdapterCache {
	return &wideAdapterCache{
		cgu:      cgu,
		adapters: make(map[wideAdapterKey]string),
	}
}

func formatParamSpecsKey(retT lir.TypeID, params []lir.ParamSpec, results []lir.TypeID) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d[", retT)
	for i, r := range results {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, "%d", r)
	}
	sb.WriteString("](")
	for i, p := range params {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, "%d:%d:%x:%d:%d", p.TypeID, p.LogicalType, uint32(p.Attr), p.ByValSize, p.DerefBytes)
	}
	sb.WriteByte(')')
	return sb.String()
}

func (ac *wideAdapterCache) resolveCalleeSig(src *lir.Func, orig *lir.Value) lir.FuncSig {
	if cs, ok := src.CallSig(orig.ID); ok {
		return cs
	}
	if orig.Op == lir.OpCall {
		for _, f := range ac.cgu.Funcs {
			if f.Spec.Sym == orig.AuxSym {
				return f.Spec.Sig
			}
		}
	}
	start := 0
	if orig.Op == lir.OpCallIndirect {
		start = 1
	}
	params := make([]lir.ParamSpec, orig.NumArgs()-start)
	for i := start; i < orig.NumArgs(); i++ {
		params[i-start] = lir.ParamSpec{TypeID: orig.Arg(i).TypeID}
	}
	var results []lir.TypeID
	if orig.Type().Kind() != lir.PhysVoid {
		results = []lir.TypeID{orig.TypeID}
	}
	return lir.FuncSig{
		CallConv: lir.CallConv(orig.AuxInt),
		Params:   params,
		Results:  results,
	}
}

// adaptWideCall rewrites a narrow-caller wide-vector call (callW > callerRegBits)
// into a call to a deduplicated noinline transfer adapter tagged with the
// callee's fixed register-width features (+avx or +avx,+avx512f). Every wide
// vector argument or result crosses the narrow-to-wide boundary via an
// entry-block stack slot accessed with align 8 so both Linux SysV and Windows
// x64 share an identical, alignment-safe baseline ABI at the call site.
func (ac *wideAdapterCache) adaptWideCall(
	src *lir.Func,
	dst *lir.Func,
	b ssa.BlockID,
	orig *lir.Value,
	valMap []ssa.ValueID,
	callW int,
	isInvoke bool,
) rewriteResult {
	cgu := ac.cgu
	ptrT := findOrAddType(cgu, lir.PhysPtr, cgu.AddrSize, cgu.AddrSize)
	voidT := findOrAddType(cgu, lir.PhysVoid, 0, 1)

	isIndirect := orig.Op == lir.OpCallIndirect
	argStart := 0
	if isIndirect {
		argStart = 1
	}
	calleeSig := ac.resolveCalleeSig(src, orig)
	nCalleeArgs := orig.NumArgs() - argStart
	calleeParams := calleeSig.Params
	if len(calleeParams) != nCalleeArgs {
		calleeParams = make([]lir.ParamSpec, nCalleeArgs)
		for i := range nCalleeArgs {
			if i < len(calleeSig.Params) {
				calleeParams[i] = calleeSig.Params[i]
			} else {
				calleeParams[i] = lir.ParamSpec{TypeID: orig.Arg(argStart + i).TypeID}
			}
		}
		calleeSig.Params = calleeParams
	}

	wideRet := x86TypeWideBits(cgu, orig.TypeID) > 0
	features := x86WidthFeatureString(callW)
	noUnwind := orig.Flags&lir.FlagNoUnwind != 0

	// Build caller-side arguments and adapter signature.
	var adapterParams []lir.ParamSpec
	var callArgs []ssa.ValueID

	if isIndirect {
		adapterParams = append(adapterParams, lir.ParamSpec{TypeID: ptrT})
		callArgs = append(callArgs, valMap[orig.ArgID(0)])
	}

	retSlot := ssa.NoValue
	if wideRet {
		retSz := max(cgu.Type(orig.TypeID).Size(), 1)
		retSlot = dst.AddValue(dst.EntryBlock(), lir.OpStackAlloc, ptrT, retSz, "fmv.wret")
		dst.Value(retSlot).AddFlags(lir.EncodeAlignFlag(16))
		adapterParams = append(adapterParams, lir.ParamSpec{TypeID: ptrT})
		callArgs = append(callArgs, retSlot)
	}

	isWideArg := make([]bool, nCalleeArgs)
	for i := range nCalleeArgs {
		ps := calleeParams[i]
		argVal := valMap[orig.ArgID(argStart+i)]
		if !ps.IsByVal() && !ps.IsSRet() && x86TypeWideBits(cgu, ps.TypeID) > 0 {
			isWideArg[i] = true
			sz := max(cgu.Type(ps.TypeID).Size(), 1)
			slot := dst.AddValue(dst.EntryBlock(), lir.OpStackAlloc, ptrT, sz, "fmv.warg")
			dst.Value(slot).AddFlags(lir.EncodeAlignFlag(16))
			_ = dst.AddValue(b, lir.OpStore, voidT, 8, "", slot, argVal)
			adapterParams = append(adapterParams, lir.ParamSpec{TypeID: ptrT})
			callArgs = append(callArgs, slot)
		} else {
			adapterParams = append(adapterParams, ps)
			callArgs = append(callArgs, argVal)
		}
	}

	var adapterResults []lir.TypeID
	adapterRetT := voidT
	if !wideRet {
		adapterResults = calleeSig.Results
		adapterRetT = orig.TypeID
	}

	key := wideAdapterKey{
		isIndirect: isIndirect,
		targetSym:  orig.AuxSym,
		features:   features,
		noUnwind:   noUnwind,
		callConv:   calleeSig.CallConv,
		sigKey:     formatParamSpecsKey(orig.TypeID, calleeParams, calleeSig.Results),
	}
	adapterSym, ok := ac.adapters[key]
	if !ok {
		ac.nextID++
		tag := "ind"
		if !isIndirect {
			tag = sanitizeSym(orig.AuxSym)
			if len(tag) > 48 {
				tag = tag[len(tag)-48:]
			}
		}
		adapterSym = fmt.Sprintf("%s%swide_%s_%d", cgu.ID, symbolPrefix, tag, ac.nextID)
		ac.adapters[key] = adapterSym

		attr := lir.AttrNoInline
		if noUnwind {
			attr |= lir.AttrNoUnwind
		}
		adapter := cgu.AddFunc(lir.FuncSpec{
			Sym:      adapterSym,
			Linkage:  lir.LinkOnceODR,
			Vis:      lir.VisHidden,
			Attr:     attr,
			Platform: lir.PlatformAttr{TargetFeatures: features},
			Sig: lir.FuncSig{
				CallConv: lir.CCGo,
				Params:   adapterParams,
				Results:  adapterResults,
			},
		})
		ab := adapter.AddBlock()
		pIdx := 0
		var fnPtrParam ssa.ValueID
		if isIndirect {
			fnPtrParam = adapter.AddValue(ab, lir.OpParam, ptrT, int64(pIdx), "")
			pIdx++
		}
		var retSlotParam ssa.ValueID
		if wideRet {
			retSlotParam = adapter.AddValue(ab, lir.OpParam, ptrT, int64(pIdx), "")
			pIdx++
		}

		innerArgs := make([]ssa.ValueID, 0, nCalleeArgs+1)
		if isIndirect {
			innerArgs = append(innerArgs, fnPtrParam)
		}
		for i := range nCalleeArgs {
			pVal := adapter.AddValue(ab, lir.OpParam, adapterParams[pIdx].TypeID, int64(pIdx), "")
			pIdx++
			if isWideArg[i] {
				loaded := adapter.AddValue(ab, lir.OpLoad, calleeParams[i].TypeID, 8, "", pVal)
				innerArgs = append(innerArgs, loaded)
			} else {
				innerArgs = append(innerArgs, pVal)
			}
		}

		innerOp := lir.OpCall
		innerSym := orig.AuxSym
		if isIndirect {
			innerOp = lir.OpCallIndirect
			innerSym = ""
		}
		innerCall := adapter.AddValue(ab, innerOp, orig.TypeID, int64(calleeSig.CallConv), innerSym, innerArgs...)
		if noUnwind {
			adapter.Value(innerCall).AddFlags(lir.FlagNoUnwind)
		}
		adapter.SetCallSig(innerCall, calleeSig)

		if wideRet {
			_ = adapter.AddValue(ab, lir.OpStore, voidT, 8, "", retSlotParam, innerCall)
			adapter.SetBlock(ab, lir.BlockRet, nil, nil)
		} else {
			switch len(adapterResults) {
			case 0:
				adapter.SetBlock(ab, lir.BlockRet, nil, nil)
			case 1:
				adapter.SetBlock(ab, lir.BlockRet, []ssa.ValueID{innerCall}, nil)
			default:
				plan := cgu.PlanGoResultTuple(adapterResults)
				rets := make([]ssa.ValueID, len(adapterResults))
				for ri, rt := range adapterResults {
					idx := ri
					if ri < len(plan.PhysIdx) {
						idx = plan.PhysIdx[ri]
					}
					rets[ri] = adapter.AddValue(ab, lir.OpSelectN, rt, int64(idx), "", innerCall)
				}
				adapter.SetBlock(ab, lir.BlockRet, rets, nil)
			}
		}
	}

	adapterCallSig := lir.FuncSig{
		CallConv: lir.CCGo,
		Params:   adapterParams,
		Results:  adapterResults,
	}
	callID := dst.AddValue(b, lir.OpCall, adapterRetT, int64(lir.CCGo), adapterSym, callArgs...)
	if noUnwind {
		dst.Value(callID).AddFlags(lir.FlagNoUnwind)
	}
	if orig.Flags&lir.FlagCold != 0 {
		dst.Value(callID).AddFlags(lir.FlagCold)
	}
	dst.SetCallSig(callID, adapterCallSig)

	if !wideRet {
		return rewriteResult{valID: callID}
	}
	if isInvoke {
		return rewriteResult{invCallID: callID, retSlot: retSlot}
	}
	loaded := dst.AddValue(b, lir.OpLoad, orig.TypeID, 8, "", retSlot)
	return rewriteResult{valID: loaded}
}
