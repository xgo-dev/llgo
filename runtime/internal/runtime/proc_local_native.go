//go:build llgo && !wasm && !baremetal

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

package runtime

import "unsafe"

func markTouchedLocal() {
	if gp := (*g)(unsafe.Pointer(currentG)); gp != nil && gp.m != nil {
		gp.m.touchedLocal = true
	}
}

// MarkTouchedLocal records that the current OS thread holds goroutine-scoped
// host TLS state (such as a runtime/internal/clite/tls slot) and must exit
// rather than return to the worker pool so native TLS destructors run.
func MarkTouchedLocal() {
	markTouchedLocal()
}
