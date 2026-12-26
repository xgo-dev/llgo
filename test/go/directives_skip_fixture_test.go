//go:build llgo && directive_skip_fixture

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

// Legacy //llgo:skip fixture (retired in favor of
// standard Go //go:build constraints; mirrors directives_skipall_fixture_test.go).
//
//llgo:skip DirectiveSkippedBad
type directiveSkipAnchor struct{}

//go:linkname directiveSkippedMissing C.llgo_missing_directive_skip
func directiveSkippedMissing()

func DirectiveSkippedBad() {
	directiveSkippedMissing()
}

func TestLLGoDirectiveSkip(t *testing.T) {
	_ = t
}
