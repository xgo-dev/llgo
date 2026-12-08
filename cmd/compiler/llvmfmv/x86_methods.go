package llvmfmv

import (
	"fmt"

	"github.com/xgo-dev/llvm"
)

// X86PermuteAttribute marks a full-vector table lookup. Other shuffles have
// different grouping, zeroing or index semantics.
const X86PermuteAttribute = "llgo.x86.permute"

type x86GuardedMethod struct {
	input          llvm.Type // when the source vector type differs from the result
	maskedConvert  bool
	alternatingFMA string
	feature        uint64
	vector         llvm.Type
	indices        llvm.Type // last parameter of a permutation
	intrinsic      string
	selector       uint64 // carryless multiply immediate
}

func (a *wideABI) recordGuardedMethod(fn llvm.Value) {
	ft := fn.GlobalValueType()
	ret := ft.ReturnType()
	if ret.TypeKind() != llvm.VectorTypeKind || ft.IsFunctionVarArg() {
		return
	}
	var op x86GuardedMethod
	lanes := stringAttribute(fn, X86VPCLMUL512Attribute)
	packed := stringAttribute(fn, X86PackedAttribute)
	switch {
	case packed != "":
		switch ft.ParamTypesCount() {
		case 1:
			op = x86FloatUnaryInstruction(ret, packed)
		case 2:
			op = a.packedInstruction(ret, packed)
		case 3:
			op = a.packedFMA(ret, packed)
		}
		if op.intrinsic == "" {
			return
		}
	case lanes == "00" || lanes == "01" || lanes == "10" || lanes == "11":
		if ret.ElementType() != ret.Context().Int64Type() || ft.ParamTypesCount() != 2 || pclmulIntrinsic[ret.VectorSize()] == "" {
			return
		}
		op.feature = predicateBits[vpclmul512Query]
		op.selector = uint64(lanes[0]-'0') | uint64(lanes[1]-'0')<<4
	default:
		method := stringAttribute(fn, X86PermuteAttribute)
		if method != "Permute" && method != "ConcatPermute" {
			return
		}
		concat := method == "ConcatPermute"
		wantArgs := 2
		if concat {
			wantArgs++
		}
		if ft.ParamTypesCount() != wantArgs {
			return
		}
		bits := int(a.data.TypeSizeInBits(ret.ElementType()))
		op.feature, op.intrinsic = permuteInstruction(ret, bits, concat)
		if op.intrinsic == "" {
			return
		}
		op.indices = llvm.VectorType(ret.Context().IntType(bits), ret.VectorSize())
	}
	op.vector = ret
	for i, t := range ft.ParamTypes() {
		want := op.argType(i, ft.ParamTypesCount())
		if !a.abi.matchesVectorArg(t, want, a.data) {
			return
		}
	}
	if a.guardedMethods == nil {
		a.guardedMethods = make(map[llvm.Value]x86GuardedMethod)
	}
	a.guardedMethods[fn] = op
}

func (op x86GuardedMethod) argType(i, count int) llvm.Type {
	if i == count-1 && !op.indices.IsNil() {
		return op.indices
	}
	if !op.input.IsNil() {
		return op.input
	}
	return op.vector
}

func (op x86GuardedMethod) argument(b llvm.Builder, v llvm.Value, index, count int) llvm.Value {
	if v.Type().TypeKind() == llvm.PointerTypeKind {
		loaded := b.CreateLoad(op.argType(index, count), v, "")
		loaded.SetAlignment(1)
		return loaded
	}
	return v
}

// Use the intrinsic with the original element type so that float permutations
// are bit-preserving even for NaNs. Only the index shape is always integral.
func permuteInstruction(t llvm.Type, bits int, concat bool) (uint64, string) {
	width := t.VectorSize() * bits
	if width != 128 && width != 256 && width != 512 {
		return 0, ""
	}
	feature := predicateBits["x86.avx512"]
	one, two := "", ""
	switch t.ElementType().TypeKind() {
	case llvm.FloatTypeKind:
		one, two = "sf", "ps"
	case llvm.DoubleTypeKind:
		one, two = "df", "pd"
	case llvm.IntegerTypeKind:
		switch bits {
		case 8:
			one, two, feature = "qi", "qi", predicateBits["x86.avx512vbmi"]
		case 16:
			one, two = "hi", "hi"
		case 32:
			one, two = "si", "d"
		case 64:
			one, two = "di", "q"
		default:
			return 0, ""
		}
	default:
		return 0, ""
	}
	if concat {
		return feature, fmt.Sprintf("llvm.x86.avx512.vpermi2var.%s.%d", two, width)
	}
	if bits >= 32 && width == 128 {
		return 0, ""
	}
	if bits == 32 && width == 256 {
		if one == "sf" {
			return featureAVX2, "llvm.x86.avx2.permps"
		}
		return featureAVX2, "llvm.x86.avx2.permd"
	}
	return feature, fmt.Sprintf("llvm.x86.avx512.permvar.%s.%d", one, width)
}

func (op x86GuardedMethod) emit(b llvm.Builder, args []llvm.Value, hasVL bool) llvm.Value {
	if op.intrinsic == "" {
		return emitVPCLMUL(b, args[0], args[1], op.selector)
	}
	if !hasVL && op.feature == predicateBits["x86.avx512vbmi"] && op.vector.VectorSize() < 64 {
		return emitZMMBytePermute(b, args)
	}
	if op.intrinsic == "llvm.x86.avx512.mask.expand" {
		zero := llvm.ConstNull(op.vector)
		active := b.CreateICmp(llvm.IntNE, args[1], zero, "")
		args = []llvm.Value{args[0], zero, active}
	}
	if op.maskedConvert {
		return op.emitMaskedConvert(b, args[0])
	}
	if op.alternatingFMA != "" {
		return AlternatingFloat(b, args, op.alternatingFMA == "MulAddOddSubEven")
	}
	if len(args) == 3 && !op.indices.IsNil() {
		args = []llvm.Value{args[0], args[2], args[1]} // table, indices, second table
	}
	return b.CreateIntrinsic(op.vector, llvm.LookupIntrinsicID(op.intrinsic), args, "")
}

// The Go VBMI query guarantees ZMM byte permutations. Short EVEX encodings
// additionally need AVX512VL. Replicate short tables in ZMM so the hardware
// also implements the source operation's index masking without requiring VL.
func emitZMMBytePermute(b llvm.Builder, args []llvm.Value) llvm.Value {
	x, indices := args[0], args[len(args)-1]
	t := x.Type()
	tableLanes := t.VectorSize()
	y := llvm.Undef(t)
	if len(args) == 3 {
		tableLanes *= 2
		y = args[1]
	}
	repeat := make([]llvm.Value, 64)
	for i := range repeat {
		repeat[i] = llvm.ConstInt(t.Context().Int32Type(), uint64(i%tableLanes), false)
	}
	x = b.CreateShuffleVector(x, y, llvm.ConstVector(repeat, false), "")
	offset := llvm.ConstInt(t.Context().Int64Type(), 0, false)
	indices = b.CreateIntrinsic(x.Type(), llvm.LookupIntrinsicID("llvm.vector.insert"), []llvm.Value{llvm.Undef(x.Type()), indices, offset}, "")
	result := b.CreateIntrinsic(x.Type(), llvm.LookupIntrinsicID("llvm.x86.avx512.permvar.qi.512"), []llvm.Value{x, indices}, "")
	return b.CreateIntrinsic(t, llvm.LookupIntrinsicID("llvm.vector.extract"), []llvm.Value{result, offset}, "")
}
