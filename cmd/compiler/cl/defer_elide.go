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
	"github.com/xgo-dev/llgo/types"
	"go/constant"
	"go/token"

	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/ssaopt"
	"github.com/xgo-dev/llgo/ssa"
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
				if p.blkInfos[blk.Index].Kind == llvmgen.DeferInLoop {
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
	if len(sites) == 0 || len(sites) > p.prog.MaxDeferBits() {
		return false
	}

	// Walk all CFG paths reachable strictly after any *ssa.Defer up to
	// *ssa.RunDefers or *ssa.Return:
	//   - encountering any *ssa.Defer means 2+ defers could be active on one
	//     path (reject, because a panic in defer #2 must still run defer #1);
	//   - every other instruction must be provably panic-free.
	visited := make([]bool, len(f.Blocks))
	queue := make([]*ssa.BasicBlock, 0, len(f.Blocks))
	type instructionRange struct{ start, end int }
	ranges := make([]instructionRange, len(f.Blocks))
	proofBlocks := make([]bool, len(f.Blocks))
	recordRange := func(blk *ssa.BasicBlock, start int) (stopped bool, ok bool) {
		end := len(blk.Instrs)
		for i, instr := range blk.Instrs[start:] {
			switch instr.(type) {
			case *ssa.Defer:
				return false, false
			case *ssa.RunDefers, *ssa.Return:
				end = start + i
				stopped = true
			}
			if stopped {
				break
			}
		}
		if end > start {
			ranges[blk.Index] = instructionRange{start, end}
			for dom := blk; dom != nil && !proofBlocks[dom.Index]; dom = dom.Idom() {
				proofBlocks[dom.Index] = true
			}
		}
		return stopped, true
	}

	for _, s := range sites {
		stopped, ok := recordRange(s.blk, s.index+1)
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
		stopped, ok := recordRange(blk, 0)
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
	// Track proofs in dominance order. Each block and instruction is read at
	// most once here. Discard the proofs introduced in a block before visiting
	// a sibling so a check from only one branch cannot justify an elision.
	facts := make(deferNilFacts)
	var recorded []ssa.Value
	add := func(v ssa.Value) {
		if v != nil && !facts[v] {
			facts[v] = true
			recorded = append(recorded, v)
		}
	}
	var verify func(*ssa.BasicBlock) bool
	verify = func(blk *ssa.BasicBlock) bool {
		if !proofBlocks[blk.Index] {
			return true
		}
		saved := len(recorded)
		add(nonNilBranchValue(blk))
		check := ranges[blk.Index]
		for i, instr := range blk.Instrs {
			if i >= check.start && i < check.end && !p.isProvablyPanicFreeAfterDefer(instr, facts) {
				return false
			}
			add(p.nonNilValueProvenBy(instr))
		}
		for _, child := range blk.Dominees() {
			if !verify(child) {
				return false
			}
		}
		for _, v := range recorded[saved:] {
			delete(facts, v)
		}
		recorded = recorded[:saved]
		return true
	}
	return verify(f.Blocks[0])
}

func (p *context) isProvablyPanicFreeAfterDefer(instr ssa.Instruction, facts deferNilFacts) bool {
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
			return ssaopt.IsKnownNonNilAddr(load.X)
		}
		return true
	case *ssa.UnOp:
		switch v.Op {
		case token.SUB, token.XOR, token.NOT:
			return true
		case token.MUL:
			// A non-nil pointer can still point into an inaccessible mapping.
			// SetPanicOnFault can turn that access into a recoverable panic.
			return ssaopt.IsKnownNonNilAddr(v.X)
		default:
			return false
		}
	case *ssa.Store:
		return ssaopt.IsKnownNonNilAddr(v.Addr)
	case *ssa.FieldAddr:
		return facts.proves(v.X)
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
					if !ssaopt.IsKnownNonNilAddr(load.X) {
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
		if p.optPlan != nil {
			check := p.optPlan.NilChecks[v]
			if !check.Elided && (check.NeedAddrCheck || check.NeedBaseCheck) {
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
		return ok && isConstInArrayRange(v.Index, arr.Len()) && facts.proves(v.X)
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
		case "min", "max":
			return !isStringType(v.Type())
		case "len", "cap", "real", "imag", "complex":
			return true
		default:
			return false
		}
	default:
		return false
	}
}

func isProvablyPanicFreeBinOp(v *ssa.BinOp) bool {
	// String comparisons and concatenation can read a mapped backing store.
	if isStringType(v.X.Type()) {
		return false
	}
	switch v.Op {
	case token.ADD, token.SUB, token.MUL, token.AND, token.OR, token.XOR, token.AND_NOT,
		token.LSS, token.LEQ, token.GTR, token.GEQ:
		return true
	case token.QUO, token.REM:
		basic, ok := types.Unalias(v.X.Type()).Underlying().(*types.Basic)
		if ok && basic.Info()&(types.IsFloat|types.IsComplex) != 0 {
			return true
		}
		c, ok := v.Y.(*ssa.Const)
		return ok && c.Value != nil && constant.Sign(c.Value) != 0
	case token.SHL, token.SHR:
		if count, ok := types.Unalias(v.Y.Type()).Underlying().(*types.Basic); ok && count.Info()&types.IsUnsigned != 0 {
			return true
		}
		c, ok := v.Y.(*ssa.Const)
		return ok && c.Value != nil && constant.Sign(c.Value) >= 0
	case token.EQL, token.NEQ:
		return isStaticallyComparableWithoutPanic(v.X.Type()) && isStaticallyComparableWithoutPanic(v.Y.Type())
	default:
		return false
	}
}

func isProvablyPanicFreeConvert(v *ssa.Convert) bool {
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

// isStaticallyComparableWithoutPanic reports whether comparing or hashing
// values of type t avoids dynamic interface checks and string-memory reads.
func isStaticallyComparableWithoutPanic(t types.Type) bool {
	switch u := types.Unalias(t).Underlying().(type) {
	case *types.Basic:
		return u.Kind() != types.Invalid && u.Info()&types.IsString == 0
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

type deferNilFacts map[ssa.Value]bool

func (facts deferNilFacts) proves(v ssa.Value) bool {
	base := deferPointerBase(v)
	return ssaopt.IsKnownNonNilAddr(base) || ssaopt.IsWrapNilCheckCall(base) || facts[base]
}

func (p *context) nonNilValueProvenBy(ins ssa.Instruction) ssa.Value {
	if _, skipped := p.staticInitInstrs[ins]; skipped {
		return nil
	}
	switch v := ins.(type) {
	case *ssa.UnOp:
		return p.nonNilValueProvenByLoad(v)
	case *ssa.Store:
		if _, replaced := p.staticInitStores[v]; replaced || isBlankFieldStore(v.Addr) || ssaopt.IsKnownNonNilAddr(v.Addr) {
			return nil
		}
		typ := p.type_(v.Val.Type(), llvmgen.GoDecl)
		if typ.RawType() != nil && p.isZeroSizedValue(typ) && !p.needsRecoverableNilGuard(v.Addr) {
			return nil
		}
		return deferPointerBase(v.Addr)
	case *ssa.Call:
		return p.checkedReceiverBase(v, &v.Call)
	case *ssa.Defer:
		return p.checkedReceiverBase(v, &v.Call)
	}
	return nil
}

func (p *context) nonNilValueProvenByLoad(v *ssa.UnOp) ssa.Value {
	if v.Op != token.MUL {
		return nil
	}
	switch p.classifyUnOpDeref(v) {
	case unOpDerefChecked:
		return deferPointerBase(v.X)
	case unOpDerefUnusedAssert:
		if skipUnusedArrayDeref(v) {
			// Only the address itself is checked. A derived address does
			// not prove its base non-nil.
			return v.X
		}
		return deferPointerBase(v.X)
	case unOpDerefLoad:
		typ := p.type_(v.Type(), llvmgen.GoDecl)
		// A zero-sized load without a guard may only check a FieldAddr base.
		if _, field := v.X.(*ssa.FieldAddr); !field && typ.RawType() != nil &&
			p.isZeroSizedValue(typ) && !p.needsRecoverableNilGuard(v.X) {
			return nil
		}
		return deferPointerBase(v.X)
	default:
		// The load was elided, so it establishes no non-nil fact.
		return nil
	}
}

func deferPointerBase(v ssa.Value) ssa.Value {
	for {
		field, ok := v.(*ssa.FieldAddr)
		if !ok {
			return v
		}
		v = field.X
	}
}

func (p *context) checkedReceiverBase(ins ssa.Instruction, call *ssa.CallCommon) ssa.Value {
	if p.optPlan == nil || len(call.Args) == 0 {
		return nil
	}
	check := p.optPlan.NilChecks[ins]
	if check.Elided || (!check.NeedAddrCheck && !check.NeedBaseCheck) {
		return nil
	}
	return deferPointerBase(call.Args[0])
}

func nonNilBranchValue(blk *ssa.BasicBlock) ssa.Value {
	if len(blk.Preds) != 1 {
		return nil
	}
	pred := blk.Preds[0]
	br, ok := pred.Instrs[len(pred.Instrs)-1].(*ssa.If)
	if !ok {
		return nil
	}
	bin, ok := br.Cond.(*ssa.BinOp)
	if !ok || (bin.Op != token.EQL && bin.Op != token.NEQ) {
		return nil
	}
	nonNilBranch := 0
	if bin.Op == token.EQL {
		nonNilBranch = 1
	}
	if pred.Succs[nonNilBranch] != blk {
		return nil
	}
	if isNilSSAConst(bin.Y) {
		return bin.X
	}
	if isNilSSAConst(bin.X) {
		return bin.Y
	}
	return nil
}

func isNilSSAConst(v ssa.Value) bool {
	c, ok := v.(*ssa.Const)
	return ok && c.IsNil()
}
