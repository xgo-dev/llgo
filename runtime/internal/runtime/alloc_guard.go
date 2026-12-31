package runtime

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

// allocGuardHook runs before every GC-owned allocation. The ESP32-S31 arms it
// when it binds HP core 1's worker (Core1Worker): the go heap belongs to one
// hart at a time, so an allocation from the hart that does not own it stops
// the program with the reason instead of corrupting the allocator.
var allocGuardHook func()

// callAllocGuard invokes the allocation guard when one is armed. The
// allocators call it before touching the heap, so every entry point is
// covered the same way.
func callAllocGuard() {
	if allocGuardHook != nil {
		allocGuardHook()
	}
}
