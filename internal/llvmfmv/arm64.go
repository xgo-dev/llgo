package llvmfmv

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

const (
	armFeatPMULL uint64 = 1 << iota
	armFeatSVE
)

const (
	arm64PMULLQuerySym   = "(simd/archsimd.ARM64Features).PMULL"
	arm64PMULLHelperSym  = "__llgo_simd_arm64_pmull64"
	arm64PMULLWidenLoSym = "(simd/archsimd.Uint64x2).carrylessMultiplyWidenLo"
	arm64PMULLIntrinsic  = "llvm.aarch64.neon.pmull64"
)

var arm64QuerySymToBit = map[string]uint64{
	arm64PMULLQuerySym: armFeatPMULL,
}

// ARM64QuerySym returns the canonical LIR symbol for an archsimd.ARM64 feature query.
func ARM64QuerySym(method string) string {
	if method == "PMULL" {
		return arm64PMULLQuerySym
	}
	return ""
}

// arm64BaselineFeatures returns the ARM64 SIMD/crypto features guaranteed
// unconditionally by spec (e.g. Apple Silicon darwin/arm64 always supports PMULL).
func arm64BaselineFeatures(spec *target.Spec) uint64 {
	if spec == nil {
		return 0
	}
	var bits uint64
	if strings.EqualFold(spec.GOOS, "darwin") {
		bits |= armFeatPMULL
	}
	for _, raw := range strings.Split(spec.Features, ",") {
		switch strings.TrimSpace(raw) {
		case "+aes", "+crypto":
			bits |= armFeatPMULL
		case "+sve", "+sve2":
			bits |= armFeatSVE
		}
	}
	return bits
}

func arm64FuncFeatures(fn *lir.Func, baseline uint64) uint64 {
	if fn == nil || fn.Spec.Platform.TargetFeatures == "" {
		return baseline
	}
	return baseline | arm64BaselineFeatures(&target.Spec{Features: fn.Spec.Platform.TargetFeatures})
}

func isARM64PMULLOp(v *lir.Value) bool {
	if v.Op == lir.OpCall && (v.AuxSym == arm64PMULLHelperSym || v.AuxSym == arm64PMULLWidenLoSym) {
		return true
	}
	return v.Op == lir.OpLLVMIntrinsic && v.AuxSym == arm64PMULLIntrinsic
}

func arm64NeedsTransform(cgu *lir.CGU, spec *target.Spec) bool {
	baseline := arm64BaselineFeatures(spec)
	for _, fn := range cgu.Funcs {
		if fn.NumBlocks() == 0 || isGeneratedFMVFunc(fn.Spec.Sym) {
			continue
		}
		fnFeats := arm64FuncFeatures(fn, baseline)
		for bi := range fn.NumBlocks() {
			bid := ssa.BlockID(bi)
			for vi := range fn.BlockNumValues(bid) {
				vid := fn.BlockValueID(bid, vi)
				op := fn.ValOp(vid)
				if op == lir.OpCall {
					sym := fn.ValAuxSym(vid)
					if arm64QuerySymToBit[sym] != 0 {
						return true
					}
					if baseline&armFeatPMULL != 0 && sym == arm64PMULLHelperSym {
						return true
					}
				} else if op == lir.OpLLVMIntrinsic && fnFeats&armFeatPMULL == 0 && fn.ValAuxSym(vid) == arm64PMULLIntrinsic {
					return true
				}
			}
		}
	}
	return false
}

func planARM64(cgu *lir.CGU, spec *target.Spec) (bool, error) {
	baseline := arm64BaselineFeatures(spec)
	nOrig := len(cgu.Funcs)
	changed := false

	for idx := range nOrig {
		fn := cgu.Funcs[idx]
		if fn.NumBlocks() == 0 || isGeneratedFMVFunc(fn.Spec.Sym) {
			continue
		}
		fnFeats := arm64FuncFeatures(fn, baseline)
		usedQueries := funcUsesQueries(fn, arm64QuerySymToBit)

		// Case 1: Baseline (or function attr) already guarantees PMULL (+aes).
		if fnFeats&armFeatPMULL != 0 {
			hasPMULLHelper := false
			for bi := range fn.NumBlocks() {
				bid := ssa.BlockID(bi)
				for vi := range fn.BlockNumValues(bid) {
					vid := fn.BlockValueID(bid, vi)
					if fn.ValOp(vid) == lir.OpCall && fn.ValAuxSym(vid) == arm64PMULLHelperSym {
						hasPMULLHelper = true
						break
					}
				}
			}
			if usedQueries&armFeatPMULL == 0 && !hasPMULLHelper {
				continue
			}
			foldMap := map[string]bool{arm64PMULLQuerySym: true}
			rewritten := cloneFuncFolded(cgu, fn, fn.Spec.Sym, "+aes", foldMap, rewriteARM64PMULLInline)
			rewritten.Spec.Linkage = fn.Spec.Linkage
			rewritten.Spec.Vis = fn.Spec.Vis
			rewritten.Spec.Attr = fn.Spec.Attr
			rewritten.Spec.Section = fn.Spec.Section
			cgu.ReplaceFunc(idx, rewritten)
			changed = true
			continue
		}

		// Case 2: PMULL is optional (e.g. linux/arm64, windows/arm64).
		if usedQueries&armFeatPMULL != 0 {
			guards := blockGuards(fn, arm64QuerySymToBit)
			guardedPMULL := false
			for bi := range fn.NumBlocks() {
				if guards[bi]&armFeatPMULL == 0 {
					continue
				}
				bid := ssa.BlockID(bi)
				var v lir.Value
				for vi := range fn.BlockNumValues(bid) {
					fn.FillValue(fn.BlockValueID(bid, vi), &v)
					if isARM64PMULLOp(&v) || isVectorWork(&v) {
						guardedPMULL = true
						break
					}
				}
				if guardedPMULL {
					break
				}
			}
			if guardedPMULL {
				baseSuf := symbolPrefix + "guard_base"
				fastSuf := symbolPrefix + "guard_pmull"
				if err := checkSymbolCollisions(cgu, fn.Spec.Sym, []string{baseSuf, fastSuf}); err != nil {
					return false, err
				}
				baseClone := cloneFuncFolded(cgu, fn, fn.Spec.Sym+baseSuf, "", map[string]bool{arm64PMULLQuerySym: false}, nil)
				fastClone := cloneFuncFolded(cgu, fn, fn.Spec.Sym+fastSuf, "+aes", map[string]bool{arm64PMULLQuerySym: true}, rewriteARM64PMULLInline)
				cgu.Funcs = append(cgu.Funcs, baseClone, fastClone)
				disp := buildDispatcher(cgu, spec, fn, baseClone.Spec.Sym, []dispatchChoice{
					{querySyms: []string{arm64PMULLQuerySym}, targetSym: fastClone.Spec.Sym},
				})
				cgu.ReplaceFunc(idx, disp)
				stripDispatcherDebug(cgu, fn.Spec.Sym)
				changed = true
				continue
			}
		}

		// Case 3: Unguarded raw llvm.aarch64.neon.pmull64 in a baseline function -> outline into +aes leaf.
		if outlineARM64PMULL(cgu, fn, idx) {
			changed = true
		}
	}
	return changed, nil
}

// rewriteARM64PMULLInline lowers calls to __llgo_simd_arm64_pmull64 directly
// into llvm.aarch64.neon.pmull64 inside an authorized +aes body.
func rewriteARM64PMULLInline(cgu *lir.CGU, dst *lir.Func, b ssa.BlockID, orig *lir.Value, valMap []ssa.ValueID, _ bool) (rewriteResult, bool) {
	if orig.Op != lir.OpCall || orig.AuxSym != arm64PMULLHelperSym || orig.NumArgs() != 2 {
		return rewriteResult{}, false
	}
	x := valMap[orig.ArgID(0)]
	y := valMap[orig.ArgID(1)]
	vecT := orig.TypeID
	i8T := findOrAddType(cgu, lir.PhysI8, 1, 1)
	i32T := findOrAddType(cgu, lir.PhysI32, 4, 4)
	i64T := findOrAddType(cgu, lir.PhysI64, 8, 8)
	v16i8 := findOrAddVecType(cgu, i8T, 16)
	c0 := dst.AddValue(b, lir.OpConstInt, i32T, 0, "")
	lx := dst.AddValue(b, lir.OpSIMD, i64T, int64(lir.SIMDExtract), "", x, c0)
	ly := dst.AddValue(b, lir.OpSIMD, i64T, int64(lir.SIMDExtract), "", y, c0)
	prod := dst.AddValue(b, lir.OpLLVMIntrinsic, v16i8, 0, arm64PMULLIntrinsic, lx, ly)
	res := dst.AddValue(b, lir.OpBitCast, vecT, 0, "", prod)
	return rewriteResult{valID: res}, true
}

func outlineARM64PMULL(cgu *lir.CGU, fn *lir.Func, fnIdx int) bool {
	hasRaw := false
	for bi := range fn.NumBlocks() {
		bid := ssa.BlockID(bi)
		for vi := range fn.BlockNumValues(bid) {
			vid := fn.BlockValueID(bid, vi)
			if fn.ValOp(vid) == lir.OpLLVMIntrinsic && fn.ValAuxSym(vid) == arm64PMULLIntrinsic {
				hasRaw = true
				break
			}
		}
		if hasRaw {
			break
		}
	}
	if !hasRaw {
		return false
	}
	leaves := newOutlineCache(cgu)
	rewritten := cloneFuncFolded(cgu, fn, fn.Spec.Sym, "", nil, func(c *lir.CGU, dst *lir.Func, b ssa.BlockID, orig *lir.Value, valMap []ssa.ValueID, _ bool) (rewriteResult, bool) {
		if orig.Op != lir.OpLLVMIntrinsic || orig.AuxSym != arm64PMULLIntrinsic {
			return rewriteResult{}, false
		}
		return rewriteResult{valID: leaves.outlineIntrinsic(dst, b, orig, valMap, "+aes")}, true
	})
	rewritten.Spec.Linkage = fn.Spec.Linkage
	rewritten.Spec.Vis = fn.Spec.Vis
	rewritten.Spec.Attr = fn.Spec.Attr
	rewritten.Spec.Section = fn.Spec.Section
	cgu.ReplaceFunc(fnIdx, rewritten)
	return true
}
