package cabi

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
)

// PassKind describes how one logical C ABI parameter maps to LLVM IR.
type PassKind uint8

const (
	PassIgnore   PassKind = iota // Zero-sized aggregate omitted from LLVM signature
	PassDirect                   // Single scalar/pointer/vector passed directly
	PassCoerce                   // Coerced into 1 or 2 LLVM register chunks
	PassIndirect                 // Caller copies to temp stack slot and passes plain ptr
	PassByVal                    // Passed on stack via ptr byval([N x i8])
)

// RetKind describes how a C ABI return value maps to LLVM IR.
type RetKind uint8

const (
	RetVoid   RetKind = iota // No return value (void or zero-sized)
	RetDirect                // Single scalar/pointer/vector returned directly
	RetCoerce                // Coerced into 1 or 2 LLVM register chunks
	RetSRet                  // Returned via hidden first param ptr sret([N x i8])
)

// ParamPiece maps one physical LLVM parameter back to its logical source
// parameter and exact bit offset for DWARF debug info preservation.
type ParamPiece struct {
	LLVMParamIdx int
	SourceArgIdx int32 // 1-based user parameter index (0 for hidden sret)
	BitOffset    int64
	BitSize      int64
	IsHiddenSRet bool
	IsIndirect   bool
	Coerce       CoerceType
}

// LLVMParam holds the formatted LLVM IR type and attribute string for one
// physical LLVM parameter alongside its debug-mapping ParamPiece.
type LLVMParam struct {
	TypeStr string
	Attrs   string
	Piece   ParamPiece
}

// ParamPlan describes how one logical LIR parameter lowers to LLVM IR.
type ParamPlan struct {
	LIRParamIdx   int   // 0-based index in lir.FuncSig.Params (-1 for variadic extra args)
	SourceArgIdx  int32 // 1-based user parameter number (0 for hidden LIR ParamSRet)
	Kind          PassKind
	Ext           ExtAttr      // SignExt / ZeroExt for PassDirect narrow integers
	CoerceTypes   []CoerceType // Coerced LLVM types for PassCoerce
	CoerceOffsets []int64      // Byte offset of each coerced piece inside aggregate
	Size          int64
	Align         int64
	StackAlign    int64         // Optional LLVM alignstack(N) attribute for PassCoerce (AAPCS64 HFA/HVA)
	LLVMStart     int           // First physical index in Plan.LLVMParams
	LLVMCount     int           // Number of physical LLVM params (0, 1, or 2)
	IsLIRPtr      bool          // True when LIR value is already PhysPtr (>64B ParamByVal)
	IsLIRSRet     bool          // True when LIR param[0] is an existing ParamSRet
	PromotedTo    CoerceKind    // Non-zero when a variadic scalar needs fallback promotion (f32->f64, i1->i32)
	ExtraAttrs    lir.ParamAttr // Preserved non-ABI attrs (NoCapture, ReadOnly, SwiftSelf)
}

// RetPlan describes how the logical return value(s) of a signature lower to LLVM IR.
type RetPlan struct {
	Kind           RetKind
	Ext            ExtAttr
	CoerceTypes    []CoerceType
	CoerceOffsets  []int64
	Size           int64
	Align          int64
	ResultOffsets  []int64 // Byte offset of each LIR result in return buffer
	LIRHasSRet     bool    // True when LIR FuncSig already carried ParamSRet at index 0
	HiddenSRet     bool    // True when cabi synthesizes a new hidden sret at LLVM index 0
	LLVMRetTypeStr string  // Pure LLVM return type (e.g. "void", "i8", "{ <2 x float>, float }")
}

// LLVMRetHeader formats optional return extension attributes + return type
// (e.g. "signext i8", "zeroext i1", "void", "{ <2 x float>, float }").
func (r RetPlan) LLVMRetHeader() string {
	if ext := r.Ext.LLVMString(); ext != "" {
		return ext + " " + r.LLVMRetTypeStr
	}
	return r.LLVMRetTypeStr
}

// NeedsPostCallUnmarshal reports whether a call returning via r requires
// post-call unmarshaling instructions before its LIR SSA value is usable.
func (r RetPlan) NeedsPostCallUnmarshal() bool {
	return r.Kind == RetCoerce || r.HiddenSRet
}

// Plan is the single canonical target C ABI lowering plan reused uniformly
// across function declarations, definitions, direct calls/invokes, indirect
// calls/invokes, and variadic calls.
type Plan struct {
	Target         Target
	CallConv       lir.CallConv
	LLVMCallConv   string
	ClassifierName string
	Variadic       bool
	Ret            RetPlan
	Params         []ParamPlan  // 1:1 with lir.FuncSig.Params
	LLVMParams     []LLVMParam  // Physical LLVM parameter list (fixed prefix when Variadic)
	Pieces         []ParamPiece // 1:1 with LLVMParams
}

// ParamForLIRIndex returns the ParamPlan for 0-based LIR parameter index idx.
func (p *Plan) ParamForLIRIndex(idx int) (ParamPlan, bool) {
	if p == nil || idx < 0 || idx >= len(p.Params) {
		return ParamPlan{}, false
	}
	return p.Params[idx], true
}

// PiecesForSourceArg returns all physical LLVM parameter pieces mapping to
// 1-based user source parameter argIdx in physical LLVM parameter order.
func (p *Plan) PiecesForSourceArg(argIdx int32) []ParamPiece {
	var out []ParamPiece
	for _, pc := range p.Pieces {
		if !pc.IsHiddenSRet && pc.SourceArgIdx == argIdx {
			out = append(out, pc)
		}
	}
	return out
}

// LLVMParamTypeList formats the bare LLVM parameter type list (without param
// names or attributes), appending ", ..." when Variadic is true.
func (p *Plan) LLVMParamTypeList() string {
	var sb strings.Builder
	for i, lp := range p.LLVMParams {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(lp.TypeStr)
	}
	if p.Variadic {
		if len(p.LLVMParams) > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString("...")
	}
	return sb.String()
}

// FormatLLVMType formats a lir.TypeID as LLVM IR type syntax.
func FormatLLVMType(cgu *lir.CGU, tid lir.TypeID) (string, error) {
	if cgu == nil || !cgu.ValidTypeID(tid) {
		return "", fmt.Errorf("cabi: invalid TypeID %d", tid)
	}
	pt := cgu.Type(tid)
	switch pt.Kind() {
	case lir.PhysVoid:
		return "void", nil
	case lir.PhysI1:
		return "i1", nil
	case lir.PhysI8:
		return "i8", nil
	case lir.PhysI16:
		return "i16", nil
	case lir.PhysI32:
		return "i32", nil
	case lir.PhysI64:
		return "i64", nil
	case lir.PhysF32:
		return "float", nil
	case lir.PhysF64:
		return "double", nil
	case lir.PhysPtr:
		return "ptr", nil
	case lir.PhysVec:
		es, err := FormatLLVMType(cgu, pt.Elem().ID())
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("<%d x %s>", pt.ArrayLen(), es), nil
	case lir.PhysArray:
		es, err := FormatLLVMType(cgu, pt.Elem().ID())
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("[%d x %s]", pt.ArrayLen(), es), nil
	case lir.PhysStruct:
		n := pt.NumFields()
		if n == 0 {
			if pt.IsPacked() {
				return "<{}>", nil
			}
			return "{}", nil
		}
		var sb strings.Builder
		if pt.IsPacked() {
			sb.WriteString("<{ ")
		} else {
			sb.WriteString("{ ")
		}
		for i := range n {
			if i > 0 {
				sb.WriteString(", ")
			}
			ft, err := FormatLLVMType(cgu, pt.FieldID(i))
			if err != nil {
				return "", err
			}
			sb.WriteString(ft)
		}
		if pt.IsPacked() {
			sb.WriteString(" }>")
		} else {
			sb.WriteString(" }")
		}
		return sb.String(), nil
	default:
		return "", fmt.Errorf("cabi: unsupported PhysKind %v", pt.Kind())
	}
}

func formatNonABIAttrs(attr lir.ParamAttr, legacyNoCapture bool) []string {
	var parts []string
	if attr&lir.ParamNoCapture != 0 {
		if legacyNoCapture {
			parts = append(parts, "nocapture")
		} else {
			parts = append(parts, "captures(none)")
		}
	}
	if attr&lir.ParamReadOnly != 0 {
		parts = append(parts, "readonly")
	}
	if attr&lir.ParamSwiftSelf != 0 {
		parts = append(parts, "swiftself")
	}
	if attr&lir.ParamNonNull != 0 {
		parts = append(parts, "nonnull")
	}
	return parts
}

type emptyReturnClassifier interface {
	ClassifyEmptyReturn(t Target, ty Type) RetPlan
}

type emptyParamClassifier interface {
	ClassifyEmptyParam(t Target, ty Type, state CallState) ParamPlan
}

type vectorParamClassifier interface {
	ClassifyVectorParam(t Target, ty Type, state CallState) (ParamPlan, bool)
}

func classifyReturnType(clf Classifier, t Target, ty Type) RetPlan {
	if ty.Kind == KindVoid {
		return RetPlan{Kind: RetVoid, LLVMRetTypeStr: "void"}
	}
	if ty.Size == 0 {
		if ec, ok := clf.(emptyReturnClassifier); ok {
			return ec.ClassifyEmptyReturn(t, ty)
		}
		return RetPlan{Kind: RetVoid, LLVMRetTypeStr: "void"}
	}
	if ty.Kind == KindInt || ty.Kind == KindFloat || ty.Kind == KindPtr || ty.Kind == KindVector {
		return RetPlan{
			Kind:  RetDirect,
			Ext:   clf.ScalarExt(t, ty.PhysKind, ty.Sign),
			Size:  ty.Size,
			Align: max(ty.Align, 1),
		}
	}
	return clf.ClassifyReturn(t, ty)
}

func classifyParamType(clf Classifier, t Target, ty Type, state CallState) ParamPlan {
	if ty.Kind == KindVoid {
		return ParamPlan{Kind: PassIgnore}
	}
	if ty.Size == 0 {
		if ec, ok := clf.(emptyParamClassifier); ok {
			return ec.ClassifyEmptyParam(t, ty, state)
		}
		return ParamPlan{Kind: PassIgnore}
	}
	if ty.Kind == KindVector {
		if vc, ok := clf.(vectorParamClassifier); ok {
			if pp, handled := vc.ClassifyVectorParam(t, ty, state); handled {
				return pp
			}
		}
	}
	if ty.Kind == KindInt || ty.Kind == KindFloat || ty.Kind == KindPtr || ty.Kind == KindVector {
		if state != nil {
			state.AccountDirectScalar(ty)
		}
		return ParamPlan{
			Kind:  PassDirect,
			Ext:   clf.ScalarExt(t, ty.PhysKind, ty.Sign),
			Size:  ty.Size,
			Align: max(ty.Align, 1),
		}
	}
	return clf.ClassifyParam(t, ty, state)
}

func formatCoercedRetType(cts []CoerceType) string {
	if len(cts) == 0 {
		return "void"
	}
	if len(cts) == 1 {
		return cts[0].LLVMString()
	}
	var sb strings.Builder
	sb.WriteString("{ ")
	for i, ct := range cts {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(ct.LLVMString())
	}
	sb.WriteString(" }")
	return sb.String()
}

// ComputePlan computes the complete target C ABI plan for sig on target t
// using DefaultRegistry.
func ComputePlan(t Target, cgu *lir.CGU, sig lir.FuncSig, legacyNoCapture bool) (*Plan, error) {
	return ComputePlanWithRegistry(defaultRegistry, t, cgu, sig, legacyNoCapture)
}

// ComputePlanWithRegistry computes the complete target C ABI plan for sig on
// target t by looking up the LLVM calling-convention rule and matching
// Classifier in reg (defaulting to DefaultRegistry when reg is nil).
func ComputePlanWithRegistry(reg *Registry, t Target, cgu *lir.CGU, sig lir.FuncSig, legacyNoCapture bool) (*Plan, error) {
	reg = reg.effective()
	llvmCC, err := reg.LLVMCallConv(t, sig.CallConv)
	if err != nil {
		return nil, err
	}
	clf, ok := reg.LookupClassifier(t, sig.CallConv)
	if !ok {
		return nil, fmt.Errorf("cabi: unsupported C ABI target %q (%s/%s) for callconv %s", t.Triple, t.GOOS, t.GOARCH, sig.CallConv)
	}

	plan := &Plan{
		Target:         t,
		CallConv:       sig.CallConv,
		LLVMCallConv:   llvmCC,
		ClassifierName: clf.Name(),
		Variadic:       sig.Variadic,
		Params:         make([]ParamPlan, len(sig.Params)),
	}

	appendLLVMParam := func(lp LLVMParam) {
		lp.Piece.LLVMParamIdx = len(plan.LLVMParams)
		plan.LLVMParams = append(plan.LLVMParams, lp)
		plan.Pieces = append(plan.Pieces, lp.Piece)
	}

	// 1. Classify return value(s).
	hasLIRSRet := len(sig.Params) > 0 && sig.Params[0].IsSRet()
	if hasLIRSRet {
		sp := sig.Params[0]
		sz := sp.ByValSize
		al := max(t.AddrSize, 1)
		if sp.LogicalType != 0 {
			lt := cgu.Type(sp.LogicalType)
			if sz <= 0 {
				sz = lt.Size()
			}
			al = max(lt.Align(), 1)
		}
		if sz < 1 {
			sz = 1
		}
		plan.Ret = RetPlan{
			Kind:           RetSRet,
			Size:           sz,
			Align:          al,
			LIRHasSRet:     true,
			LLVMRetTypeStr: "void",
		}
		sretAttr := fmt.Sprintf("sret([%d x i8])", sz)
		if sp.LogicalType != 0 && al > 1 {
			sretAttr = fmt.Sprintf("sret([%d x i8]) align %d", sz, al)
		}
		attrs := append([]string{sretAttr}, formatNonABIAttrs(sp.Attr, legacyNoCapture)...)
		appendLLVMParam(LLVMParam{
			TypeStr: "ptr",
			Attrs:   strings.Join(attrs, " "),
			Piece: ParamPiece{
				SourceArgIdx: 0,
				BitOffset:    0,
				BitSize:      sz * 8,
				IsHiddenSRet: true,
				IsIndirect:   true,
			},
		})
		plan.Params[0] = ParamPlan{
			LIRParamIdx:  0,
			SourceArgIdx: 0,
			Kind:         PassDirect,
			Size:         sz,
			Align:        al,
			LLVMStart:    0,
			LLVMCount:    1,
			IsLIRPtr:     true,
			IsLIRSRet:    true,
			ExtraAttrs:   sp.Attr,
		}
	} else if len(sig.Results) == 0 {
		plan.Ret = RetPlan{Kind: RetVoid, LLVMRetTypeStr: "void"}
	} else if len(sig.Results) == 1 {
		rs := sig.ResultSpecAt(0)
		rt := FromLIRType(cgu, rs.EffectiveType(), rs.Sign)
		rp := classifyReturnType(clf, t, rt)
		rp.ResultOffsets = []int64{0}
		switch rp.Kind {
		case RetVoid:
			rp.LLVMRetTypeStr = "void"
		case RetDirect:
			s, err := FormatLLVMType(cgu, rs.TypeID)
			if err != nil {
				return nil, err
			}
			rp.LLVMRetTypeStr = s
		case RetCoerce:
			rp.LLVMRetTypeStr = formatCoercedRetType(rp.CoerceTypes)
		case RetSRet:
			rp.HiddenSRet = true
			rp.Size = max(rp.Size, 1)
			rp.Align = max(rp.Align, 1)
			rp.LLVMRetTypeStr = "void"
			sretAttr := fmt.Sprintf("sret([%d x i8])", rp.Size)
			if rp.Align > 1 {
				sretAttr = fmt.Sprintf("sret([%d x i8]) align %d", rp.Size, rp.Align)
			}
			appendLLVMParam(LLVMParam{
				TypeStr: "ptr",
				Attrs:   sretAttr,
				Piece: ParamPiece{
					SourceArgIdx: 0,
					BitOffset:    0,
					BitSize:      rp.Size * 8,
					IsHiddenSRet: true,
					IsIndirect:   true,
				},
			})
		}
		plan.Ret = rp
	} else {
		tupTy, offs := PackResultTuple(cgu, sig)
		var rp RetPlan
		if tupTy.Size == 0 {
			rp = RetPlan{Kind: RetVoid, LLVMRetTypeStr: "void"}
		} else {
			rp = classifyReturnType(clf, t, tupTy)
		}
		rp.ResultOffsets = offs
		switch rp.Kind {
		case RetVoid:
			rp.LLVMRetTypeStr = "void"
		case RetCoerce:
			rp.LLVMRetTypeStr = formatCoercedRetType(rp.CoerceTypes)
		default:
			rp.Kind = RetSRet
			rp.HiddenSRet = true
			rp.Size = max(tupTy.Size, 1)
			rp.Align = max(tupTy.Align, 1)
			rp.LLVMRetTypeStr = "void"
			sretAttr := fmt.Sprintf("sret([%d x i8])", rp.Size)
			if rp.Align > 1 {
				sretAttr = fmt.Sprintf("sret([%d x i8]) align %d", rp.Size, rp.Align)
			}
			appendLLVMParam(LLVMParam{
				TypeStr: "ptr",
				Attrs:   sretAttr,
				Piece: ParamPiece{
					SourceArgIdx: 0,
					BitOffset:    0,
					BitSize:      rp.Size * 8,
					IsHiddenSRet: true,
					IsIndirect:   true,
				},
			})
		}
		plan.Ret = rp
	}

	// 2. Classify each user LIR parameter (fixed prefix when Variadic).
	callState := clf.NewState(t, plan.Ret.Kind == RetSRet)
	startIdx := 0
	if hasLIRSRet {
		startIdx = 1
	}
	userArgNum := int32(0)
	for i := startIdx; i < len(sig.Params); i++ {
		userArgNum++
		ps := sig.Params[i]
		isLIRPtr := cgu.Type(ps.TypeID).Kind() == lir.PhysPtr && (ps.LogicalType != 0 || ps.IsByVal())

		var ty Type
		if ps.LogicalType != 0 {
			ty = FromLIRType(cgu, ps.LogicalType, ps.Sign)
		} else if ps.IsByVal() {
			// Legacy/hand-crafted LIR with ParamByVal + ByValSize and no LogicalType.
			ty = Type{Kind: KindStruct, Size: max(ps.ByValSize, 1), Align: max(t.AddrSize, 1), PhysKind: lir.PhysStruct}
		} else {
			ty = FromLIRType(cgu, ps.TypeID, ps.Sign)
		}

		// Dedicated register-pinned parameters (swiftself -> r13/x20) do not
		// consume ordinary C ABI argument registers.
		paramState := callState
		if ps.IsSwiftSelf() {
			paramState = nil
		}
		pp := classifyParamType(clf, t, ty, paramState)
		pp.LIRParamIdx = i
		pp.SourceArgIdx = userArgNum
		pp.LLVMStart = len(plan.LLVMParams)
		pp.IsLIRPtr = isLIRPtr
		pp.ExtraAttrs = ps.Attr

		nonABI := formatNonABIAttrs(ps.Attr, legacyNoCapture)
		switch pp.Kind {
		case PassIgnore:
			pp.LLVMCount = 0

		case PassDirect:
			ts, err := FormatLLVMType(cgu, ps.TypeID)
			if err != nil {
				return nil, err
			}
			var attrs []string
			if ext := pp.Ext.LLVMString(); ext != "" {
				attrs = append(attrs, ext)
			}
			attrs = append(attrs, nonABI...)
			appendLLVMParam(LLVMParam{
				TypeStr: ts,
				Attrs:   strings.Join(attrs, " "),
				Piece: ParamPiece{
					SourceArgIdx: userArgNum,
					BitOffset:    0,
					BitSize:      pp.Size * 8,
				},
			})
			pp.LLVMCount = 1

		case PassCoerce:
			for ci, ct := range pp.CoerceTypes {
				off := pp.CoerceOffsets[ci]
				rem := pp.Size - off
				chunkSz := ct.Size(t.AddrSize)
				bitSz := min(chunkSz, rem) * 8
				if bitSz < 0 {
					bitSz = 0
				}
				var attrStr string
				if ci == 0 && len(pp.CoerceTypes) == 1 && pp.StackAlign > 0 {
					attrStr = fmt.Sprintf("alignstack(%d)", pp.StackAlign)
				}
				appendLLVMParam(LLVMParam{
					TypeStr: ct.LLVMString(),
					Attrs:   attrStr,
					Piece: ParamPiece{
						SourceArgIdx: userArgNum,
						BitOffset:    off * 8,
						BitSize:      bitSz,
						Coerce:       ct,
					},
				})
			}
			pp.LLVMCount = len(pp.CoerceTypes)

		case PassIndirect:
			appendLLVMParam(LLVMParam{
				TypeStr: "ptr",
				Attrs:   strings.Join(nonABI, " "),
				Piece: ParamPiece{
					SourceArgIdx: userArgNum,
					BitOffset:    0,
					BitSize:      pp.Size * 8,
					IsIndirect:   true,
				},
			})
			pp.LLVMCount = 1

		case PassByVal:
			sz := max(pp.Size, 1)
			bvAttr := fmt.Sprintf("byval([%d x i8])", sz)
			if (ps.LogicalType != 0 || !ps.IsByVal()) && pp.Align > 1 {
				bvAttr = fmt.Sprintf("byval([%d x i8]) align %d", sz, pp.Align)
			}
			attrs := append([]string{bvAttr}, nonABI...)
			appendLLVMParam(LLVMParam{
				TypeStr: "ptr",
				Attrs:   strings.Join(attrs, " "),
				Piece: ParamPiece{
					SourceArgIdx: userArgNum,
					BitOffset:    0,
					BitSize:      sz * 8,
					IsIndirect:   true,
				},
			})
			pp.LLVMCount = 1
		}
		plan.Params[i] = pp
	}

	return plan, nil
}

// ClassifyVariadicArg classifies one extra actual argument passed past the
// fixed parameter prefix of a variadic C call using DefaultRegistry.
func ClassifyVariadicArg(t Target, cgu *lir.CGU, tid lir.TypeID, sign lir.IntSign) (ParamPlan, error) {
	return ClassifyVariadicArgWithRegistry(defaultRegistry, t, lir.CCC, cgu, tid, sign)
}

// ClassifyVariadicArgWithRegistry classifies one extra actual argument passed
// past the fixed parameter prefix of a variadic call using reg.
func ClassifyVariadicArgWithRegistry(reg *Registry, t Target, cc lir.CallConv, cgu *lir.CGU, tid lir.TypeID, sign lir.IntSign) (ParamPlan, error) {
	clf, ok := reg.effective().LookupClassifier(t, cc)
	if !ok {
		return ParamPlan{}, fmt.Errorf("cabi: unsupported C ABI target %q (%s/%s) for callconv %s", t.Triple, t.GOOS, t.GOARCH, cc)
	}
	pt := cgu.Type(tid)
	switch pt.Kind() {
	case lir.PhysF32:
		// On AVR, C double is 32-bit IEEE float (matching Clang default AVR ABI).
		if t.Family == FamilyAVR {
			return ParamPlan{
				LIRParamIdx: -1,
				Kind:        PassDirect,
				Size:        4,
				Align:       1,
			}, nil
		}
		// Fallback ISO C default promotion if an unpromoted f32 reaches Stage 7.
		return ParamPlan{
			LIRParamIdx: -1,
			Kind:        PassDirect,
			Size:        8,
			Align:       max(t.I64Align, 1),
			PromotedTo:  CoerceF64,
		}, nil
	case lir.PhysI1:
		if t.Family == FamilyAVR {
			return ParamPlan{
				LIRParamIdx: -1,
				Kind:        PassDirect,
				Ext:         clf.ScalarExt(t, lir.PhysI16, lir.SignUnsigned),
				Size:        2,
				Align:       1,
				PromotedTo:  CoerceI16,
			}, nil
		}
		return ParamPlan{
			LIRParamIdx: -1,
			Kind:        PassDirect,
			Ext:         clf.ScalarExt(t, lir.PhysI32, lir.SignUnsigned),
			Size:        4,
			Align:       4,
			PromotedTo:  CoerceI32,
		}, nil
	}
	ty := FromLIRType(cgu, tid, sign)
	pp := classifyParamType(clf, t, ty, nil)
	pp.LIRParamIdx = -1
	return pp, nil
}
