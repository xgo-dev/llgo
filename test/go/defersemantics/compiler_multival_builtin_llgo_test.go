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

package defersemantics_test

import "testing"

// Multi-value forwarding into append and delete is valid Go (verified by
// llgo test here and goir unit tests), kept under //go:build llgo because
// Go's cmd/vet (x/tools/refactor/satisfy) panics on single-tuple arguments
// to append/delete during stock `go test`.
func TestCompilerMultiValAppendAndDelete(t *testing.T) {
	pairA := func() ([]int, int) { return []int{1}, 2 }
	tripleA := func() ([]int, int, int) { return []int{1}, 2, 3 }
	if s := append(pairA()); len(s) != 2 || s[0] != 1 || s[1] != 2 {
		t.Fatalf("append(pairA()) = %v, want [1 2]", s)
	}
	if s := append(tripleA()); len(s) != 3 || s[0] != 1 || s[1] != 2 || s[2] != 3 {
		t.Fatalf("append(tripleA()) = %v, want [1 2 3]", s)
	}

	m := map[int]int{1: 10, 2: 20}
	pairD := func(k int) (map[int]int, int) { return m, k }
	delete(pairD(1))
	if _, ok := m[1]; ok {
		t.Fatal("delete(pairD(1)) did not remove key 1")
	}
	func() {
		defer delete(pairD(2))
		if _, ok := m[2]; !ok {
			t.Fatal("deferred delete ran too early")
		}
	}()
	if _, ok := m[2]; ok {
		t.Fatal("deferred delete(pairD(2)) did not remove key 2")
	}
}
