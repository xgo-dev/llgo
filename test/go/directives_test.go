//go:build llgo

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

package gotest

import (
	"testing"
	_ "unsafe"
)

//go:linkname directiveSqrt C.sqrt
func directiveSqrt(x float64) float64

//llgo:link directiveAbs C.abs
func directiveAbs(x int32) int32 { return 0 }

func TestLLGoDirectiveLinknameForms(t *testing.T) {
	if got := float64(directiveSqrt(9)); got != 3 {
		t.Fatalf("go:linkname sqrt = %v, want 3", got)
	}
	if got := int(directiveAbs(-4)); got != 4 {
		t.Fatalf("llgo:link abs = %d, want 4", got)
	}
}
