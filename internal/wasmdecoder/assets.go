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

// Package wasmdecoder supplies shared Wasm runtime value and stackless
// goroutine decoders to debugger transports. It has no browser-launch or
// execution-control dependency.
package wasmdecoder

import (
	"bytes"
	_ "embed"
	"os"
	"path/filepath"
)

//go:embed plugin.js
var plugin []byte

//go:embed goroutines.js
var goroutines []byte

// PluginJS returns an independent copy of the embedded plugin.js script.
func PluginJS() []byte {
	return bytes.Clone(plugin)
}

// GoroutinesJS returns an independent copy of the embedded goroutines.js script.
func GoroutinesJS() []byte {
	return bytes.Clone(goroutines)
}

// Write materializes the decoder scripts in an existing session directory.
func Write(directory string, mode os.FileMode) error {
	for name, data := range map[string][]byte{"plugin.js": plugin, "goroutines.js": goroutines} {
		if err := os.WriteFile(filepath.Join(directory, name), data, mode); err != nil {
			return err
		}
	}
	return nil
}
