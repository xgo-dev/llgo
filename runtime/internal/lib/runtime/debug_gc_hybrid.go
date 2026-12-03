//go:build (darwin || linux) && (amd64 || arm64) && !nogc && !baremetal && hybridgc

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

import "github.com/xgo-dev/llgo/runtime/internal/clite/hybridgc"

func setCollectorGCPercent(percent int32) int32 { return hybridgc.SetGCPercent(percent) }

func setCollectorMemoryLimit(limit int64) int64 { return hybridgc.SetMemoryLimit(limit) }

func freeCollectorOSMemory() { hybridgc.FreeOSMemory() }
