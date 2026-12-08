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
	llabi "github.com/xgo-dev/llgo/cmd/compiler/abi"
	"github.com/xgo-dev/llgo/cmd/compiler/ssaopt"
	"github.com/xgo-dev/llgo/ssa"
)

// Dynamic parts may be empty. Literal bytes give a lower bound on the result.
func concatMayFitStackBuffer(parts []ssa.Value) bool {
	remaining := llabi.SmallStackBufferSize
	for _, part := range parts {
		literal, _ := constStr(part)
		remaining -= len(literal)
		if remaining < 0 {
			return false
		}
	}
	return true
}

func (p *context) prepareStringConcatPlans(fn *ssa.Function) {
	p.concatPlans = ssaopt.PlanStringConcats(fn, p.staticInitInstrs, p.needsDebugValue, p.fn.ReserveStringConcatTable)
}
