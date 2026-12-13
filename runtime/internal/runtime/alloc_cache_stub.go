//go:build !llgo || nogc || baremetal || wasm || (hybridgc && (darwin || linux) && (amd64 || arm64))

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

type mediumAllocCache struct{}

func clearMediumAllocCache(mp *m)              {}
func allocNormalMedium(uintptr) unsafe.Pointer { return nil }
func allocRootCached(uintptr) unsafe.Pointer   { return nil }
func freeRootCached(unsafe.Pointer) bool       { return false }
func rootCacheCount(*m) uint8                  { return 0 }
func recordRetiredRootCache(*m, uint8)         {}
