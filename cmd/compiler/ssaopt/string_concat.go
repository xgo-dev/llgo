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

package ssaopt

import (
	"go/constant"
	"go/token"
	"slices"

	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/types"
)

const MaxStringConcatParts = 16

// A root maps to its ordered operands. A present entry with nil operands is an
// intermediate consumed by that root. All other instructions lower normally.
type StringConcatPlans map[*ssa.BinOp][]ssa.Value

func (plans StringConcatPlans) Omits(add *ssa.BinOp) bool {
	parts, found := plans[add]
	return found && parts == nil
}

func isStringAdd(v *ssa.BinOp) bool {
	if v == nil || v.Op != token.ADD {
		return false
	}
	b, ok := v.Type().Underlying().(*types.Basic)
	return ok && b.Kind() == types.String
}

// PlanStringConcats groups additions in SSA evaluation order. Lowering supplies
// its static initializer exclusions, debug uses and target stack budget.
func PlanStringConcats(fn *ssa.Function, static map[ssa.Instruction]struct{}, needsDebugValue func(ssa.Value) bool, reserve func(int) bool) StringConcatPlans {
	var plans StringConcatPlans
	var run []*ssa.BinOp
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			if _, debug := instr.(*ssa.DebugRef); debug {
				continue
			}
			if add, _ := instr.(*ssa.BinOp); isStringAdd(add) {
				run = append(run, add)
				continue
			}
			if len(run) > 0 {
				plans = planStringConcatRun(plans, run, static, needsDebugValue, reserve)
				run = run[:0]
			}
		}
		plans = planStringConcatRun(plans, run, static, needsDebugValue, reserve)
		run = run[:0]
	}
	return plans
}

// Each group is a contiguous subtree in SSA evaluation order. A new addition
// can absorb the preceding groups only while their results feed it exclusively.
// Full groups and needed debug values stay materialized for the next group.
func planStringConcatRun(plans StringConcatPlans, run []*ssa.BinOp, static map[ssa.Instruction]struct{}, needsDebugValue func(ssa.Value) bool, reserve func(int) bool) StringConcatPlans {
	if len(run) < 2 {
		return plans
	}
	ends := []int{0}
	for i, add := range run {
		for len(ends) > 1 {
			start, end := ends[len(ends)-2], ends[len(ends)-1]
			previous := run[end-1]
			// The subtree run[start:i+1] has one more operand than additions.
			if i-start+2 > MaxStringConcatParts || singleNonDebugReferrer(previous) != add || needsDebugValue(previous) {
				break
			}
			ends = ends[:len(ends)-1]
		}
		ends = append(ends, i+1)
	}
	for i, end := range ends[1:] {
		group := run[ends[i]:end]
		if len(group) < 2 {
			continue
		}
		parts := collectStringConcatParts(group, static)
		if parts == nil || (len(parts) > 2 && !reserve(len(parts))) {
			continue
		}
		if plans == nil {
			plans = make(StringConcatPlans)
		}
		plans[group[len(group)-1]] = parts
		for _, add := range group[:len(group)-1] {
			plans[add] = nil
		}
	}
	return plans
}

func collectStringConcatParts(group []*ssa.BinOp, static map[ssa.Instruction]struct{}) []ssa.Value {
	parts := make([]ssa.Value, 0, len(group)+1)
	// Keep at least two operands. Even a single non-empty input must be copied
	// because its bytes may belong to a temporary stack slot.
	emptyToDrop := len(group) - 1
	var collect func(ssa.Value) bool
	collect = func(v ssa.Value) bool {
		if instr, ok := v.(ssa.Instruction); ok {
			if _, skipped := static[instr]; skipped {
				return false
			}
		}
		if add, ok := v.(*ssa.BinOp); ok && slices.Contains(group, add) {
			return collect(add.X) && collect(add.Y)
		}
		if c, ok := v.(*ssa.Const); ok && c.Value != nil && c.Value.Kind() == constant.String && constant.StringVal(c.Value) == "" && emptyToDrop > 0 {
			emptyToDrop--
			return true
		}
		parts = append(parts, v)
		return true
	}
	if !collect(group[len(group)-1]) {
		return nil
	}
	return parts
}
