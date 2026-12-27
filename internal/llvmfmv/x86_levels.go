package llvmfmv

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// x86 CPU feature predicate bits corresponding to Go 1.26+ simd/archsimd.X86.*.
const (
	featAVX uint64 = 1 << iota
	featAVX2
	featAVXAES
	featVAES
	featAVX512VAES
	featAVX512GFNI
	featSHA
	featAVX512
	featFMA
	featAVX512BITALG
	featAVX512VBMI
	featAVX512VBMI2
	featAVX512VNNI
	featAVX512VPCLMULQDQ
	featAVX512VPOPCNTDQ
	featAVXVNNI
)

type x86Predicate struct {
	method   string
	sym      string
	bit      uint64
	implies  uint64
	regBits  int
	features string
}

const avx512CoreFeatures = "+avx,+avx2,+avx512f,+avx512cd,+avx512bw,+avx512dq,+avx512vl"

var x86Predicates = []x86Predicate{
	{method: "AVX", sym: "(simd/archsimd.X86Features).AVX", bit: featAVX, regBits: 256, features: "+avx"},
	{method: "AVX2", sym: "(simd/archsimd.X86Features).AVX2", bit: featAVX2, implies: featAVX, regBits: 256, features: "+avx,+avx2"},
	{method: "FMA", sym: "(simd/archsimd.X86Features).FMA", bit: featFMA, implies: featAVX, regBits: 256, features: "+avx,+fma"},
	{method: "AVXAES", sym: "(simd/archsimd.X86Features).AVXAES", bit: featAVXAES, implies: featAVX, regBits: 256, features: "+avx,+aes"},
	{method: "VAES", sym: "(simd/archsimd.X86Features).VAES", bit: featVAES, implies: featAVX, regBits: 256, features: "+avx,+vaes"},
	{method: "SHA", sym: "(simd/archsimd.X86Features).SHA", bit: featSHA, regBits: 128, features: "+sha"},
	{method: "AVXVNNI", sym: "(simd/archsimd.X86Features).AVXVNNI", bit: featAVXVNNI, implies: featAVX | featAVX2, regBits: 256, features: "+avx,+avx2,+avxvnni"},
	{method: "AVX512", sym: "(simd/archsimd.X86Features).AVX512", bit: featAVX512, implies: featAVX | featAVX2, regBits: 512, features: avx512CoreFeatures},
	{method: "AVX512VAES", sym: "(simd/archsimd.X86Features).AVX512VAES", bit: featAVX512VAES, implies: featAVX | featAVX2 | featAVX512, regBits: 512, features: avx512CoreFeatures + ",+vaes"},
	{method: "AVX512GFNI", sym: "(simd/archsimd.X86Features).AVX512GFNI", bit: featAVX512GFNI, implies: featAVX | featAVX2 | featAVX512, regBits: 512, features: avx512CoreFeatures + ",+gfni"},
	{method: "AVX512BITALG", sym: "(simd/archsimd.X86Features).AVX512BITALG", bit: featAVX512BITALG, implies: featAVX | featAVX2 | featAVX512, regBits: 512, features: avx512CoreFeatures + ",+avx512bitalg"},
	{method: "AVX512VBMI", sym: "(simd/archsimd.X86Features).AVX512VBMI", bit: featAVX512VBMI, implies: featAVX | featAVX2 | featAVX512, regBits: 512, features: avx512CoreFeatures + ",+avx512vbmi"},
	{method: "AVX512VBMI2", sym: "(simd/archsimd.X86Features).AVX512VBMI2", bit: featAVX512VBMI2, implies: featAVX | featAVX2 | featAVX512, regBits: 512, features: avx512CoreFeatures + ",+avx512vbmi2"},
	{method: "AVX512VNNI", sym: "(simd/archsimd.X86Features).AVX512VNNI", bit: featAVX512VNNI, implies: featAVX | featAVX2 | featAVX512, regBits: 512, features: avx512CoreFeatures + ",+avx512vnni"},
	{method: "AVX512VPCLMULQDQ", sym: "(simd/archsimd.X86Features).AVX512VPCLMULQDQ", bit: featAVX512VPCLMULQDQ, implies: featAVX, regBits: 512, features: "+avx,+avx512f,+pclmul,+vpclmulqdq"},
	{method: "AVX512VPOPCNTDQ", sym: "(simd/archsimd.X86Features).AVX512VPOPCNTDQ", bit: featAVX512VPOPCNTDQ, implies: featAVX | featAVX2 | featAVX512, regBits: 512, features: avx512CoreFeatures + ",+avx512vpopcntdq"},
}

var x86QuerySymToBit = func() map[string]uint64 {
	m := make(map[string]uint64, len(x86Predicates))
	for _, p := range x86Predicates {
		m[p.sym] = p.bit
	}
	return m
}()

var x86BitToPred = func() map[uint64]x86Predicate {
	m := make(map[uint64]x86Predicate, len(x86Predicates))
	for _, p := range x86Predicates {
		m[p.bit] = p
	}
	return m
}()

// X86QuerySym returns the canonical LIR symbol for an archsimd.X86 predicate method.
func X86QuerySym(method string) string {
	for _, p := range x86Predicates {
		if p.method == method {
			return p.sym
		}
	}
	return ""
}

// x86BaselineFeatures derives the set of x86 features guaranteed unconditionally
// by spec's CPU microarchitecture level (x86-64-v3/v4) and explicit Features list.
func x86BaselineFeatures(spec *target.Spec) uint64 {
	if spec == nil {
		return 0
	}
	var bits uint64
	cpu := strings.ToLower(strings.TrimSpace(spec.CPU))
	switch cpu {
	case "x86-64-v3", "haswell", "broadwell", "skylake", "znver1", "znver2", "znver3":
		bits |= featAVX | featAVX2 | featFMA
	case "x86-64-v4", "skylake-avx512", "cascadelake", "icelake-client", "icelake-server", "sapphirerapids", "znver4", "znver5":
		bits |= featAVX | featAVX2 | featFMA | featAVX512
	}
	var hasF, hasCD, hasBW, hasDQ, hasVL bool
	for _, raw := range strings.Split(spec.Features, ",") {
		tok := strings.TrimSpace(raw)
		switch tok {
		case "+avx":
			bits |= featAVX
		case "+avx2":
			bits |= featAVX | featAVX2
		case "+fma":
			bits |= featFMA
		case "+aes":
			if bits&featAVX != 0 {
				bits |= featAVXAES
			}
		case "+vaes":
			bits |= featVAES
		case "+sha":
			bits |= featSHA
		case "+avxvnni":
			bits |= featAVXVNNI
		case "+avx512f":
			hasF = true
		case "+avx512cd":
			hasCD = true
		case "+avx512bw":
			hasBW = true
		case "+avx512dq":
			hasDQ = true
		case "+avx512vl":
			hasVL = true
		case "+avx512bitalg":
			bits |= featAVX512BITALG
		case "+avx512vbmi":
			bits |= featAVX512VBMI
		case "+avx512vbmi2":
			bits |= featAVX512VBMI2
		case "+avx512vnni":
			bits |= featAVX512VNNI
		case "+vpclmulqdq":
			bits |= featAVX512VPCLMULQDQ
		case "+avx512vpopcntdq":
			bits |= featAVX512VPOPCNTDQ
		case "+gfni":
			bits |= featAVX512GFNI
		}
	}
	if hasF && hasCD && hasBW && hasDQ && hasVL {
		bits |= featAVX | featAVX2 | featAVX512
	}
	return bits
}

func x86FuncFeatures(fn *lir.Func, baseline uint64) uint64 {
	if fn == nil || fn.Spec.Platform.TargetFeatures == "" {
		return baseline
	}
	return baseline | x86BaselineFeatures(&target.Spec{Features: fn.Spec.Platform.TargetFeatures})
}

// x86MidwayFloorFeatures returns the LLVM target-features floor guaranteed by
// a portable SIMD Midway specialization symbol on amd64:
//   - __llgo_simd128 -> +avx
//   - __llgo_simd256 -> +avx,+avx2
//   - __llgo_simd512 -> +avx,+avx2,+avx512f,+avx512cd,+avx512bw,+avx512dq,+avx512vl
func x86MidwayFloorFeatures(sym string) string {
	_, rest, ok := strings.Cut(sym, "__llgo_simd")
	if !ok {
		return ""
	}
	isEnd := func(i int) bool {
		return i >= len(rest) || rest[i] == ')' || rest[i] == '[' || rest[i] == '.' || rest[i] == '$'
	}
	switch {
	case strings.HasPrefix(rest, "128") && isEnd(3):
		return "+avx"
	case strings.HasPrefix(rest, "256") && isEnd(3):
		return "+avx,+avx2"
	case strings.HasPrefix(rest, "512") && isEnd(3):
		return avx512CoreFeatures
	}
	return ""
}

// x86VersionMasks computes ascending FMV clone feature levels for required bits.
// Single guarded feature families get one dedicated clone; mixed families use
// the canonical escalating x86 levels (AVX -> AVX2 -> AVX2+FMA -> AVX2+FMA+AVX512)
// plus dedicated levels for any guarded AVX-512/crypto extensions.
func x86VersionMasks(required uint64) []uint64 {
	if required == 0 {
		return nil
	}
	if required&(required-1) == 0 {
		return []uint64{required}
	}
	var masks []uint64
	var last uint64
	for _, level := range []uint64{
		featAVX,
		featAVX | featAVX2,
		featAVX | featAVX2 | featFMA,
		featAVX | featAVX2 | featFMA | featAVX512,
	} {
		bits := required & level
		if bits != 0 && bits != last {
			masks = append(masks, bits)
			last = bits
		}
	}
	extra := required &^ (featAVX | featAVX2 | featFMA | featAVX512)
	for _, p := range x86Predicates {
		if extra&p.bit == 0 {
			continue
		}
		m := p.bit
		if last != 0 {
			m |= last
		}
		masks = append(masks, m)
	}
	if len(masks) == 0 {
		masks = append(masks, required)
	}
	return masks
}

// x86ExpandImplied returns mask unioned with all predicate bits guaranteed
// true by Go's simd/archsimd CPU feature contract.
func x86ExpandImplied(mask uint64) uint64 {
	out := mask
	for _, p := range x86Predicates {
		if out&p.bit != 0 {
			out |= p.implies
		}
	}
	return out
}

// x86MinimalQueryBits strips bits from mask that are already implied by another
// stronger predicate present in mask, minimizing runtime guard checks.
func x86MinimalQueryBits(mask uint64) uint64 {
	var implied uint64
	for _, p := range x86Predicates {
		if mask&p.bit != 0 {
			implied |= p.implies
		}
	}
	min := mask &^ implied
	if min == 0 {
		return mask
	}
	return min
}

// x86CloseRuledOut expands a bitmask of known-false predicates to also mark
// any stronger predicate that implies a ruled-out predicate as false.
func x86CloseRuledOut(ruledOut uint64) uint64 {
	out := ruledOut
	for _, p := range x86Predicates {
		if p.implies&out != 0 {
			out |= p.bit
		}
	}
	return out
}

// formatX86Features formats mask into a deterministic, deduplicated LLVM
// target-features attribute string.
func formatX86Features(mask uint64) string {
	var out string
	for _, p := range x86Predicates {
		if mask&p.bit != 0 {
			out = mergeFeatureStrings(out, p.features)
		}
	}
	return out
}

func x86Suffix(mask uint64) string {
	var names []string
	for _, p := range x86Predicates {
		if mask&p.bit != 0 {
			names = append(names, strings.ToLower(p.method))
		}
	}
	return symbolPrefix + "guard_" + strings.Join(names, "_")
}

func x86PredicateQuerySyms(mask uint64) []string {
	var syms []string
	for _, p := range x86Predicates {
		if mask&p.bit != 0 {
			syms = append(syms, p.sym)
		}
	}
	return syms
}

// x86OpRequirement returns the x86 feature bits that accelerate or are required
// by instruction v inside fn.
func x86OpRequirement(v *lir.Value) uint64 {
	var req uint64
	switch v.Op {
	case lir.OpSIMD:
		switch lir.SIMDOp(v.AuxInt) {
		case lir.SIMDClmul:
			req |= featAVX512VPCLMULQDQ
		case lir.SIMDCompress:
			t := v.Type()
			if t.Kind() == lir.PhysVec && t.Elem().Size() <= 2 {
				req |= featAVX512VBMI2
			} else {
				req |= featAVX512
			}
		case lir.SIMDMaskedExpandLoad:
			t := v.Type()
			if t.Kind() == lir.PhysVec && t.Elem().Size() <= 2 {
				req |= featAVX512VBMI2
			} else {
				req |= featAVX512
			}
		}
	case lir.OpHWIntrinsic:
		switch lir.HWIntrinsic(v.AuxInt) {
		case lir.HWFMA:
			if v.Type().Kind() == lir.PhysVec {
				req |= featFMA
			}
		case lir.HWCtpop:
			t := v.Type()
			if t.Kind() == lir.PhysVec {
				if t.Elem().Size() <= 2 {
					req |= featAVX512BITALG
				} else {
					req |= featAVX512VPOPCNTDQ
				}
			}
		case lir.HWFshl, lir.HWFshr:
			if v.Type().Kind() == lir.PhysVec {
				if v.Type().Elem().Size() <= 2 {
					req |= featAVX512VBMI2
				} else {
					req |= featAVX512
				}
			}
		}
	case lir.OpLLVMIntrinsic:
		req |= x86IntrinsicSymRequirement(v.AuxSym)
	}

	// Inspect vector widths of result and operands for AVX/AVX2/AVX-512 work.
	checkVec := func(t lir.PhysType) {
		if t.Kind() != lir.PhysVec {
			return
		}
		bits := t.Size() * 8
		isFloat := t.Elem().Kind() == lir.PhysF32 || t.Elem().Kind() == lir.PhysF64
		switch {
		case bits >= 512:
			req |= featAVX512
		case bits >= 256:
			if isFloat {
				req |= featAVX
			} else {
				req |= featAVX2
			}
		}
	}
	checkVec(v.Type())
	for i := range v.NumArgs() {
		checkVec(v.Arg(i).Type())
	}
	return req
}

func x86IntrinsicSymRequirement(sym string) uint64 {
	switch {
	case strings.HasPrefix(sym, "llvm.x86.avx512.vbmi2.") || strings.Contains(sym, "vbmi2"):
		return featAVX512VBMI2
	case strings.HasPrefix(sym, "llvm.x86.avx512.permvar.qi") || strings.HasPrefix(sym, "llvm.x86.avx512.vpermi2var.qi"):
		return featAVX512VBMI
	case strings.HasPrefix(sym, "llvm.x86.avx512."):
		return featAVX512
	case strings.HasPrefix(sym, "llvm.x86.pclmulqdq.512") || strings.HasPrefix(sym, "llvm.x86.pclmulqdq.256"):
		return featAVX512VPCLMULQDQ
	case strings.HasPrefix(sym, "llvm.x86.avx2."):
		return featAVX2
	case strings.HasPrefix(sym, "llvm.x86.avx."):
		return featAVX
	case strings.HasPrefix(sym, "llvm.x86.aesni.") && strings.HasSuffix(sym, ".512"):
		return featAVX512VAES
	case strings.HasPrefix(sym, "llvm.x86.aesni.") && strings.HasSuffix(sym, ".256"):
		return featVAES
	case strings.HasPrefix(sym, "llvm.x86.aesni."):
		return featAVXAES
	case strings.HasPrefix(sym, "llvm.x86.sha"):
		return featSHA
	case strings.HasPrefix(sym, "llvm.x86.vgf2p8"):
		return featAVX512GFNI
	case strings.HasPrefix(sym, "llvm.fma.v"):
		return featFMA
	}
	return 0
}
