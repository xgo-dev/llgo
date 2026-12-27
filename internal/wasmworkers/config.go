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

// Package wasmworkers configures WebAssembly worker pools, browser filesystem
// shims, and WebAssembly artifact stripping / filesystem policies.
package wasmworkers

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

const (
	// EnvVar is the environment variable configuring the Emscripten worker pool size.
	EnvVar = "LLGO_WASM_WORKERS"
	// DefaultCount selects the single-worker scheduler.
	DefaultCount = 1
	// MaxCount is the upper bound on Emscripten pthread workers.
	MaxCount = 16

	// WorkerBuildTag is added when multi-worker Emscripten mode is enabled.
	WorkerBuildTag = "llgo.wasm.workers"
	// WasmFSScriptName is the browser Module.FS sidecar shim under targets/.
	WasmFSScriptName = "wasm_fs.js"
	// EmscriptenBrowserFSRoot pins $llgoBrowserFS in Emscripten JS libraries.
	EmscriptenBrowserFSRoot = "-sDEFAULT_LIBRARY_FUNCS_TO_INCLUDE=$llgoBrowserFS"
)

// Config holds the parsed WebAssembly worker-pool configuration.
type Config struct {
	Count int
}

// Parse parses an LLGO_WASM_WORKERS value (empty defaults to DefaultCount).
func Parse(value string) (Config, error) {
	if value == "" {
		return Config{Count: DefaultCount}, nil
	}
	count, err := strconv.Atoi(value)
	if err != nil || count < 1 || count > MaxCount {
		return Config{}, fmt.Errorf("%s must be an integer from 1 through %d", EnvVar, MaxCount)
	}
	return Config{Count: count}, nil
}

// Enabled reports whether multi-worker pthread execution is active.
func (c Config) Enabled() bool {
	return c.Count > DefaultCount
}

// ValidateTarget verifies that spec supports the configured worker pool.
func (c Config) ValidateTarget(spec *target.Spec) error {
	if !c.Enabled() {
		return nil
	}
	if spec == nil {
		return fmt.Errorf("%s requires -target emscripten or emscripten-memory64", EnvVar)
	}
	return c.ValidateTargetFields(spec.GOOS, spec.GOARCH, spec.WasmProfile, spec.WasmProvider)
}

// ValidateTargetFields verifies target GOOS/GOARCH/profile/provider strings for workers.
func (c Config) ValidateTargetFields(goos, goarch, wasmProfile, wasmProvider string) error {
	if !c.Enabled() {
		return nil
	}
	profile := strings.ToLower(strings.TrimSpace(wasmProfile))
	provider := strings.ToLower(strings.TrimSpace(wasmProvider))
	if goos != "js" || goarch != "wasm" || provider != "emscripten" || (profile != "j32" && profile != "j64") {
		return fmt.Errorf("%s requires -target emscripten or emscripten-memory64", EnvVar)
	}
	return nil
}

// BuildTags returns additional Go build tags needed by the worker configuration.
func (c Config) BuildTags() []string {
	if !c.Enabled() {
		return nil
	}
	return []string{WorkerBuildTag}
}

// CFlags returns C compiler flags needed when multi-worker mode is enabled.
func (c Config) CFlags() []string {
	if !c.Enabled() {
		return nil
	}
	return []string{"-pthread", "-DLLGO_WASM_WORKERS=" + strconv.Itoa(c.Count)}
}

// LinkArgs returns Emscripten linker flags needed when multi-worker mode is enabled.
func (c Config) LinkArgs(llgoRoot string) []string {
	if !c.Enabled() {
		return nil
	}
	workers := strconv.Itoa(c.Count)
	return []string{
		"--pre-js", PreJSPath(llgoRoot),
		"-pthread",
		"-sPTHREAD_POOL_SIZE=" + workers,
		"-sPROXY_TO_PTHREAD=1",
		"-sEXIT_RUNTIME=1",
		"-sEXPORT_ALL=0",
	}
}

// PreJSPath returns the path to worker_pre.js under llgoRoot.
func PreJSPath(llgoRoot string) string {
	return filepath.Join(llgoRoot, "internal", "wasmworkers", "worker_pre.js")
}

// BrowserFSPath returns the path to browser_fs.js under llgoRoot.
func BrowserFSPath(llgoRoot string) string {
	return filepath.Join(llgoRoot, "internal", "wasmworkers", "browser_fs.js")
}

// BrowserFSSnapshotPath returns the path to browser_fs_snapshot.js under llgoRoot.
func BrowserFSSnapshotPath(llgoRoot string) string {
	return filepath.Join(llgoRoot, "internal", "wasmworkers", "browser_fs_snapshot.js")
}

// WasmFSPreJSPath returns the path to targets/wasm_fs.js under llgoRoot.
func WasmFSPreJSPath(llgoRoot string) string {
	return filepath.Join(llgoRoot, "targets", WasmFSScriptName)
}

// BrowserFSLinkArgs returns the Emscripten linker flags attaching LLGo's browser
// filesystem proxy and snapshot libraries.
func BrowserFSLinkArgs(llgoRoot string) []string {
	return []string{
		"--pre-js", WasmFSPreJSPath(llgoRoot),
		"--js-library", BrowserFSPath(llgoRoot),
		"--js-library", BrowserFSSnapshotPath(llgoRoot),
		EmscriptenBrowserFSRoot,
	}
}
