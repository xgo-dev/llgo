package lir

import (
	"fmt"
	"math"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// verifyTypes validates CGU.AddrSize and every physical type record in c.types,
// including fixed scalar storage widths, PhysPtr width consistency, non-zero
// scalar-element PhysVec lanes, array/vector element-size multiplication
// overflow, and struct minimum field-layout size/alignment bounds.
func (c *CGU) verifyTypes() error {
	if c == nil {
		return fmt.Errorf("lir: nil CGU")
	}
	if c.AddrSize != 2 && c.AddrSize != 4 && c.AddrSize != 8 {
		return fmt.Errorf("lir: invalid CGU AddrSize %d (expected 2, 4, or 8)", c.AddrSize)
	}
	if c.llvmWideAlign < 0 || (c.llvmWideAlign > 1 && c.llvmWideAlign&(c.llvmWideAlign-1) != 0) {
		return fmt.Errorf("lir: invalid CGU LLVMWideAlign %d (expected 0 or a power of two)", c.llvmWideAlign)
	}
	for i := range c.types {
		r := &c.types[i]
		if r.id != TypeID(i) {
			return fmt.Errorf("lir: type[%d] has mismatched id %d", i, r.id)
		}
		if r.kind != PhysVoid && (r.align < 1 || r.align&(r.align-1) != 0) {
			return fmt.Errorf("lir: type[%d] (%s) has invalid align %d", i, r.kind, r.align)
		}
		if r.kind != PhysStruct && len(r.padFields) != 0 {
			return fmt.Errorf("lir: non-struct type[%d] (%s) has padFields", i, r.kind)
		}
		switch r.kind {
		case PhysVoid:
			if r.size != 0 {
				return fmt.Errorf("lir: type[%d] (void) has non-zero size %d", i, r.size)
			}
		case PhysI1, PhysI8, PhysI16, PhysI32, PhysI64, PhysF32, PhysF64:
			wantSize, _ := fixedScalarWidth(r.kind)
			if r.size != wantSize {
				return fmt.Errorf("lir: type[%d] (%s) declared size %d != fixed scalar width %d", i, r.kind, r.size, wantSize)
			}
		case PhysPtr:
			validAlign := r.align == c.AddrSize || (c.AddrSize == 2 && r.align == 1)
			if r.size != c.AddrSize || !validAlign {
				return fmt.Errorf("lir: type[%d] PhysPtr (size=%d, align=%d) disagrees with CGU AddrSize %d",
					i, r.size, r.align, c.AddrSize)
			}
		case PhysVec, PhysArray:
			if !c.ValidTypeID(r.elemID) || r.elemID >= r.id || c.types[r.elemID].kind == PhysVoid {
				return fmt.Errorf("lir: type[%d] (%s) has invalid elem TypeID %d", i, r.kind, r.elemID)
			}
			elem := &c.types[r.elemID]
			if r.kind == PhysVec {
				if r.arrayLen <= 0 {
					return fmt.Errorf("lir: type[%d] (vec) requires positive lane count, got %d", i, r.arrayLen)
				}
				if elem.kind < PhysI1 || elem.kind > PhysPtr {
					return fmt.Errorf("lir: type[%d] (vec) requires scalar elem kind, got %s", i, elem.kind)
				}
			} else if r.arrayLen < 0 {
				return fmt.Errorf("lir: type[%d] (%s) has negative len %d", i, r.kind, r.arrayLen)
			}
			var wantSize int64
			if r.arrayLen > 0 && elem.size > 0 {
				if r.arrayLen > math.MaxInt64/elem.size {
					return fmt.Errorf("lir: type[%d] (%s) size overflow (%d * %d)", i, r.kind, r.arrayLen, elem.size)
				}
				wantSize = r.arrayLen * elem.size
			}
			if r.size != wantSize {
				return fmt.Errorf("lir: type[%d] (%s) declared size %d != %d", i, r.kind, r.size, wantSize)
			}
			if r.align < elem.align {
				return fmt.Errorf("lir: type[%d] (%s) align %d < elem align %d", i, r.kind, r.align, elem.align)
			}
		case PhysStruct:
			if r.size < 0 {
				return fmt.Errorf("lir: type[%d] (struct) has negative size %d", i, r.size)
			}
			if len(r.padFields) != 0 && len(r.padFields) != len(r.fields) {
				return fmt.Errorf("lir: struct type[%d] padFields len %d != fields len %d", i, len(r.padFields), len(r.fields))
			}
			var offset int64
			var maxFieldAlign int64 = 1
			for fi, fid := range r.fields {
				if !c.ValidTypeID(fid) || fid >= r.id || c.types[fid].kind == PhysVoid {
					return fmt.Errorf("lir: struct type[%d] field %d has invalid TypeID %d", i, fi, fid)
				}
				ft := &c.types[fid]
				fa := int64(1)
				if !r.packed {
					fa = max(ft.align, 1)
					maxFieldAlign = max(maxFieldAlign, fa)
				}
				var ok bool
				offset, ok = alignUpChecked(offset, fa)
				if !ok || ft.size > math.MaxInt64-offset {
					return fmt.Errorf("lir: struct type[%d] field %d layout size overflow", i, fi)
				}
				offset += ft.size
			}
			if !r.packed && r.align < maxFieldAlign {
				return fmt.Errorf("lir: struct type[%d] align %d < max field align %d", i, r.align, maxFieldAlign)
			}
			minSize, ok := alignUpChecked(offset, r.align)
			if !ok {
				return fmt.Errorf("lir: struct type[%d] aligned size overflow", i)
			}
			if r.size < minSize {
				return fmt.Errorf("lir: struct type[%d] declared size %d < required layout size %d", i, r.size, minSize)
			}
			if r.size%r.align != 0 {
				return fmt.Errorf("lir: struct type[%d] declared size %d is not a multiple of align %d", i, r.size, r.align)
			}
		default:
			return fmt.Errorf("lir: type[%d] has unknown PhysKind %d", i, r.kind)
		}
	}
	return nil
}

// Verify enforces Stage 6.5 LIR invariants before Stage 7 backend codegen:
//   - Valid physical type table (sizes, alignments, array overflow, struct layout bounds);
//   - Valid globals (unique symbols, valid non-void TypeIDs, alignment, relocs);
//   - Valid FuncSpecs (unique symbols, valid non-void param/result TypeIDs);
//   - For every defined function: valid BlockKind arity & controls, all-block
//     operand ValueIDs, BlockInvoke normal+unwind successors with OpLandingPad
//     as first non-Phi of unwind target, and ssa.DomTree.VerifySSA;
//   - Optional DWARF debug metadata attached to c.Debug (verifyDebug).
func (c *CGU) Verify() error {
	verifyCGUCount.Add(1)
	if err := c.verifyTypes(); err != nil {
		return err
	}
	ptrSize := c.AddrSize

	// 2. Validate globals.
	seenGlobals := make(map[string]bool, len(c.Globals))
	for i := range c.Globals {
		g := &c.Globals[i]
		if g.Sym == "" {
			return fmt.Errorf("lir: global[%d] has empty symbol", i)
		}
		if seenGlobals[g.Sym] {
			return fmt.Errorf("lir: duplicate global symbol %q", g.Sym)
		}
		seenGlobals[g.Sym] = true
		if !c.ValidTypeID(g.TypeID) || c.types[g.TypeID].kind == PhysVoid {
			return fmt.Errorf("lir: global %q references invalid or void TypeID %d", g.Sym, g.TypeID)
		}
		if g.Align < 0 || (g.Align > 0 && g.Align&(g.Align-1) != 0) {
			return fmt.Errorf("lir: global %q has invalid align %d", g.Sym, g.Align)
		}
		if g.ExternDecl {
			if len(g.Data) > 0 || len(g.Relocs) > 0 {
				return fmt.Errorf("lir: external global decl %q must not have initializer data or relocs", g.Sym)
			}
			if g.Linkage == LinkInternal || g.Linkage == LinkPrivate {
				return fmt.Errorf("lir: external global decl %q cannot have local linkage %d", g.Sym, g.Linkage)
			}
			continue
		}
		objSize := c.types[g.TypeID].size
		if g.Linkage == LinkExternWeak && (len(g.Data) > 0 || len(g.Relocs) > 0) {
			return fmt.Errorf("lir: extern_weak global %q cannot carry initializer data or relocations", g.Sym)
		}
		if len(g.Data) > 0 && int64(len(g.Data)) > objSize {
			return fmt.Errorf("lir: global %q initializer len %d exceeds type size %d", g.Sym, len(g.Data), objSize)
		}
		for ri, rel := range g.Relocs {
			if rel.Sym == "" {
				return fmt.Errorf("lir: global %q reloc[%d] has empty target sym", g.Sym, ri)
			}
			var relSize int64
			switch rel.Kind {
			case RelocAbsPtr, RelocAbsFuncPtr:
				relSize = ptrSize
			case RelocRel32, RelocBaseRel32, RelocBaseRel32Func:
				relSize = 4
			default:
				return fmt.Errorf("lir: global %q reloc[%d] has invalid kind %d", g.Sym, ri, rel.Kind)
			}
			if rel.Offset < 0 || rel.Offset > objSize-relSize {
				return fmt.Errorf("lir: global %q reloc[%d] [%d..%d) exceeds object size %d", g.Sym, ri, rel.Offset, rel.Offset+relSize, objSize)
			}
			if len(g.Data) > 0 && rel.Offset > int64(len(g.Data))-relSize {
				return fmt.Errorf("lir: global %q reloc[%d] [%d..%d) exceeds initializer len %d", g.Sym, ri, rel.Offset, rel.Offset+relSize, len(g.Data))
			}
		}
	}

	// 3. Validate functions, reusing one ssa.Cache across the entire CGU.
	seenFuncs := make(map[string]*Func, len(c.Funcs))
	var domCache ssa.Cache
	for i, f := range c.Funcs {
		if f == nil {
			return fmt.Errorf("lir: Funcs[%d] is nil", i)
		}
		if f.cgu != c {
			return fmt.Errorf("lir: func %q is not bound to owning CGU", f.Spec.Sym)
		}
		if f.Spec.Sym == "" {
			return fmt.Errorf("lir: Funcs[%d] has empty symbol", i)
		}
		if _, dup := seenFuncs[f.Spec.Sym]; dup {
			return fmt.Errorf("lir: duplicate func symbol %q", f.Spec.Sym)
		}
		seenFuncs[f.Spec.Sym] = f
		if err := checkFuncWithCache(f, &domCache); err != nil {
			return err
		}
	}

	// 4. Validate optional DWARF debug metadata.
	if err := c.verifyDebug(seenFuncs); err != nil {
		return err
	}
	return nil
}

// VerifyAggregateLimit enforces Stage 6 large-aggregate lowering discipline on
// a CGU: NO SSA definition (including OpInlineAsm, OpLoad, OpCall, OpPhi,
// OpSelect, OpParam, etc.), operand, return control, or function signature may
// materialize or pass an aggregate (`PhysArray` / `PhysStruct`) larger than
// maxBytes by value. Large aggregates must be manipulated by address
// (`PhysPtr`, `ParamByVal`/`ParamSRet`, `OpMemcpy`/`OpMemmove`/`OpMemset`,
// `OpGEP`/`OpFieldPtr`). The success path performs zero heap allocations.
func (c *CGU) VerifyAggregateLimit(maxBytes int64) error {
	if err := c.verifyTypes(); err != nil {
		return err
	}
	if maxBytes < 0 {
		return fmt.Errorf("lir: negative scalar aggregate limit %d", maxBytes)
	}
	nTypes := uint64(len(c.types))
	isBadType := func(tid TypeID) bool {
		if uint64(tid) >= nTypes {
			return true
		}
		r := &c.types[tid]
		return (r.kind == PhysArray || r.kind == PhysStruct) && r.size > maxBytes
	}
	typeErr := func(ctx string, tid TypeID) error {
		if !c.ValidTypeID(tid) {
			return fmt.Errorf("lir: %s references invalid TypeID %d", ctx, tid)
		}
		pt := c.Type(tid)
		return fmt.Errorf("lir: %s materializes oversized aggregate %s (%d B > %d B limit); use by-address OpMemcpy/OpMemmove/OpMemset/OpGEP or sret/byval",
			ctx, pt, pt.Size(), maxBytes)
	}
	for _, f := range c.Funcs {
		if f == nil {
			continue
		}
		nValues := uint64(len(f.values))
		nArgs := uint64(len(f.args))
		for i, p := range f.Spec.Sig.Params {
			if isBadType(p.TypeID) {
				return typeErr(fmt.Sprintf("%s param[%d]", f.Spec.Sym, i), p.TypeID)
			}
			if p.LogicalType != 0 && !c.ValidTypeID(p.LogicalType) {
				return fmt.Errorf("lir: %s param[%d] references invalid LogicalType %d", f.Spec.Sym, i, p.LogicalType)
			}
		}
		for i, rt := range f.Spec.Sig.Results {
			if isBadType(rt) {
				return typeErr(fmt.Sprintf("%s result[%d]", f.Spec.Sym, i), rt)
			}
		}
		for i, rs := range f.Spec.Sig.ResultSpecs {
			if isBadType(rs.TypeID) {
				return typeErr(fmt.Sprintf("%s resultSpec[%d]", f.Spec.Sym, i), rs.TypeID)
			}
			if rs.LogicalType != 0 && !c.ValidTypeID(rs.LogicalType) {
				return fmt.Errorf("lir: %s resultSpec[%d] references invalid LogicalType %d", f.Spec.Sym, i, rs.LogicalType)
			}
		}
		for vid, csig := range f.callSigs {
			for i, p := range csig.Params {
				if isBadType(p.TypeID) {
					return typeErr(fmt.Sprintf("%s callSig[%s] param[%d]", f.Spec.Sym, vid, i), p.TypeID)
				}
				if p.LogicalType != 0 && !c.ValidTypeID(p.LogicalType) {
					return fmt.Errorf("lir: %s callSig[%s] param[%d] references invalid LogicalType %d", f.Spec.Sym, vid, i, p.LogicalType)
				}
			}
			for i, rt := range csig.Results {
				if isBadType(rt) {
					return typeErr(fmt.Sprintf("%s callSig[%s] result[%d]", f.Spec.Sym, vid, i), rt)
				}
			}
			for i, rs := range csig.ResultSpecs {
				if isBadType(rs.TypeID) {
					return typeErr(fmt.Sprintf("%s callSig[%s] resultSpec[%d]", f.Spec.Sym, vid, i), rs.TypeID)
				}
				if rs.LogicalType != 0 && !c.ValidTypeID(rs.LogicalType) {
					return fmt.Errorf("lir: %s callSig[%s] resultSpec[%d] references invalid LogicalType %d", f.Spec.Sym, vid, i, rs.LogicalType)
				}
			}
		}
		for bi := range f.blocks {
			b := &f.blocks[bi]
			for _, vid := range b.values {
				if vid == ssa.NoValue || uint64(vid) >= nValues {
					return fmt.Errorf("lir: %s %s contains invalid ValueID %s", f.Spec.Sym, ssa.BlockID(bi), vid)
				}
				v := &f.values[vid]
				if isBadType(v.TypeID) {
					return typeErr(fmt.Sprintf("%s %s %s %v", f.Spec.Sym, ssa.BlockID(bi), v.ID, v.Op), v.TypeID)
				}
				if uint64(v.argOff)+uint64(v.argLen) > nArgs {
					return fmt.Errorf("lir: %s %s %s operand slice out of range", f.Spec.Sym, ssa.BlockID(bi), v.ID)
				}
				args := f.args[v.argOff : v.argOff+uint32(v.argLen)]
				for ai, argID := range args {
					if argID == ssa.NoValue || uint64(argID) >= nValues {
						return fmt.Errorf("lir: %s %s %s %v arg[%d] has invalid ValueID %s", f.Spec.Sym, ssa.BlockID(bi), v.ID, v.Op, ai, argID)
					}
					if isBadType(f.values[argID].TypeID) {
						return typeErr(fmt.Sprintf("%s %s %s %v arg[%d]", f.Spec.Sym, ssa.BlockID(bi), v.ID, v.Op, ai), f.values[argID].TypeID)
					}
				}
			}
			if b.kind == BlockRet {
				for ci, ctrlID := range b.controls {
					if ctrlID == ssa.NoValue || uint64(ctrlID) >= nValues {
						return fmt.Errorf("lir: %s %s BlockRet control[%d] has invalid ValueID %s", f.Spec.Sym, ssa.BlockID(bi), ci, ctrlID)
					}
					if isBadType(f.values[ctrlID].TypeID) {
						return typeErr(fmt.Sprintf("%s %s BlockRet control[%d]", f.Spec.Sym, ssa.BlockID(bi), ci), f.values[ctrlID].TypeID)
					}
				}
			}
		}
	}
	return nil
}

func checkFuncSig(c *CGU, ctx string, sig FuncSig) error {
	ccSpec, ok := sig.CallConv.LookupSpec()
	if !ok {
		return fmt.Errorf("lir: %s has unknown CallConv %d", ctx, sig.CallConv)
	}
	if sig.Variadic && ccSpec.IsForeign && !ccSpec.SupportsVariadic {
		return fmt.Errorf("lir: %s variadic signature unsupported for CallConv %s", ctx, ccSpec.Name)
	}
	for i, p := range sig.Params {
		if !c.ValidTypeID(p.TypeID) || c.types[p.TypeID].kind == PhysVoid {
			return fmt.Errorf("lir: %s param[%d] references invalid or void TypeID %d", ctx, i, p.TypeID)
		}
		if p.LogicalType != 0 && (!c.ValidTypeID(p.LogicalType) || c.types[p.LogicalType].kind == PhysVoid) {
			return fmt.Errorf("lir: %s param[%d] references invalid or void LogicalType %d", ctx, i, p.LogicalType)
		}
		if p.Sign > SignUnsigned {
			return fmt.Errorf("lir: %s param[%d] has invalid IntSign %d", ctx, i, p.Sign)
		}
		if (p.IsByVal() || p.IsSRet()) && p.ByValSize <= 0 {
			return fmt.Errorf("lir: %s param[%d] ByVal/SRet requires positive ByValSize", ctx, i)
		}
		if p.DerefBytes < 0 {
			return fmt.Errorf("lir: %s param[%d] negative DerefBytes %d", ctx, i, p.DerefBytes)
		}
		if p.DerefBytes > 0 && c.types[p.TypeID].kind != PhysPtr {
			return fmt.Errorf("lir: %s param[%d] DerefBytes=%d requires PhysPtr", ctx, i, p.DerefBytes)
		}
	}
	for i, rt := range sig.Results {
		if !c.ValidTypeID(rt) || c.types[rt].kind == PhysVoid {
			return fmt.Errorf("lir: %s result[%d] references invalid or void TypeID %d", ctx, i, rt)
		}
	}
	if len(sig.ResultSpecs) > 0 {
		if len(sig.ResultSpecs) != len(sig.Results) {
			return fmt.Errorf("lir: %s ResultSpecs len %d != Results len %d", ctx, len(sig.ResultSpecs), len(sig.Results))
		}
		for i, rs := range sig.ResultSpecs {
			if rs.TypeID != sig.Results[i] {
				return fmt.Errorf("lir: %s resultSpec[%d] TypeID %d != Results[%d] %d", ctx, i, rs.TypeID, i, sig.Results[i])
			}
			if rs.LogicalType != 0 && (!c.ValidTypeID(rs.LogicalType) || c.types[rs.LogicalType].kind == PhysVoid) {
				return fmt.Errorf("lir: %s resultSpec[%d] references invalid or void LogicalType %d", ctx, i, rs.LogicalType)
			}
			if rs.Sign > SignUnsigned {
				return fmt.Errorf("lir: %s resultSpec[%d] has invalid IntSign %d", ctx, i, rs.Sign)
			}
		}
	}
	return nil
}

func checkFunc(f *Func) error {
	return checkFuncWithCache(f, nil)
}

func checkFuncWithCache(f *Func, domCache *ssa.Cache) error {
	verifyFuncCount.Add(1)
	if f == nil {
		return fmt.Errorf("lir: nil Func")
	}
	c := f.cgu
	if c == nil {
		return fmt.Errorf("lir: func %q has nil CGU", f.Spec.Sym)
	}
	if err := checkFuncSig(c, "func "+f.Spec.Sym, f.Spec.Sig); err != nil {
		return err
	}

	if len(f.blocks) == 0 {
		return nil // External declaration
	}
	verifyDefFuncCount.Add(1)

	nBlocks := len(f.blocks)
	nValues := len(f.values)
	validVal := func(id ssa.ValueID) bool {
		return id != ssa.NoValue && uint64(id) < uint64(nValues)
	}
	for vid, csig := range f.callSigs {
		if !validVal(vid) {
			return fmt.Errorf("lir: func %s callSig references invalid ValueID %s", f.Spec.Sym, vid)
		}
		op := f.values[vid].Op
		if op != OpCall && op != OpCallIndirect {
			return fmt.Errorf("lir: func %s callSig[%s] attached to non-call op %v", f.Spec.Sym, vid, op)
		}
		if err := checkFuncSig(c, fmt.Sprintf("func %s callSig[%s]", f.Spec.Sym, vid), csig); err != nil {
			return err
		}
	}
	isPhysInt := func(k PhysKind) bool {
		return k >= PhysI8 && k <= PhysI64
	}

	type invokeDef struct {
		block  ssa.BlockID
		normal ssa.BlockID
	}
	var unwindPreds []int
	var nonUnwindPreds []int
	if nBlocks > 1 {
		unwindPreds = make([]int, nBlocks)
		nonUnwindPreds = make([]int, nBlocks)
	}
	var invokeDefs map[ssa.ValueID]invokeDef
	var seenParamMask uint64
	var seenParamIdx map[int64]bool

	for bi := range nBlocks {
		b := &f.blocks[bi]
		bid := ssa.BlockID(bi)

		// Validate every instruction in b before checking block control operands.
		firstNonPhiSeen := false
		for _, vid := range b.values {
			if !validVal(vid) {
				return fmt.Errorf("lir: %s %s contains invalid ValueID %s", f.Spec.Sym, bid, vid)
			}
			v := &f.values[vid]
			if v.Op == OpInvalid {
				return fmt.Errorf("lir: %s %s %s has OpInvalid", f.Spec.Sym, bid, vid)
			}
			if v.Op >= numOps {
				return fmt.Errorf("lir: %s %s %s has unknown opcode %d", f.Spec.Sym, bid, vid, v.Op)
			}
			if !c.ValidTypeID(v.TypeID) {
				return fmt.Errorf("lir: %s %s %s references invalid TypeID %d", f.Spec.Sym, bid, vid, v.TypeID)
			}
			if uint64(v.argOff)+uint64(v.argLen) > uint64(len(f.args)) {
				return fmt.Errorf("lir: %s %s %s operand slice [%d:%d] out of range", f.Spec.Sym, bid, vid, v.argOff, uint64(v.argOff)+uint64(v.argLen))
			}
			// Validate every operand ValueID in EVERY block (reachable and unreachable),
			// since ssa.DomTree.VerifySSA inspects dominance on reachable blocks only.
			for k := range v.NumArgs() {
				if arg := v.ArgID(k); !validVal(arg) {
					return fmt.Errorf("lir: %s %s %s arg[%d] has invalid ValueID %s", f.Spec.Sym, bid, vid, k, arg)
				}
			}

			if v.Op == OpPhi {
				if v.NumArgs() != len(b.preds) {
					return fmt.Errorf("lir: %s %s %s OpPhi arg count %d != preds %d", f.Spec.Sym, bid, vid, v.NumArgs(), len(b.preds))
				}
				continue
			}

			if v.Op == OpLandingPad {
				if firstNonPhiSeen {
					return fmt.Errorf("lir: %s %s %s OpLandingPad must be first non-Phi instruction", f.Spec.Sym, bid, vid)
				}
			}
			firstNonPhiSeen = true

			switch v.Op {
			case OpParam:
				if bi != 0 {
					return fmt.Errorf("lir: %s %s %s OpParam must reside in entry block b0", f.Spec.Sym, bid, vid)
				}
				if v.AuxInt < 0 || v.AuxInt >= int64(len(f.Spec.Sig.Params)) {
					return fmt.Errorf("lir: %s %s %s OpParam index %d out of range", f.Spec.Sym, bid, vid, v.AuxInt)
				}
				if v.AuxInt < 64 {
					bit := uint64(1) << uint(v.AuxInt)
					if seenParamMask&bit != 0 {
						return fmt.Errorf("lir: %s duplicate OpParam index %d", f.Spec.Sym, v.AuxInt)
					}
					seenParamMask |= bit
				} else {
					if seenParamIdx == nil {
						seenParamIdx = make(map[int64]bool)
					}
					if seenParamIdx[v.AuxInt] {
						return fmt.Errorf("lir: %s duplicate OpParam index %d", f.Spec.Sym, v.AuxInt)
					}
					seenParamIdx[v.AuxInt] = true
				}
				if want := f.Spec.Sig.Params[v.AuxInt].TypeID; v.TypeID != want {
					return fmt.Errorf("lir: %s %s %s OpParam[%d] TypeID %d != param TypeID %d", f.Spec.Sym, bid, vid, v.AuxInt, v.TypeID, want)
				}
			case OpCall, OpCallIndirect:
				if v.AuxInt < 0 || v.AuxInt > math.MaxUint8 || !CallConv(v.AuxInt).Valid() {
					return fmt.Errorf("lir: %s %s %s has unknown CallConv %d", f.Spec.Sym, bid, vid, v.AuxInt)
				}
			case OpResume:
				if v.NumArgs() != 1 {
					return fmt.Errorf("lir: %s %s %s OpResume requires 1 exception arg, got %d", f.Spec.Sym, bid, vid, v.NumArgs())
				}
			case OpSelectN:
				if v.NumArgs() != 1 {
					return fmt.Errorf("lir: %s %s %s OpSelectN requires 1 arg, got %d", f.Spec.Sym, bid, vid, v.NumArgs())
				}
				srcV := &f.values[v.ArgID(0)]
				srcPT := c.Type(srcV.TypeID)
				if srcPT.Kind() != PhysStruct && srcPT.Kind() != PhysArray {
					return fmt.Errorf("lir: %s %s %s OpSelectN[%d] on non-aggregate %s (%s)", f.Spec.Sym, bid, vid, v.AuxInt, srcV.ID, srcPT)
				}
			}
		}

		// Validate BlockKind, successor counts, and control operands.
		switch b.kind {
		case BlockPlain:
			if len(b.controls) != 0 || len(b.succs) != 1 || len(b.swCases) != 0 {
				return fmt.Errorf("lir: %s %s BlockPlain requires 0 controls, 1 succ, 0 cases (got %d/%d/%d)",
					f.Spec.Sym, bid, len(b.controls), len(b.succs), len(b.swCases))
			}
			if uint64(b.succs[0]) < uint64(nBlocks) && len(nonUnwindPreds) > 0 {
				nonUnwindPreds[b.succs[0]]++
			}
		case BlockIf:
			if len(b.controls) != 1 || len(b.succs) != 2 || len(b.swCases) != 0 {
				return fmt.Errorf("lir: %s %s BlockIf requires 1 control, 2 succs, 0 cases (got %d/%d/%d)",
					f.Spec.Sym, bid, len(b.controls), len(b.succs), len(b.swCases))
			}
			if !validVal(b.controls[0]) || c.types[f.values[b.controls[0]].TypeID].kind != PhysI1 {
				return fmt.Errorf("lir: %s %s BlockIf control %s must have type i1", f.Spec.Sym, bid, b.controls[0])
			}
			for _, s := range b.succs {
				if uint64(s) < uint64(nBlocks) && len(nonUnwindPreds) > 0 {
					nonUnwindPreds[s]++
				}
			}
		case BlockSwitch:
			if len(b.controls) != 1 || len(b.succs) != 1+len(b.swCases) {
				return fmt.Errorf("lir: %s %s BlockSwitch invalid shape (controls=%d succs=%d cases=%d)",
					f.Spec.Sym, bid, len(b.controls), len(b.succs), len(b.swCases))
			}
			if !validVal(b.controls[0]) || !isPhysInt(c.types[f.values[b.controls[0]].TypeID].kind) {
				return fmt.Errorf("lir: %s %s BlockSwitch tag %s must be integer", f.Spec.Sym, bid, b.controls[0])
			}
			seenCases := make(map[int64]struct{}, len(b.swCases))
			for _, cv := range b.swCases {
				if _, dup := seenCases[cv]; dup {
					return fmt.Errorf("lir: %s %s BlockSwitch duplicate case %d", f.Spec.Sym, bid, cv)
				}
				seenCases[cv] = struct{}{}
			}
			for _, s := range b.succs {
				if uint64(s) < uint64(nBlocks) && len(nonUnwindPreds) > 0 {
					nonUnwindPreds[s]++
				}
			}
		case BlockInvoke:
			if len(b.succs) != 2 || len(b.swCases) != 0 {
				return fmt.Errorf("lir: %s %s BlockInvoke requires 2 succs [normal, unwind] and 0 cases (got succs=%d cases=%d)",
					f.Spec.Sym, bid, len(b.succs), len(b.swCases))
			}
			if len(b.controls) != 1 || !validVal(b.controls[0]) {
				return fmt.Errorf("lir: %s %s BlockInvoke requires 1 call control value", f.Spec.Sym, bid)
			}
			callVal := &f.values[b.controls[0]]
			if callVal.BlockID != bid || (callVal.Op != OpCall && callVal.Op != OpCallIndirect) {
				return fmt.Errorf("lir: %s %s BlockInvoke control %s must be OpCall/OpCallIndirect in %s",
					f.Spec.Sym, bid, b.controls[0], bid)
			}
			normID, unwindID := b.succs[0], b.succs[1]
			if uint64(normID) >= uint64(nBlocks) || uint64(unwindID) >= uint64(nBlocks) {
				return fmt.Errorf("lir: %s %s BlockInvoke targets (%s, %s) out of range", f.Spec.Sym, bid, normID, unwindID)
			}
			if len(nonUnwindPreds) > 0 {
				nonUnwindPreds[normID]++
				unwindPreds[unwindID]++
			}
			if invokeDefs == nil {
				invokeDefs = make(map[ssa.ValueID]invokeDef)
			}
			invokeDefs[b.controls[0]] = invokeDef{block: bid, normal: normID}
		case BlockRet:
			if len(b.succs) != 0 || len(b.swCases) != 0 || len(b.controls) != len(f.Spec.Sig.Results) {
				return fmt.Errorf("lir: %s %s BlockRet invalid return shape (controls=%d want=%d succs=%d)",
					f.Spec.Sym, bid, len(b.controls), len(f.Spec.Sig.Results), len(b.succs))
			}
			for ri, rv := range b.controls {
				if !validVal(rv) || f.values[rv].TypeID != f.Spec.Sig.Results[ri] {
					return fmt.Errorf("lir: %s %s BlockRet result[%d] type mismatch", f.Spec.Sym, bid, ri)
				}
			}
		case BlockUnreachable:
			if len(b.controls) != 0 || len(b.succs) != 0 || len(b.swCases) != 0 {
				return fmt.Errorf("lir: %s %s BlockUnreachable requires 0 controls, 0 succs, 0 cases", f.Spec.Sym, bid)
			}
		default:
			return fmt.Errorf("lir: %s %s missing or invalid BlockKind (%s)", f.Spec.Sym, bid, b.kind)
		}
	}

	// Verify landingpad purity: EVERY incoming edge into a landingpad block MUST be
	// a BlockInvoke unwind edge (no BlockPlain/BlockIf/BlockSwitch/normal-invoke edges),
	// and its first non-Phi instruction MUST be OpLandingPad.
	for bi := range nBlocks {
		b := &f.blocks[bi]
		bid := ssa.BlockID(bi)
		var firstNonPhi Op
		for _, vid := range b.values {
			if op := f.values[vid].Op; op != OpPhi {
				firstNonPhi = op
				break
			}
		}
		if len(unwindPreds) > 0 && unwindPreds[bi] > 0 {
			if firstNonPhi != OpLandingPad {
				return fmt.Errorf("lir: %s %s is a BlockInvoke unwind target but first non-Phi is %v, want OpLandingPad",
					f.Spec.Sym, bid, firstNonPhi)
			}
			if nonUnwindPreds[bi] > 0 {
				return fmt.Errorf("lir: %s %s landingpad has %d non-unwind incoming edge(s); every pred of a landingpad must be a BlockInvoke unwind edge",
					f.Spec.Sym, bid, nonUnwindPreds[bi])
			}
		} else if firstNonPhi == OpLandingPad {
			return fmt.Errorf("lir: %s %s has OpLandingPad without any BlockInvoke unwind predecessor", f.Spec.Sym, bid)
		}
	}

	var dt *ssa.DomTree
	if domCache != nil {
		domCache.Reset()
		dt = ssa.BuildDomTreeWithCache(f, domCache)
	} else {
		dt = f.DomTree()
	}
	if err := dt.VerifySSA(f); err != nil {
		return err
	}

	// Enforce LLVM invoke value dominance: a BlockInvoke's return value is defined
	// ONLY along its normal outgoing edge (inv.block -> inv.normal), never along the
	// unwind edge or inside inv.block itself.
	if len(invokeDefs) > 0 {
		rpo := dt.RPO()
		reachable := make([]bool, nBlocks)
		for _, b := range rpo {
			reachable[b] = true
		}
		// Exact LLVM DominatorTree::dominates(BasicBlockEdge(inv.block, inv.normal), useBlk):
		// Every path from entry to useBlk traverses (inv.block -> inv.normal) iff inv.block is
		// reachable, inv.block != inv.normal, useBlk != inv.block, inv.normal dominates useBlk,
		// and every reachable predecessor of inv.normal is either inv.block or a loop back-edge
		// dominated by inv.normal.
		normalEdgeDominatesBlock := func(inv invokeDef, useBlk ssa.BlockID) bool {
			if !reachable[inv.block] || inv.block == inv.normal || useBlk == inv.block {
				return false
			}
			if !dt.Dominates(inv.normal, useBlk) {
				return false
			}
			for _, p := range f.blocks[inv.normal].preds {
				if !reachable[p] {
					continue
				}
				if p != inv.block && !dt.Dominates(inv.normal, p) {
					return false
				}
			}
			return true
		}

		for _, u := range rpo {
			ub := &f.blocks[u]
			for _, vid := range ub.values {
				v := &f.values[vid]
				if v.Op == OpPhi {
					for k := range v.NumArgs() {
						arg := v.ArgID(k)
						inv, isInv := invokeDefs[arg]
						if !isInv {
							continue
						}
						pred := ub.preds[k]
						if !reachable[pred] {
							continue
						}
						// Valid iff this incoming edge IS the normal edge (inv.block -> inv.normal),
						// OR the normal edge dominates pred.
						if (pred == inv.block && u == inv.normal) || normalEdgeDominatesBlock(inv, pred) {
							continue
						}
						return fmt.Errorf("lir: %s %s OpPhi %s pred[%d]=%s uses invoke result %s not defined on that edge (normal target is %s)",
							f.Spec.Sym, u, vid, k, pred, arg, inv.normal)
					}
					continue
				}
				for k := range v.NumArgs() {
					arg := v.ArgID(k)
					if inv, isInv := invokeDefs[arg]; isInv && !normalEdgeDominatesBlock(inv, u) {
						return fmt.Errorf("lir: %s %s %s uses invoke result %s outside its normal continuation %s",
							f.Spec.Sym, u, vid, arg, inv.normal)
					}
				}
			}
			for ci, ctrl := range ub.controls {
				if ub.kind == BlockInvoke && ci == 0 {
					continue // The invoke terminator itself references its call value.
				}
				if inv, isInv := invokeDefs[ctrl]; isInv && !normalEdgeDominatesBlock(inv, u) {
					return fmt.Errorf("lir: %s %s control[%d] uses invoke result %s outside its normal continuation %s",
						f.Spec.Sym, u, ci, ctrl, inv.normal)
				}
			}
		}
	}
	return nil
}
