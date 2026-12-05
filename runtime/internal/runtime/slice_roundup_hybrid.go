//go:build llgo && (darwin || linux) && (amd64 || arm64) && !nogc && !baremetal && hybridgc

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

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/hybridgc"
)

// sliceAllocUsableSize exposes the size-class slop already allocated by
// hybridgc. UsableSize already reserves 1 trailing byte for one-past-the-end
// slice pointers.
func sliceAllocUsableSize(p unsafe.Pointer, requested uintptr) uintptr {
	actual := hybridgc.UsableSize(c.Pointer(p))
	if actual <= requested {
		return requested
	}
	if actual > maxAlloc {
		return maxAlloc
	}
	return actual
}
