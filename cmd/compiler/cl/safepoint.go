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
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/safepointplan"
	"github.com/xgo-dev/llgo/cmd/compiler/ssaopt"
	"github.com/xgo-dev/llgo/ssa"
)

func (p *context) prepareCooperativeSafepoints(fn *ssa.Function, isCgo bool) {
	p.safepointEntry = false
	p.safepoints = nil
	if p.options.DisableSafepoints || !p.prog.CooperativeSafepointsEnabled() || fn == nil || len(fn.Blocks) == 0 || isCgo {
		return
	}
	if p.optPlan != nil && p.optPlan.SafepointPlanned {
		p.safepointEntry = p.optPlan.SafepointEntry
		p.safepoints = p.optPlan.SafepointBackedges
		return
	}
	if ssaopt.HasNoSplitDirective(fn) || hasFuncDirective(fn, "go:nosplit") {
		return
	}
	if path := ssaopt.SafepointPackagePath(fn); path == "" || ssaopt.ExcludeSafepointPackage(path) {
		return
	}
	p.safepointEntry = true
	p.safepoints = safepointplan.Backedges(fn)
}

func (p *context) isCooperativeSafepoint(instr ssa.Instruction) bool {
	_, ok := p.safepoints[instr]
	return ok
}

func (p *context) emitCooperativeSafepoint(b llvmgen.Builder) {
	b.Call(p.pkg.RuntimeFunc("CooperativeSafepoint"))
}
