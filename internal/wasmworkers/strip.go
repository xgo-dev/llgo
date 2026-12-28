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

package wasmworkers

import (
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/internal/wasmpack"
)

var wasmMagicHeader = []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}

// StripMetadata removes optional custom metadata sections from a WebAssembly
// binary according to mode while preserving code, data, runtime custom sections,
// and target_features:
//   - StripNone / "": returns a validated copy unchanged.
//   - StripDebug: removes "name", ".debug_*", and "sourceMappingURL".
//   - StripAll: removes StripDebug sections plus "producers".
func StripMetadata(module []byte, mode StripMode) ([]byte, error) {
	if !mode.IsValid() {
		return nil, fmt.Errorf("invalid wasm-strip mode %q (valid: [none debug all])", mode)
	}
	if !mode.NeedsStrip() {
		if _, err := wasmpack.ParseSections(module); err != nil {
			return nil, err
		}
		return slices.Clone(module), nil
	}
	return wasmpack.StripMetadata(module, mode == StripAll)
}
