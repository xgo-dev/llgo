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

// Package wasidebug adapts LLDB's native Wasm JIT frames to the common Wasm
// runtime decoder. LLDB owns execution and all-stop shared-memory reads.
package wasidebug

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/xgo-dev/llgo/internal/browserdebug"
	"github.com/xgo-dev/llgo/internal/debugabi"
	"github.com/xgo-dev/llgo/internal/wasmdebug"
	"github.com/xgo-dev/llgo/internal/wasmdecoder"
)

//go:embed llgo_wasi.py
var adapter []byte

//go:embed decoder.js
var decoder []byte

// LoadModule validates a WASI WebAssembly debug artifact. For external DWARF
// packaging, it verifies that removing DWARF from the sidecar reproduces the
// deployed module byte-for-byte before exposing the full symbols module.
func LoadModule(path string, mappings []browserdebug.PathMapping) (*browserdebug.Bundle, error) {
	bundle, err := browserdebug.Load(path, mappings)
	if err != nil {
		return nil, fmt.Errorf("llgo debug: read WASI debug artifact: %w", err)
	}
	if bundle.Index.Record.PointerSize != 4 || bundle.Index.Record.ByteOrder != debugabi.ByteOrderLittle {
		return nil, errors.New("llgo debug: WASI source debugging requires the little-endian W32 profile")
	}
	if bundle.MainPath != bundle.SymbolsPath {
		main, err := os.ReadFile(bundle.MainPath)
		if err != nil {
			return nil, err
		}
		symbols, err := os.ReadFile(bundle.SymbolsPath)
		if err != nil {
			return nil, err
		}
		reference, _, err := wasmdebug.ExternalURL(main)
		if err != nil {
			return nil, err
		}
		expected, err := wasmdebug.Externalize(symbols, reference)
		if err != nil || !bytes.Equal(expected, main) {
			return nil, errors.New("llgo debug: external WASI debug artifact does not match deployed code/data")
		}
	}
	return bundle, nil
}

// LLDBArguments builds the LLDB command-line arguments to debug a WASI module
// running under host (e.g. wasmtime) with the prepared llgo_wasi.py plugin.
func LLDBArguments(host, module, plugin string, extra []string) []string {
	args := []string{"-O", "settings set plugin.jit-loader.gdb.enable on"}
	if plugin != "" {
		args = append(args, "-O", "command script import "+strconv.Quote(plugin))
	}
	args = append(args, extra...)
	return append(args, "--", host, module)
}

// Prepare materializes a private session. Return paths are passed as argv, not
// interpolated into shell commands. The caller keeps directory alive in LLDB.
func Prepare(directory string, bundle *browserdebug.Bundle) (module, plugin string, err error) {
	if err = wasmdecoder.Write(directory, 0o600); err != nil {
		return "", "", err
	}
	index, err := json.Marshal(bundle.Index)
	if err != nil {
		return "", "", err
	}
	raw, err := os.ReadFile(bundle.SymbolsPath)
	if err != nil {
		return "", "", err
	}
	for name, data := range map[string][]byte{
		"module.wasm":  raw,
		"index.json":   index,
		"schema.json":  debugabi.SchemaV1(),
		"llgo_wasi.py": adapter,
		"decoder.js":   decoder,
	} {
		if err = os.WriteFile(filepath.Join(directory, name), data, 0o600); err != nil {
			return "", "", err
		}
	}
	return filepath.Join(directory, "module.wasm"), filepath.Join(directory, "llgo_wasi.py"), nil
}
