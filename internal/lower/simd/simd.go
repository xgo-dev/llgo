package simd

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// parseArchSIMDSym extracts (recvName, methodName, ok) from canonical GoIR
// symbols belonging to package "simd/archsimd", including go:linkname method
// spellings ("simd/archsimd.Type.Method").
//   - "(simd/archsimd.Int32x4).Add" -> ("Int32x4", "Add", true)
//   - "simd/archsimd.Int32x4.Add" -> ("Int32x4", "Add", true)
//   - "simd/archsimd.LoadInt32x4Array" -> ("", "LoadInt32x4Array", true)
func parseArchSIMDSym(sym string) (recv, name string, ok bool) {
	if rest, found := strings.CutPrefix(sym, "(simd/archsimd."); found {
		idx := strings.Index(rest, ").")
		if idx <= 0 || idx+2 >= len(rest) {
			return "", "", false
		}
		return rest[:idx], rest[idx+2:], true
	}
	if rest, found := strings.CutPrefix(sym, "simd/archsimd."); found && rest != "" {
		if recvName, methodName, hasDot := strings.Cut(rest, "."); hasDot {
			if recvName == "" || methodName == "" || strings.Contains(methodName, ".") {
				return "", "", false
			}
			return recvName, methodName, true
		}
		return "", rest, true
	}
	return "", "", false
}

// IsArchSIMDSym reports whether sym names a function or method in simd/archsimd.
func IsArchSIMDSym(sym string) bool {
	_, _, ok := parseArchSIMDSym(sym)
	return ok
}

// callSpec describes a simd/archsimd operation call lowered either inline at a
// call site (TryLowerCall) or inside a synthesized method body (SynthesizeDeclBody).
type callSpec struct {
	recv     string
	name     string
	argTypes []goir.Type
	argVals  []ssa.ValueID
	resTypes []goir.Type
}

// TryLowerCall intercepts a direct OpCall to a simd/archsimd hardware intrinsic
// and emits physical LIR vector instructions directly into e.LIRFn.
func (e *Emitter) TryLowerCall(v goir.Value, sym string) bool {
	if e.GoFnSym == sym {
		return false
	}
	recv, name, ok := parseArchSIMDSym(sym)
	if !ok {
		return false
	}
	// Never intercept runtime CPU feature queries; they remain calls for FMV.
	if recv == "X86Features" || recv == "ARM64Features" {
		return false
	}
	nArgs := v.NumArgs()
	argTypes := make([]goir.Type, nArgs)
	argVals := make([]ssa.ValueID, nArgs)
	for i := range nArgs {
		argTypes[i] = v.Arg(i).Type()
		argVals[i] = e.GetVal(v.ArgID(i))
	}
	resTypes := e.DataResultTypes(v)
	cs := callSpec{
		recv:     recv,
		name:     name,
		argTypes: argTypes,
		argVals:  argVals,
		resTypes: resTypes,
	}
	if recv == "" && strings.HasPrefix(name, "Load") && strings.HasSuffix(name, "Part") {
		if vals, ok := e.lowerLoadPart(cs); ok {
			e.BindTuple(v, vals)
			return true
		}
		return false
	}
	res, handled := e.lowerOp(cs)
	if !handled {
		return false
	}
	if len(resTypes) == 1 && res != ssa.NoValue {
		e.Bind(v, res)
	}
	return true
}

// SynthesizeDeclBody emits the LIR body for a bodyless declaration inside
// package simd/archsimd so indirect calls, method values, and -O0 calls link
// cleanly with zero undefined symbols.
func (e *Emitter) SynthesizeDeclBody(goFn goir.Func) bool {
	recv, name, ok := parseArchSIMDSym(goFn.Sym())
	if !ok {
		return false
	}
	sig := goFn.Sig()
	b0 := e.LIRFn.AddBlock()
	e.CurBlk = b0

	nParams := sig.NumParams()
	argTypes := make([]goir.Type, nParams)
	argVals := make([]ssa.ValueID, nParams)
	for i := range nParams {
		argTypes[i] = sig.Param(i)
		pt := e.LIRFn.Spec.Sig.Params[i].TypeID
		argVals[i] = e.LIRFn.AddValue(b0, lir.OpParam, pt, int64(i), "")
	}
	nRes := sig.NumResults()
	resTypes := make([]goir.Type, nRes)
	for i := range nRes {
		resTypes[i] = sig.Result(i)
	}
	cs := callSpec{
		recv:     recv,
		name:     name,
		argTypes: argTypes,
		argVals:  argVals,
		resTypes: resTypes,
	}
	res, handled := e.lowerOp(cs)
	if !handled {
		// Unimplemented exotic declaration: emit a deterministic trap stub so
		// linking never fails on unused bodyless archsimd prototypes.
		_ = e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, e.VoidT, int64(lir.HWTrap), "")
		e.LIRFn.SetBlock(e.CurBlk, lir.BlockUnreachable, nil, nil)
		return true
	}
	if nRes == 0 {
		e.LIRFn.SetBlock(e.CurBlk, lir.BlockRet, nil, nil)
	} else {
		e.LIRFn.SetBlock(e.CurBlk, lir.BlockRet, []ssa.ValueID{res}, nil)
	}
	return true
}

func (e *Emitter) lowerOp(cs callSpec) (ssa.ValueID, bool) {
	// 1. Package-level functions (empty receiver).
	if cs.recv == "" {
		switch {
		case strings.HasPrefix(cs.name, "Load") && strings.HasSuffix(cs.name, "Array"):
			return e.lowerLoadArray(cs)
		case strings.HasPrefix(cs.name, "Broadcast"):
			return e.lowerBroadcastScalar(cs)
		case strings.HasPrefix(cs.name, "Mask") && strings.HasSuffix(cs.name, "FromBits"):
			return e.lowerMaskFromBits(cs)
		case cs.name == "ClearAVXUpperBits":
			return e.lowerClearAVXUpperBits()
		}
		return ssa.NoValue, false
	}

	// 2. Mask receiver methods (fall through to #3 for bitwise And/Or/Xor/Not).
	if strings.HasPrefix(cs.recv, "Mask") {
		switch {
		case cs.name == "ToBits":
			return e.lowerMaskToBits(cs)
		case strings.HasPrefix(cs.name, "ToInt"):
			return e.lowerBitcastIdentity(cs)
		}
	}

	// 3. Vector receiver methods.
	if len(cs.argTypes) == 0 {
		return ssa.NoValue, false
	}
	if _, ok := shapeOf(cs.argTypes[0]); !ok {
		return ssa.NoValue, false
	}

	// Memory, lane access, and broadcast.
	if res, ok := e.tryLowerMemoryOp(cs); ok {
		return res, true
	}
	// Comparisons and mask conversion.
	if res, ok := e.tryLowerCmpMaskOp(cs); ok {
		return res, true
	}
	// Arithmetic, bitwise, min/max, FMA, shifts, reductions, products.
	if res, ok := e.tryLowerArithOp(cs); ok {
		return res, true
	}
	// Conversions, extends, narrows, bitcasts, shuffles, interleaves, permutes.
	if res, ok := e.tryLowerConvertShuffleOp(cs); ok {
		return res, true
	}
	// Crypto and x86/arm64 special intrinsics.
	if res, ok := e.tryLowerCryptoSpecialOp(cs); ok {
		return res, true
	}
	return ssa.NoValue, false
}

func (e *Emitter) lowerBitcastIdentity(cs callSpec) (ssa.ValueID, bool) {
	if len(cs.argVals) != 1 || len(cs.resTypes) != 1 {
		return ssa.NoValue, false
	}
	dstT, err := e.LowerSSAType(cs.resTypes[0].ID())
	if err != nil {
		return ssa.NoValue, false
	}
	return e.bitcast(cs.argVals[0], dstT), true
}
