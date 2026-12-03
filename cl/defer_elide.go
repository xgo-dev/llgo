/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package cl

import (
	"go/constant"
	"go/token"
	"go/types"

	llssa "github.com/xgo-dev/llgo/ssa"
	"golang.org/x/tools/go/ssa"
)

// canElideDeferSetjmp reports whether f can lower its defers inline without
// registering a runtime.Defer frame or calling sigsetjmp.
//
// Soundness proof (fail-closed):
//  1. No deferred call in f may recover (and no explicit/loop defer stack exists).
//  2. At most one defer can be active on any execution path (so even if that
//     single deferred call itself panics during RunDefers, no earlier defer in
//     f needs to run; unwinding directly to the caller's defer chain is exact).
//  3. Every instruction reachable after any *ssa.Defer and before *ssa.RunDefers
//     (or *ssa.Return) is statically provably panic-free.
func (p *context) canElideDeferSetjmp(f *ssa.Function) bool {
	if f == nil || f.Recover == nil || len(f.Blocks) == 0 || p.functionHasExplicitStackDeferInAnon(f) {
		return false
	}

	type deferSite struct {
		blk   *ssa.BasicBlock
		index int
	}
	var sites []deferSite

	for _, blk := range f.Blocks {
		if blk.Index != 0 && blk.Idom() == nil {
			continue
		}
		for idx, instr := range blk.Instrs {
			switch v := instr.(type) {
			case *ssa.Defer:
				if v.DeferStack != nil {
					return false
				}
				if p.blkInfos[blk.Index].Kind == llssa.DeferInLoop {
					return false
				}
				if v.Call.Method != nil || p.callMayRecover(v.Call.Value) {
					return false
				}
				sites = append(sites, deferSite{blk: blk, index: idx})
			case *ssa.Call:
				if p.rangeFuncCallNeedsDeferDrain(&v.Call) {
					return false
				}
				if bi, ok := v.Call.Value.(*ssa.Builtin); ok && bi.Name() == "ssa:deferstack" {
					return false
				}
			}
		}
	}
	if len(sites) == 0 {
		return false
	}
	maxBits := p.prog.PointerSize() * 8
	if maxBits > 64 {
		maxBits = 64
	}
	if len(sites) >= maxBits {
		return false
	}

	// Walk all CFG paths reachable strictly after any *ssa.Defer up to
	// *ssa.RunDefers or *ssa.Return:
	//   - encountering any *ssa.Defer means 2+ defers could be active on one
	//     path (reject, because a panic in defer #2 must still run defer #1);
	//   - every other instruction must be provably panic-free.
	visited := make([]bool, len(f.Blocks))
	queue := make([]*ssa.BasicBlock, 0, len(f.Blocks))
	checkRange := func(blk *ssa.BasicBlock, start int) (stopped bool, ok bool) {
		for _, instr := range blk.Instrs[start:] {
			switch instr.(type) {
			case *ssa.Defer:
				return false, false
			case *ssa.RunDefers, *ssa.Return:
				return true, true
			default:
				if !p.isProvablyPanicFreeAfterDefer(instr) {
					return false, false
				}
			}
		}
		return false, true
	}

	for _, s := range sites {
		stopped, ok := checkRange(s.blk, s.index+1)
		if !ok {
			return false
		}
		if !stopped {
			for _, succ := range s.blk.Succs {
				if !visited[succ.Index] {
					visited[succ.Index] = true
					queue = append(queue, succ)
				}
			}
		}
	}

	for head := 0; head < len(queue); head++ {
		blk := queue[head]
		stopped, ok := checkRange(blk, 0)
		if !ok {
			return false
		}
		if !stopped {
			for _, succ := range blk.Succs {
				if !visited[succ.Index] {
					visited[succ.Index] = true
					queue = append(queue, succ)
				}
			}
		}
	}
	return true
}

func (p *context) isProvablyPanicFreeAfterDefer(instr ssa.Instruction) bool {
	switch v := instr.(type) {
	case *ssa.Alloc, *ssa.Phi, *ssa.Jump, *ssa.If, *ssa.DebugRef,
		*ssa.Field, *ssa.Extract, *ssa.ChangeType,
		*ssa.ChangeInterface:
		return true
	case *ssa.MakeInterface:
		// Lowering elides large non-pointer *ssa.UnOp loads and defers the
		// pointer dereference/nil-check to MakeInterfaceFromPtr here.
		if load, ok := v.X.(*ssa.UnOp); ok && load.Op == token.MUL &&
			p.classifyUnOpDeref(load) == unOpDerefElideLargeMakeInterface {
			return p.isProvablyNonNilAt(load.X, v)
		}
		return true
	case *ssa.UnOp:
		switch v.Op {
		case token.SUB, token.XOR, token.NOT:
			return true
		case token.MUL:
			return p.isProvablyNonNilAt(v.X, v)
		default:
			return false
		}
	case *ssa.Store:
		return p.isProvablyNonNilAt(v.Addr, v)
	case *ssa.FieldAddr:
		return p.isProvablyNonNilAt(v.X, v)
	case *ssa.BinOp:
		if !isProvablyPanicFreeBinOp(v) {
			return false
		}
		if v.Op == token.EQL || v.Op == token.NEQ {
			// Array/struct compare elision skips the *ssa.UnOp load and reads
			// the pointer at this comparison instead.
			for _, side := range []ssa.Value{v.X, v.Y} {
				if load, ok := side.(*ssa.UnOp); ok && load.Op == token.MUL &&
					p.classifyUnOpDeref(load) == unOpDerefElideCompare {
					if !p.isProvablyNonNilAt(load.X, v) {
						return false
					}
				}
			}
		}
		return true
	case *ssa.Convert:
		return isProvablyPanicFreeConvert(v)
	case *ssa.TypeAssert:
		return v.CommaOk
	case *ssa.MakeClosure:
		if v.Pos().IsValid() && p.options.ReceiverNilChecks != nil {
			if _, hasCheck := p.options.ReceiverNilChecks.values[v.Pos()]; hasCheck {
				return false
			}
		}
		return true
	case *ssa.Index:
		arr, ok := types.Unalias(v.X.Type()).Underlying().(*types.Array)
		return ok && isConstInArrayRange(v.Index, arr.Len())
	case *ssa.IndexAddr:
		ptr, ok := types.Unalias(v.X.Type()).Underlying().(*types.Pointer)
		if !ok {
			return false
		}
		arr, ok := types.Unalias(ptr.Elem()).Underlying().(*types.Array)
		return ok && isConstInArrayRange(v.Index, arr.Len()) && p.isProvablyNonNilAt(v.X, v)
	case *ssa.Lookup:
		m, ok := types.Unalias(v.X.Type()).Underlying().(*types.Map)
		return ok && isStaticallyComparableWithoutPanic(m.Key())
	case *ssa.Call:
		if v.Call.IsInvoke() {
			return false
		}
		bi, ok := v.Call.Value.(*ssa.Builtin)
		if !ok {
			return false
		}
		switch bi.Name() {
		case "len", "cap", "min", "max", "real", "imag", "complex":
			return true
		default:
			return false
		}
	default:
		return false
	}
}

func isProvablyPanicFreeBinOp(v *ssa.BinOp) bool {
	if v == nil || v.X == nil || v.Y == nil {
		return false
	}
	if isStringAdd(v) {
		return false
	}
	switch v.Op {
	case token.ADD, token.SUB, token.MUL:
		basic, ok := types.Unalias(v.X.Type()).Underlying().(*types.Basic)
		return ok && basic.Info()&(types.IsInteger|types.IsFloat|types.IsComplex) != 0
	case token.AND, token.OR, token.XOR, token.AND_NOT:
		basic, ok := types.Unalias(v.X.Type()).Underlying().(*types.Basic)
		return ok && basic.Info()&types.IsInteger != 0
	case token.QUO, token.REM:
		basic, ok := types.Unalias(v.X.Type()).Underlying().(*types.Basic)
		if !ok {
			return false
		}
		if basic.Info()&(types.IsFloat|types.IsComplex) != 0 {
			return v.Op == token.QUO
		}
		if basic.Info()&types.IsInteger == 0 {
			return false
		}
		c, ok := v.Y.(*ssa.Const)
		if !ok || c.Value == nil {
			return false
		}
		return constant.Sign(c.Value) != 0
	case token.SHL, token.SHR:
		xBasic, ok := types.Unalias(v.X.Type()).Underlying().(*types.Basic)
		if !ok || xBasic.Info()&types.IsInteger == 0 {
			return false
		}
		yBasic, ok := types.Unalias(v.Y.Type()).Underlying().(*types.Basic)
		if !ok || yBasic.Info()&types.IsInteger == 0 {
			return false
		}
		if yBasic.Info()&types.IsUnsigned != 0 {
			return true
		}
		c, ok := v.Y.(*ssa.Const)
		return ok && c.Value != nil && constant.Sign(c.Value) >= 0
	case token.EQL, token.NEQ:
		return isStaticallyComparableWithoutPanic(v.X.Type()) && isStaticallyComparableWithoutPanic(v.Y.Type())
	case token.LSS, token.LEQ, token.GTR, token.GEQ:
		basic, ok := types.Unalias(v.X.Type()).Underlying().(*types.Basic)
		return ok && basic.Info()&types.IsOrdered != 0
	default:
		return false
	}
}

func isProvablyPanicFreeConvert(v *ssa.Convert) bool {
	if v == nil || v.X == nil || v.X.Type() == nil || v.Type() == nil {
		return false
	}
	isScalarOrPtr := func(t types.Type) bool {
		switch u := types.Unalias(t).Underlying().(type) {
		case *types.Basic:
			return u.Info()&(types.IsBoolean|types.IsInteger|types.IsFloat|types.IsComplex) != 0 || u.Kind() == types.UnsafePointer
		case *types.Pointer:
			return true
		default:
			return false
		}
	}
	return isScalarOrPtr(v.X.Type()) && isScalarOrPtr(v.Type())
}

func isConstInArrayRange(idx ssa.Value, arrLen int64) bool {
	c, ok := idx.(*ssa.Const)
	if !ok || c.Value == nil || c.Value.Kind() != constant.Int {
		return false
	}
	n, ok := constant.Int64Val(c.Value)
	return ok && n >= 0 && n < arrLen
}

// isStaticallyComparableWithoutPanic reports whether comparing values of type t
// (or hashing them as map keys) can never dynamically panic on uncomparable
// interface values.
func isStaticallyComparableWithoutPanic(t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := types.Unalias(t).Underlying().(type) {
	case *types.Basic:
		return u.Kind() != types.Invalid
	case *types.Pointer, *types.Chan:
		return true
	case *types.Array:
		return isStaticallyComparableWithoutPanic(u.Elem())
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if !isStaticallyComparableWithoutPanic(u.Field(i).Type()) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func (p *context) isProvablyNonNilAt(v ssa.Value, at ssa.Instruction) bool {
	if v == nil {
		return false
	}
	if isKnownNonNilAddr(v) || isWrapNilCheckCall(v) {
		return true
	}
	if fa, ok := v.(*ssa.FieldAddr); ok {
		return p.isProvablyNonNilAt(fa.X, at)
	}
	if at == nil || at.Block() == nil {
		return false
	}
	// Walk dominators of at.Block() looking for a dominating non-nil branch
	// guard, dereference, or checked pointer-method receiver.
	for cur := at.Block(); cur != nil; cur = cur.Idom() {
		limit := len(cur.Instrs)
		if cur == at.Block() {
			for i, ins := range cur.Instrs {
				if ins == at {
					limit = i
					break
				}
			}
		}
		for _, ins := range cur.Instrs[:limit] {
			if p.instrProvesNonNil(ins, v) {
				return true
			}
		}
		if len(cur.Preds) == 1 {
			pred := cur.Preds[0]
			if n := len(pred.Instrs); n > 0 {
				if condBr, ok := pred.Instrs[n-1].(*ssa.If); ok && branchProvesNonNil(condBr, pred, cur, v) {
					return true
				}
			}
		}
	}
	return false
}

func (p *context) instrProvesNonNil(ins ssa.Instruction, target ssa.Value) bool {
	if _, skipped := p.staticInitInstrs[ins]; skipped {
		return false
	}
	switch v := ins.(type) {
	case *ssa.UnOp:
		return p.unOpProvesNonNil(v, target)
	case *ssa.Store:
		return p.storeProvesNonNil(v, target)
	case *ssa.Call:
		return p.callChecksReceiverNonNil(&v.Call, target)
	case *ssa.Defer:
		return p.callChecksReceiverNonNil(&v.Call, target)
	}
	return false
}

func (p *context) unOpProvesNonNil(v *ssa.UnOp, target ssa.Value) bool {
	if v == nil || v.Op != token.MUL {
		return false
	}
	switch p.classifyUnOpDeref(v) {
	case unOpDerefChecked:
		return addrDereferencesBase(v.X, target)
	case unOpDerefUnusedAssert:
		if skipUnusedArrayDeref(v) {
			// Effectful unused array deref emits AssertNilDeref(v.X) only.
			return v.X == target
		}
		return addrDereferencesBase(v.X, target)
	case unOpDerefLoad:
		typ := p.type_(v.Type(), llssa.GoDecl)
		if typ.RawType() != nil && p.isZeroSizedValue(typ) {
			if p.needsRecoverableNilGuard(v.X) {
				return addrDereferencesBase(v.X, target)
			}
			// Zero-sized loads without a recoverable nil guard only emit
			// emitNilDerefBaseCheck on pointer FieldAddr bases, not on v.X itself.
			if fa, ok := v.X.(*ssa.FieldAddr); ok {
				return addrDereferencesBase(fa.X, target)
			}
			return false
		}
		return addrDereferencesBase(v.X, target)
	default:
		// unOpDerefUnusedSkip, unOpDerefElideCompare, unOpDerefElideLargeMakeInterface,
		// unOpDerefSkipDirectFreeVar, and unOpDerefTrampoline emit no nil check at v.
		return false
	}
}

func (p *context) storeProvesNonNil(v *ssa.Store, target ssa.Value) bool {
	if p.storeSkipsDeref(v) {
		return false
	}
	if v.Val != nil && v.Val.Type() != nil {
		typ := p.type_(v.Val.Type(), llssa.GoDecl)
		if typ.RawType() != nil && p.isZeroSizedValue(typ) && !p.needsRecoverableNilGuard(v.Addr) {
			return false
		}
	}
	return addrDereferencesBase(v.Addr, target)
}

func addrDereferencesBase(addr, target ssa.Value) bool {
	for cur := addr; cur != nil; {
		if cur == target {
			return true
		}
		if fa, ok := cur.(*ssa.FieldAddr); ok {
			cur = fa.X
			continue
		}
		return false
	}
	return false
}

func (p *context) callChecksReceiverNonNil(call *ssa.CallCommon, target ssa.Value) bool {
	check, ok := p.methodCallReceiverNilCheck(call)
	if !ok {
		return false
	}
	recv := call.Args[0]
	if !p.addressedReceiverNeedsCheck(recv, check) {
		return false
	}
	if check.address && recv == target {
		return true
	}
	if fa, ok := recv.(*ssa.FieldAddr); ok {
		return addrDereferencesBase(fa.X, target)
	}
	return false
}

func branchProvesNonNil(br *ssa.If, pred, succ *ssa.BasicBlock, target ssa.Value) bool {
	bin, ok := br.Cond.(*ssa.BinOp)
	if !ok || (bin.Op != token.EQL && bin.Op != token.NEQ) {
		return false
	}
	matches := (bin.X == target && isNilSSAConst(bin.Y)) || (bin.Y == target && isNilSSAConst(bin.X))
	if !matches {
		return false
	}
	if bin.Op == token.NEQ {
		return len(pred.Succs) > 0 && pred.Succs[0] == succ
	}
	return len(pred.Succs) > 1 && pred.Succs[1] == succ
}

func isNilSSAConst(v ssa.Value) bool {
	c, ok := v.(*ssa.Const)
	return ok && c.IsNil()
}
