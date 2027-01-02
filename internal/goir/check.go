package goir

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// Verify performs complete read-only publication validation across p:
//  1. All forward-declared named types have been completed.
//  2. All same-package OpCall sites match their callee's current signature.
//  3. Every defined function passes checkFunc (block kinds, cross-linked edges,
//     OpParam/OpInitMem/OpPhi/OpSelectN invariants, ssa.VerifySSA, and memCheck).
func (p *Package) Verify() error {
	return p.verify(true)
}

func (p *Package) verify(checkDominance bool) error {
	if p == nil {
		return nil
	}
	for i := range p.types {
		if p.types[i].incomplete {
			return fmt.Errorf("goir: incomplete forward-declared type %q (TypeID %d)", p.types[i].name, i)
		}
	}
	for i := range p.globals {
		g := &p.globals[i]
		if g.ElemCount < 0 {
			return fmt.Errorf("goir: global %q has negative ElemCount %d", g.Sym, g.ElemCount)
		}
		if g.RelocsLen() > 0 {
			if len(g.data) == 0 {
				return fmt.Errorf("goir: global %q has relocs with empty data", g.Sym)
			}
			ptrSz := p.addrSize
			if ptrSz == 0 {
				ptrSz = p.wordSize
			}
			for ri, rel := range g.relocs {
				switch rel.Kind {
				case GlobalRelocAddr, GlobalRelocFuncVal, GlobalRelocFuncAddr:
					if rel.Sym == "" {
						return fmt.Errorf("goir: global %q reloc[%d] has empty target sym", g.Sym, ri)
					}
					if rel.TypeID != 0 || rel.IfaceTypeID != 0 {
						return fmt.Errorf("goir: global %q reloc[%d] symbol reloc has unexpected TypeID/IfaceTypeID", g.Sym, ri)
					}
					if (rel.Kind == GlobalRelocFuncVal || rel.Kind == GlobalRelocFuncAddr) && rel.Addend != 0 {
						return fmt.Errorf("goir: global %q reloc[%d] func reloc has non-zero addend %d", g.Sym, ri, rel.Addend)
					}
				case GlobalRelocTypeDesc:
					if rel.Sym != "" || rel.Addend != 0 || rel.IfaceTypeID != 0 {
						return fmt.Errorf("goir: global %q reloc[%d] invalid type descriptor reloc", g.Sym, ri)
					}
					if !p.validGlobalType(uint64(rel.TypeID)) || p.Type(rel.TypeID).Kind() == TypeInterface {
						return fmt.Errorf("goir: global %q reloc[%d] invalid concrete TypeID %d", g.Sym, ri, rel.TypeID)
					}
				case GlobalRelocITab:
					if rel.Sym != "" || rel.Addend != 0 {
						return fmt.Errorf("goir: global %q reloc[%d] invalid itab reloc", g.Sym, ri)
					}
					if !p.validGlobalType(uint64(rel.TypeID)) || p.Type(rel.TypeID).Kind() == TypeInterface {
						return fmt.Errorf("goir: global %q reloc[%d] invalid concrete TypeID %d", g.Sym, ri, rel.TypeID)
					}
					if !p.validGlobalType(uint64(rel.IfaceTypeID)) || p.Type(rel.IfaceTypeID).Kind() != TypeInterface || p.Type(rel.IfaceTypeID).NumMethods() == 0 {
						return fmt.Errorf("goir: global %q reloc[%d] invalid interface TypeID %d", g.Sym, ri, rel.IfaceTypeID)
					}
				default:
					return fmt.Errorf("goir: global %q reloc[%d] has invalid kind %d", g.Sym, ri, rel.Kind)
				}
				if int64(len(g.data)) < ptrSz || rel.Offset < 0 || rel.Offset > int64(len(g.data))-ptrSz {
					return fmt.Errorf("goir: global %q reloc[%d] offset %d out of bounds [0,%d)", g.Sym, ri, rel.Offset, len(g.data))
				}
			}
		}
	}
	if err := p.VerifyCalls(); err != nil {
		return err
	}
	var domCache ssa.Cache
	for _, r := range p.funcs {
		if err := checkFuncWithCache(Func{rec: r}, &domCache, checkDominance); err != nil {
			return err
		}
	}
	return nil
}

// VerifyCalls checks that every OpCall in p obeys Go-SSA memory threading and
// matches its resolved same-package callee's current signature.
func (p *Package) VerifyCalls() error {
	if p == nil {
		return nil
	}
	for _, r := range p.funcs {
		f := Func{rec: r}
		nValues := uint64(len(r.values))
		nArgs := uint64(len(r.args))
		validVal := func(id ssa.ValueID) bool {
			return id != ssa.NoValue && uint64(id) < nValues
		}
		for vi := range r.values {
			vd := &r.values[vi]
			if vd.op != OpCall {
				continue
			}
			v := Value{fn: r, id: ssa.ValueID(vi)}
			if !p.validTypeID(vd.typeID) {
				return fmt.Errorf("goir: %s %s has invalid TypeID %d", f.Sym(), v, vd.typeID)
			}
			if !validVal(vd.mem) {
				return fmt.Errorf("goir: %s %s has invalid TypeMem ValueID %s", f.Sym(), v, vd.mem)
			}
			memVal := f.Value(vd.mem)
			if !p.validTypeID(memVal.TypeID()) {
				return fmt.Errorf("goir: %s %s memory arg %s has invalid TypeID %d", f.Sym(), v, vd.mem, memVal.TypeID())
			}
			if !memVal.IsMemory() {
				return fmt.Errorf("goir: %s %s memory arg %s has type %s, want mem",
					f.Sym(), v, vd.mem, memVal.Type())
			}
			if uint64(vd.argOff)+uint64(vd.argLen) > nArgs {
				return fmt.Errorf("goir: %s %s operand slice [%d:%d] out of range",
					f.Sym(), v, vd.argOff, uint64(vd.argOff)+uint64(vd.argLen))
			}
			for i := range v.NumArgs() {
				argID := v.ArgID(i)
				if !validVal(argID) {
					return fmt.Errorf("goir: %s %s arg %d has invalid ValueID %s", f.Sym(), v, i, argID)
				}
				argVal := f.Value(argID)
				if !p.validTypeID(argVal.TypeID()) {
					return fmt.Errorf("goir: %s %s arg %d has invalid TypeID %d", f.Sym(), v, i, argVal.TypeID())
				}
				if isNonDataKind(argVal.Type().Kind()) {
					return fmt.Errorf("goir: %s %s arg %d has disallowed type %s",
						f.Sym(), v, i, argVal.Type())
				}
			}
			if !p.validSymID(vd.auxSym) {
				return fmt.Errorf("goir: %s %s has invalid callee SymID %d", f.Sym(), v, vd.auxSym)
			}

			calleeSym := v.SymName()
			callee := p.Func(calleeSym)
			if !callee.Valid() {
				continue // Cross-package or external symbol; verified via IPA/import metadata.
			}
			sig := callee.Sig()
			nParams := sig.NumParams()
			gotArgs := v.NumArgs()
			isNativeVariadic := sig.IsNativeFunc() && sig.IsVariadic()
			if isNativeVariadic {
				if gotArgs < nParams {
					return fmt.Errorf("goir: %s %s call to variadic native %s passes %d args, want at least %d",
						f.Sym(), v, calleeSym, gotArgs, nParams)
				}
			} else if gotArgs != nParams {
				return fmt.Errorf("goir: %s %s call to %s passes %d args, want %d",
					f.Sym(), v, calleeSym, gotArgs, nParams)
			}
			isDecl := callee.IsDecl()
			for i := range nParams {
				argVal := v.Arg(i)
				if !typesCallCompat(argVal.Type(), sig.Param(i), isDecl) {
					return fmt.Errorf("goir: %s %s call to %s arg %d type %s, want %s",
						f.Sym(), v, calleeSym, i, argVal.Type(), sig.Param(i))
				}
			}

			nResults := sig.NumResults()
			if nResults == 0 {
				if !v.IsMemory() {
					return fmt.Errorf("goir: %s %s void call to %s has type %s, want mem",
						f.Sym(), v, calleeSym, v.Type())
				}
			} else {
				resTuple := v.Type()
				if !resTuple.IsTuple() || resTuple.NumTupleElems() != nResults+1 || !resTuple.TupleElem(nResults).IsMemory() {
					return fmt.Errorf("goir: %s %s call to %s has type %s, want (%d results, mem)",
						f.Sym(), v, calleeSym, resTuple, nResults)
				}
				for i := range nResults {
					if !typesCallCompat(resTuple.TupleElem(i), sig.Result(i), isDecl) {
						return fmt.Errorf("goir: %s %s call to %s result %d type %s, want %s",
							f.Sym(), v, calleeSym, i, resTuple.TupleElem(i), sig.Result(i))
					}
				}
			}
		}
	}
	return nil
}

// typesCallCompat reports whether call operand/result type got is compatible
// with callee signature type want. Defined functions require exact GoIR type
// identity. Bodyless external declarations (e.g. cross-package //go:linkname
// aliases such as reflect.unsafe_New declared with unsafe.Pointer alongside
// inlined callers passing *internal/abi.Type) permit ABI-identical single-word
// pointer interchange (*T <-> unsafe.Pointer <-> *U), matching lower_calls.go.
func typesCallCompat(got, want Type, isDecl bool) bool {
	if typesIdentical(got, want) {
		return true
	}
	if !isDecl || !got.Valid() || !want.Valid() {
		return false
	}
	return isSingleWordPtrKind(got.Kind()) && isSingleWordPtrKind(want.Kind())
}

func isSingleWordPtrKind(k TypeKind) bool {
	return k == TypePointer || k == TypeUnsafePtr
}

// checkFunc validates all GoIR, CFG cross-link, SSA, and linear-memory invariants
// of f (mirroring cmd/compile/internal/ssa/check.go).
func checkFunc(f Func) error {
	return checkFuncWithCache(f, nil, true)
}

func checkFuncWithCache(f Func, domCache *ssa.Cache, checkDominance bool) error {
	if !f.Valid() {
		return fmt.Errorf("goir: invalid Func")
	}
	r := f.rec
	if (r.wasmImportMod != "") != (r.wasmImportName != "") {
		return fmt.Errorf("goir: %s wasm import requires both module and name", f.Sym())
	}
	if r.wasmImportMod != "" && r.wasmExportName != "" {
		return fmt.Errorf("goir: %s cannot carry both wasm import and wasm export", f.Sym())
	}
	if r.wasmImportMod != "" && f.IsDefined() {
		return fmt.Errorf("goir: %s wasm import must be a bodyless declaration", f.Sym())
	}
	if r.wasmExportName != "" && f.IsDecl() {
		return fmt.Errorf("goir: %s wasm export must have a function body", f.Sym())
	}
	if f.IsDecl() {
		if len(r.retSlots) > 0 {
			return fmt.Errorf("goir: %s bodyless declaration cannot carry ResultSlots", f.Sym())
		}
		return nil
	}
	sig := f.Sig()
	var seenParamMask uint64
	var seenParamIdx map[int64]bool
	validVal := func(id ssa.ValueID) bool {
		return id != ssa.NoValue && uint64(id) < uint64(len(r.values))
	}
	if len(r.retSlots) > 0 {
		if len(r.retSlots) != sig.NumResults() {
			return fmt.Errorf("goir: %s ResultSlots len %d != sig results %d", f.Sym(), len(r.retSlots), sig.NumResults())
		}
		for ri, slotID := range r.retSlots {
			if slotID == ssa.NoValue {
				continue
			}
			if !validVal(slotID) {
				return fmt.Errorf("goir: %s ResultSlot[%d] has invalid ValueID %s", f.Sym(), ri, slotID)
			}
			sv := f.Value(slotID)
			if sv.BlockID() != 0 {
				return fmt.Errorf("goir: %s ResultSlot[%d] %s must reside in entry block b0", f.Sym(), ri, slotID)
			}
			if sv.Type().Kind() != TypePointer || !typesIdentical(sv.Type().Elem(), sig.Result(ri)) {
				return fmt.Errorf("goir: %s ResultSlot[%d] %s type %s does not match *(%s)", f.Sym(), ri, slotID, sv.Type(), sig.Result(ri))
			}
			allocV := sv
			if allocV.Op() == OpSelectN && allocV.NumArgs() == 1 && allocV.AuxInt() == 0 {
				allocV = allocV.Arg(0)
			}
			if allocV.BlockID() != 0 || (allocV.Op() != OpAlloc && allocV.Op() != OpHeapAlloc) {
				return fmt.Errorf("goir: %s ResultSlot[%d] %s must reference an entry-block OpAlloc or OpHeapAlloc", f.Sym(), ri, slotID)
			}
		}
	}

	for si, sc := range r.scopes {
		if sc.Parent < 0 || int(sc.Parent) > si {
			return fmt.Errorf("goir: %s lexical scope %d has invalid parent %d", f.Sym(), si+1, sc.Parent)
		}
	}
	for ii, inl := range r.inlSites {
		if inl.CallScope < 0 || int(inl.CallScope) > len(r.scopes) {
			return fmt.Errorf("goir: %s inlSite[%d] CallScope %d out of range [0,%d]", f.Sym(), ii, inl.CallScope, len(r.scopes))
		}
		if inl.Parent >= 0 && inl.CallScope != 0 {
			return fmt.Errorf("goir: %s non-root inlSite[%d] has non-zero CallScope %d", f.Sym(), ii, inl.CallScope)
		}
	}
	for vi, vd := range r.vars {
		if vd.Scope < 0 || int(vd.Scope) > len(r.scopes) {
			return fmt.Errorf("goir: %s var[%d] %q scope %d out of range [0,%d]", f.Sym(), vi, vd.Name, vd.Scope, len(r.scopes))
		}
		for ui, u := range vd.Updates {
			if !validVal(u.ValueID) {
				return fmt.Errorf("goir: %s var[%d] %q update[%d] invalid ValueID %s", f.Sym(), vi, vd.Name, ui, u.ValueID)
			}
			if u.AtBlockEnd {
				if u.AnchorID != ssa.NoValue || uint64(u.AnchorBlk) >= uint64(len(r.blocks)) {
					return fmt.Errorf("goir: %s var[%d] %q update[%d] invalid block-end anchor (%s, %s)", f.Sym(), vi, vd.Name, ui, u.AnchorID, u.AnchorBlk)
				}
			} else if !validVal(u.AnchorID) {
				return fmt.Errorf("goir: %s var[%d] %q update[%d] invalid AnchorID %s", f.Sym(), vi, vd.Name, ui, u.AnchorID)
			}
			if u.Scope < 0 || int(u.Scope) > len(r.scopes) {
				return fmt.Errorf("goir: %s var[%d] %q update[%d] scope %d out of range [0,%d]", f.Sym(), vi, vd.Name, ui, u.Scope, len(r.scopes))
			}
		}
	}
	for bi := range r.blocks {
		b := &r.blocks[bi]
		bid := ssa.BlockID(bi)
		if b.termScope < 0 || int(b.termScope) > len(r.scopes) {
			return fmt.Errorf("goir: %s %s termScope %d out of range [0,%d]", f.Sym(), bid, b.termScope, len(r.scopes))
		}

		// Verify exact bidirectional Edge cross-links (cmd/compile/internal/ssa/check.go).
		for i, pe := range b.preds {
			if uint64(pe.b) >= uint64(len(r.blocks)) || pe.i < 0 || int(pe.i) >= len(r.blocks[pe.b].succs) {
				return fmt.Errorf("goir: %s %s pred[%d] edge %s out of range", f.Sym(), bid, i, pe)
			}
			if se := r.blocks[pe.b].succs[pe.i]; se.b != bid || int(se.i) != i {
				return fmt.Errorf("goir: %s %s pred/succ not crosslinked (%d:%s vs %d:%s)", f.Sym(), bid, i, pe, se.i, se.b)
			}
		}
		for i, se := range b.succs {
			if uint64(se.b) >= uint64(len(r.blocks)) || se.i < 0 || int(se.i) >= len(r.blocks[se.b].preds) {
				return fmt.Errorf("goir: %s %s succ[%d] edge %s out of range", f.Sym(), bid, i, se)
			}
			if pe := r.blocks[se.b].preds[se.i]; pe.b != bid || int(pe.i) != i {
				return fmt.Errorf("goir: %s %s succ/pred not crosslinked (%d:%s vs %d:%s)", f.Sym(), bid, i, se, pe.i, pe.b)
			}
		}

		for ci, ctrl := range b.controls {
			if !validVal(ctrl) {
				return fmt.Errorf("goir: %s %s control[%d] has invalid ValueID %s", f.Sym(), bid, ci, ctrl)
			}
		}

		switch b.kind {
		case BlockPlain:
			if len(b.controls) != 0 || len(b.succs) != 1 || len(b.swCases) != 0 {
				return fmt.Errorf("goir: %s %s BlockPlain invalid shape", f.Sym(), bid)
			}
		case BlockIf:
			if len(b.controls) != 1 || len(b.succs) != 2 || len(b.swCases) != 0 {
				return fmt.Errorf("goir: %s %s BlockIf invalid shape", f.Sym(), bid)
			}
			if f.Value(b.controls[0]).Type().Kind() != TypeBool {
				return fmt.Errorf("goir: %s %s BlockIf cond must be bool", f.Sym(), bid)
			}
		case BlockSwitch:
			if len(b.controls) != 1 || len(b.succs) != 1+len(b.swCases) {
				return fmt.Errorf("goir: %s %s BlockSwitch invalid shape", f.Sym(), bid)
			}
			if !isIntKind(f.Value(b.controls[0]).Type().Kind()) {
				return fmt.Errorf("goir: %s %s BlockSwitch tag must be integer", f.Sym(), bid)
			}
		case BlockRet:
			if len(b.succs) != 0 || len(b.swCases) != 0 || len(b.controls) != sig.NumResults() {
				return fmt.Errorf("goir: %s %s BlockRet invalid return count (%d vs %d)", f.Sym(), bid, len(b.controls), sig.NumResults())
			}
			for i, rv := range b.controls {
				if !typesIdentical(f.Value(rv).Type(), sig.Result(i)) {
					return fmt.Errorf("goir: %s %s BlockRet result %d type mismatch", f.Sym(), bid, i)
				}
			}
		case BlockExit:
			if len(b.controls) != 1 || len(b.succs) != 0 || len(b.swCases) != 0 {
				return fmt.Errorf("goir: %s %s BlockExit invalid shape", f.Sym(), bid)
			}
		case BlockUnreachable:
			if len(b.controls) != 0 || len(b.succs) != 0 || len(b.swCases) != 0 {
				return fmt.Errorf("goir: %s %s BlockUnreachable invalid shape", f.Sym(), bid)
			}
		default:
			return fmt.Errorf("goir: %s %s missing or invalid BlockKind (%s)", f.Sym(), bid, b.kind)
		}

		for _, vid := range b.values {
			if !validVal(vid) {
				return fmt.Errorf("goir: %s %s contains invalid ValueID %s", f.Sym(), bid, vid)
			}
			vd := &r.values[vid]
			if vd.scope < 0 || int(vd.scope) > len(r.scopes) {
				return fmt.Errorf("goir: %s %s %s scope %d out of range [0,%d]", f.Sym(), bid, vid, vd.scope, len(r.scopes))
			}
			if uint64(vd.argOff)+uint64(vd.argLen) > uint64(len(r.args)) {
				return fmt.Errorf("goir: %s %s %s operand slice out of range", f.Sym(), bid, vid)
			}
			if vd.mem != ssa.NoValue && !validVal(vd.mem) {
				return fmt.Errorf("goir: %s %s %s mem arg has invalid ValueID %s", f.Sym(), bid, vid, vd.mem)
			}
			v := Value{fn: r, id: vid}
			for k := range v.NumArgs() {
				if arg := v.ArgID(k); !validVal(arg) {
					return fmt.Errorf("goir: %s %s %s arg[%d] has invalid ValueID %s", f.Sym(), bid, vid, k, arg)
				}
			}
			switch vd.op {
			case OpInitMem:
				if bi != 0 {
					return fmt.Errorf("goir: %s %s OpInitMem must reside in entry block b0", f.Sym(), vid)
				}
				if !v.IsMemory() {
					return fmt.Errorf("goir: %s %s OpInitMem must have type mem", f.Sym(), vid)
				}
			case OpParam:
				if bi != 0 {
					return fmt.Errorf("goir: %s %s OpParam must reside in entry block b0", f.Sym(), vid)
				}
				if vd.auxInt < 0 || vd.auxInt >= int64(sig.NumParams()) {
					return fmt.Errorf("goir: %s %s OpParam index %d out of range [0, %d)", f.Sym(), vid, vd.auxInt, sig.NumParams())
				}
				if vd.auxInt < 64 {
					bit := uint64(1) << uint(vd.auxInt)
					if seenParamMask&bit != 0 {
						return fmt.Errorf("goir: %s duplicate OpParam index %d", f.Sym(), vd.auxInt)
					}
					seenParamMask |= bit
				} else {
					if seenParamIdx == nil {
						seenParamIdx = make(map[int64]bool)
					}
					if seenParamIdx[vd.auxInt] {
						return fmt.Errorf("goir: %s duplicate OpParam index %d", f.Sym(), vd.auxInt)
					}
					seenParamIdx[vd.auxInt] = true
				}
				if !typesIdentical(v.Type(), sig.Param(int(vd.auxInt))) {
					return fmt.Errorf("goir: %s %s OpParam[%d] type mismatch", f.Sym(), vid, vd.auxInt)
				}
			case OpPhi:
				if v.NumArgs() != len(b.preds) {
					return fmt.Errorf("goir: %s %s OpPhi arg count %d != preds %d", f.Sym(), vid, v.NumArgs(), len(b.preds))
				}
				for k := range v.NumArgs() {
					if !typesIdentical(v.Arg(k).Type(), v.Type()) {
						return fmt.Errorf("goir: %s %s OpPhi arg %d type mismatch", f.Sym(), vid, k)
					}
				}
			case OpSelectN:
				if v.MemoryArg() != ssa.NoValue || v.NumArgs() != 1 {
					return fmt.Errorf("goir: %s %s OpSelectN must be pure with 1 arg", f.Sym(), vid)
				}
				srcT := v.Arg(0).Type()
				switch {
				case srcT.IsTuple():
					if vd.auxInt < 0 || vd.auxInt >= int64(srcT.NumTupleElems()) {
						return fmt.Errorf("goir: %s %s OpSelectN index %d out of range [0, %d)", f.Sym(), vid, vd.auxInt, srcT.NumTupleElems())
					}
					if !typesIdentical(v.Type(), srcT.TupleElem(int(vd.auxInt))) {
						return fmt.Errorf("goir: %s %s OpSelectN[%d] type mismatch", f.Sym(), vid, vd.auxInt)
					}
				case srcT.Kind() == TypeStruct:
					if vd.auxInt < 0 || vd.auxInt >= int64(srcT.NumFields()) {
						return fmt.Errorf("goir: %s %s OpSelectN field %d out of range [0, %d)", f.Sym(), vid, vd.auxInt, srcT.NumFields())
					}
					if !typesIdentical(v.Type(), srcT.pkg.Type(srcT.Field(int(vd.auxInt)).TypeID)) {
						return fmt.Errorf("goir: %s %s OpSelectN[%d] field type mismatch", f.Sym(), vid, vd.auxInt)
					}
				default:
					return fmt.Errorf("goir: %s %s OpSelectN arg has type %s, want tuple or struct", f.Sym(), vid, srcT)
				}
			}
			if vd.flags&FlagDStackSlot != 0 {
				var slotIdx int
				switch vd.op {
				case OpMakeClosure:
					if v.NumArgs() < 2 {
						return fmt.Errorf("goir: %s %s FlagDStackSlot OpMakeClosure has %d args, want >= 2", f.Sym(), vid, v.NumArgs())
					}
					slotIdx = v.NumArgs() - 1
				case OpMakeIface, OpConvert:
					if v.NumArgs() != 2 {
						return fmt.Errorf("goir: %s %s FlagDStackSlot %s has %d args, want 2", f.Sym(), vid, vd.op, v.NumArgs())
					}
					slotIdx = 1
				case OpSliceMake:
					if v.NumArgs() != 3 {
						return fmt.Errorf("goir: %s %s FlagDStackSlot OpSliceMake has %d args, want 3", f.Sym(), vid, v.NumArgs())
					}
					slotIdx = 0
				default:
					return fmt.Errorf("goir: %s %s FlagDStackSlot is invalid on %s", f.Sym(), vid, vd.op)
				}
				sk := v.Arg(slotIdx).Type().Kind()
				if sk != TypeUnsafePtr && sk != TypePointer {
					return fmt.Errorf("goir: %s %s FlagDStackSlot %s slot arg[%d] has non-pointer type %s",
						f.Sym(), vid, vd.op, slotIdx, v.Arg(slotIdx).Type())
				}
			}
		}
	}

	if !checkDominance {
		blocks, err := ssa.VerifyStructure(f)
		if err != nil {
			return err
		}
		return memCheck(f, blocks)
	}

	// Reuse an already-cached DomTree if present, but do NOT eagerly populate
	// domCache during Package.Verify() so functions never queried by downstream
	// passes do not retain a permanent *ssa.DomTree on their funcData record.
	var dt *ssa.DomTree
	if f.rec.committed {
		dt = f.rec.cachedDomTree()
	}
	if dt == nil {
		if domCache != nil {
			domCache.Reset()
			dt = ssa.BuildDomTreeWithCache(f, domCache)
		} else {
			dt = ssa.BuildDomTree(f)
		}
	}
	if err := dt.VerifySSA(f); err != nil {
		return err
	}
	return memCheck(f, dt.RPO())
}

type memStateKind uint8

const (
	memUnknown memStateKind = iota
	memNone
	memKnown
	memConflict
)

type memState struct {
	kind memStateKind
	val  ssa.ValueID
}

func joinMemState(a, b memState) memState {
	if a.kind == memUnknown {
		return b
	}
	if b.kind == memUnknown {
		return a
	}
	if a.kind == memConflict || b.kind == memConflict {
		return memState{kind: memConflict}
	}
	if a.kind == b.kind && a.val == b.val {
		return a
	}
	return memState{kind: memConflict}
}

// memCheck enforces single-live-memory-state linearity along every reachable CFG
// path (mirroring cmd/compile/internal/ssa/check.go:memCheck).
// The fixed point needs every reachable block with the entry first, but
// does not require reverse postorder or a dominator tree.
func memCheck(f Func, blocks []ssa.BlockID) error {
	r := f.rec
	nBlocks := len(r.blocks)
	reachable := make([]bool, nBlocks)
	for _, b := range blocks {
		reachable[b] = true
	}

	blockMemPhi := make([]ssa.ValueID, nBlocks)
	localLastMem := make([]ssa.ValueID, nBlocks)
	seenInitMem := false

	// Pass 1: Structural uniqueness and final locally-defined memory value per block.
	for _, b := range blocks {
		bd := &r.blocks[b]
		for _, vid := range bd.values {
			vd := &r.values[vid]
			v := Value{fn: r, id: vid}
			switch vd.op {
			case OpInitMem:
				if b != 0 {
					return fmt.Errorf("goir: %s %s OpInitMem must reside in entry block b0", f.Sym(), vid)
				}
				if seenInitMem {
					return fmt.Errorf("goir: %s duplicate OpInitMem %s", f.Sym(), vid)
				}
				seenInitMem = true
				localLastMem[b] = vid
			case OpPhi:
				if v.IsMemory() {
					if blockMemPhi[b] != ssa.NoValue {
						return fmt.Errorf("goir: %s %s has multiple memory OpPhi nodes (%s and %s)", f.Sym(), b, blockMemPhi[b], vid)
					}
					blockMemPhi[b] = vid
					localLastMem[b] = vid
				}
			default:
				if v.IsMemory() {
					localLastMem[b] = vid
				}
			}
		}
	}

	// Pass 2: Forward dataflow fixed point for block-entry and block-exit memory states.
	inMem := make([]memState, nBlocks)
	outMem := make([]memState, nBlocks)
	inMem[0] = memState{kind: memNone}
	if localLastMem[0] != ssa.NoValue {
		outMem[0] = memState{kind: memKnown, val: localLastMem[0]}
	} else {
		outMem[0] = memState{kind: memNone}
	}
	for _, b := range blocks[1:] {
		if blockMemPhi[b] != ssa.NoValue {
			inMem[b] = memState{kind: memKnown, val: blockMemPhi[b]}
			outMem[b] = memState{kind: memKnown, val: localLastMem[b]}
		}
	}

	changed := true
	for changed {
		changed = false
		for _, b := range blocks[1:] {
			if blockMemPhi[b] != ssa.NoValue {
				continue
			}
			bd := &r.blocks[b]
			joined := memState{kind: memUnknown}
			for _, pe := range bd.preds {
				if !reachable[pe.b] {
					continue
				}
				joined = joinMemState(joined, outMem[pe.b])
			}
			if joined != inMem[b] {
				inMem[b] = joined
				changed = true
			}
			nextOut := joined
			if localLastMem[b] != ssa.NoValue {
				nextOut = memState{kind: memKnown, val: localLastMem[b]}
			}
			if nextOut != outMem[b] {
				outMem[b] = nextOut
				changed = true
			}
		}
	}

	// Pass 3: Verify every memory-Phi incoming edge and every in-block memory transition.
	for _, b := range blocks {
		bd := &r.blocks[b]
		if phiID := blockMemPhi[b]; phiID != ssa.NoValue {
			phiVal := f.Value(phiID)
			for k, pe := range bd.preds {
				if !reachable[pe.b] {
					continue
				}
				arg := phiVal.ArgID(k)
				if outMem[pe.b].kind != memKnown || outMem[pe.b].val != arg {
					return fmt.Errorf("goir: %s %s memory OpPhi %s pred[%d]=%s uses stale mem %s, want predecessor final mem %s",
						f.Sym(), b, phiID, k, pe.b, arg, outMem[pe.b].val)
				}
			}
		}

		cur := inMem[b]
		pendingTupleCall := ssa.NoValue
		for _, vid := range bd.values {
			vd := &r.values[vid]
			v := Value{fn: r, id: vid}

			if vd.op == OpInitMem {
				if cur.kind != memNone || pendingTupleCall != ssa.NoValue {
					return fmt.Errorf("goir: %s %s OpInitMem %s must precede all memory operations", f.Sym(), b, vid)
				}
				cur = memState{kind: memKnown, val: vid}
				continue
			}
			if vd.op == OpPhi {
				continue
			}

			if vd.op == OpSelectN && v.IsMemory() {
				srcID := v.ArgID(0)
				srcT := f.Value(srcID).Type()
				if pendingTupleCall == ssa.NoValue || srcID != pendingTupleCall || vd.auxInt != int64(srcT.NumTupleElems()-1) {
					return fmt.Errorf("goir: %s %s OpSelectN %s extracts stale or duplicate mem from %s", f.Sym(), b, vid, srcID)
				}
				cur = memState{kind: memKnown, val: vid}
				pendingTupleCall = ssa.NoValue
				continue
			}

			if vd.mem != ssa.NoValue {
				if pendingTupleCall != ssa.NoValue {
					return fmt.Errorf("goir: %s %s %s consumes memory %s before extracting mem from pending call %s",
						f.Sym(), b, vid, vd.mem, pendingTupleCall)
				}
				if cur.kind != memKnown || cur.val != vd.mem {
					return fmt.Errorf("goir: %s %s %s consumes stale memory %s (live memory is %s)",
						f.Sym(), b, vid, vd.mem, cur.val)
				}
			}

			if IsTupleWithTrailingMem(v.Type()) {
				if vd.mem == ssa.NoValue {
					return fmt.Errorf("goir: %s %s tuple-mem op %s missing incoming TypeMem", f.Sym(), b, vid)
				}
				pendingTupleCall = vid
				cur = memState{kind: memConflict}
			} else if v.IsMemory() {
				if vd.mem == ssa.NoValue {
					return fmt.Errorf("goir: %s %s memory-producing op %s missing incoming TypeMem", f.Sym(), b, vid)
				}
				cur = memState{kind: memKnown, val: vid}
			}
		}

		if pendingTupleCall != ssa.NoValue {
			return fmt.Errorf("goir: %s %s dropped post-call TypeMem projection of %s", f.Sym(), b, pendingTupleCall)
		}
	}
	return nil
}
