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
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/xgo-dev/llgo/target"
)

// StripMode selects final WebAssembly metadata stripping (-wasm-strip).
type StripMode string

const (
	StripNone  StripMode = "none"
	StripDebug StripMode = "debug"
	StripAll   StripMode = "all"
)

// FSMode selects whether Emscripten executables retain Emscripten's JavaScript
// virtual filesystem (Module.FS / MEMFS) (-wasm-fs).
type FSMode string

const (
	FSFull FSMode = "full"
	FSAuto FSMode = "auto"
	FSNone FSMode = "none"
)

// ArtifactConfig combines parsed WebAssembly worker, strip, and filesystem flags.
type ArtifactConfig struct {
	Workers Config
	Strip   StripMode
	FS      FSMode
}

// ParseStripMode parses a -wasm-strip flag value ("none", "debug", or "all").
func ParseStripMode(value string) (StripMode, error) {
	switch StripMode(value) {
	case StripNone, StripDebug, StripAll:
		return StripMode(value), nil
	default:
		return "", fmt.Errorf("invalid wasm-strip mode %q (valid: [none debug all])", value)
	}
}

// IsValid reports whether m is unset ("") or a supported StripMode value.
func (m StripMode) IsValid() bool {
	switch m {
	case "", StripNone, StripDebug, StripAll:
		return true
	default:
		return false
	}
}

// Effective returns StripNone when m is unset, or m otherwise.
func (m StripMode) Effective() StripMode {
	if m == "" {
		return StripNone
	}
	return m
}

// NeedsStrip reports whether m strips debug/name or producer metadata.
func (m StripMode) NeedsStrip() bool {
	return m == StripDebug || m == StripAll
}

// LinkArgs returns linker arguments corresponding to m for the given linker
// tool or driver name (empty or wasm-ld emits direct flags; clang/emcc wraps with -Wl,).
func (m StripMode) LinkArgs(driver string) []string {
	var flag string
	switch m {
	case StripDebug:
		flag = "--strip-debug"
	case StripAll:
		flag = "--strip-all"
	default:
		return nil
	}
	trimmed := strings.TrimSpace(driver)
	if trimmed == "" || strings.HasPrefix(strings.ToLower(filepath.Base(trimmed)), "wasm-ld") {
		return []string{flag}
	}
	return []string{"-Wl," + flag}
}

// ResolveStripMode validates and resolves the effective StripMode against target
// and linker options (-ldflags=-s and embedded DWARF).
func ResolveStripMode(mode StripMode, spec *target.Spec, omitSymbolTable, embeddedDWARF bool) (StripMode, error) {
	if !mode.IsValid() {
		return "", fmt.Errorf("invalid wasm-strip mode %q (valid: [none debug all])", mode)
	}
	isWasm := spec != nil && spec.IsWasm()
	if isWasm && omitSymbolTable {
		switch mode {
		case StripNone:
			return "", fmt.Errorf("-wasm-strip=none conflicts with -ldflags=-s")
		case "":
			if !embeddedDWARF {
				mode = StripDebug
			}
		}
	}
	if mode.NeedsStrip() {
		if !isWasm {
			return "", fmt.Errorf("wasm-strip=%s requires a WebAssembly executable", mode)
		}
		if embeddedDWARF {
			return "", fmt.Errorf("wasm-strip=%s conflicts with embedded DWARF; use external or omitted DWARF", mode)
		}
	}
	return mode.Effective(), nil
}

// ParseFSMode parses a -wasm-fs flag value ("full", "auto", or "none").
func ParseFSMode(value string) (FSMode, error) {
	switch FSMode(value) {
	case FSFull, FSAuto, FSNone:
		return FSMode(value), nil
	default:
		return "", fmt.Errorf("invalid wasm-fs mode %q (valid: [full auto none])", value)
	}
}

// IsValid reports whether m is unset ("") or a supported FSMode value.
func (m FSMode) IsValid() bool {
	switch m {
	case "", FSFull, FSAuto, FSNone:
		return true
	default:
		return false
	}
}

// Effective returns FSFull when m is unset, or m otherwise.
func (m FSMode) Effective() FSMode {
	if m == "" {
		return FSFull
	}
	return m
}

// ValidateFSMode validates mode against spec and worker pool configuration.
func ValidateFSMode(mode FSMode, spec *target.Spec, workers Config) error {
	if !mode.IsValid() {
		return fmt.Errorf("invalid wasm-fs mode %q (valid: [full auto none])", mode)
	}
	if mode == "" {
		return nil
	}
	if spec == nil || spec.GOOS != "js" || spec.GOARCH != "wasm" ||
		!strings.EqualFold(strings.TrimSpace(spec.WasmProvider), "emscripten") {
		return fmt.Errorf("wasm-fs=%s requires an Emscripten executable", mode)
	}
	if mode == FSNone && (workers.Enabled() || slices.Contains(spec.BuildTags, WorkerBuildTag)) {
		return fmt.Errorf("wasm-fs=none is not supported with multi-worker Emscripten builds")
	}
	return nil
}

// Validate checks Workers, Strip, and FS settings together and returns the
// resolved ArtifactConfig (with effective StripMode and FSMode populated when set).
func (c ArtifactConfig) Validate(spec *target.Spec, omitSymbolTable, embeddedDWARF bool) (ArtifactConfig, error) {
	if err := c.Workers.ValidateTarget(spec); err != nil {
		return ArtifactConfig{}, err
	}
	if err := ValidateFSMode(c.FS, spec, c.Workers); err != nil {
		return ArtifactConfig{}, err
	}
	resolvedStrip, err := ResolveStripMode(c.Strip, spec, omitSymbolTable, embeddedDWARF)
	if err != nil {
		return ArtifactConfig{}, err
	}
	out := c
	out.Strip = resolvedStrip
	if out.FS == "" && spec != nil && strings.EqualFold(strings.TrimSpace(spec.WasmProvider), "emscripten") {
		out.FS = FSFull
	}
	return out, nil
}

// StripBrowserHostLinkArgs removes LLGo's browser filesystem host pre-js and
// js-library flags from an Emscripten linker flag list.
func StripBrowserHostLinkArgs(original []string) []string {
	flags := make([]string, 0, len(original))
	for i := 0; i < len(original); i++ {
		flag := original[i]
		switch flag {
		case EmscriptenBrowserFSRoot:
			continue
		case "--pre-js", "--extern-pre-js", "--js-library":
			if i+1 < len(original) {
				switch filepath.Base(original[i+1]) {
				case WasmFSScriptName, "wasm_fs_import.mjs", "browser_fs.js", "browser_fs_snapshot.js":
					i++
					continue
				}
			}
		}
		flags = append(flags, flag)
	}
	return flags
}

// StripFilesystemLinkArgs removes Emscripten virtual filesystem hooks and FS
// runtime method exports and appends -sFILESYSTEM=0.
func StripFilesystemLinkArgs(original []string) []string {
	stripped := StripBrowserHostLinkArgs(original)
	flags := make([]string, 0, len(stripped)+1)
	for _, flag := range stripped {
		if strings.HasPrefix(flag, "-sFILESYSTEM=") {
			continue
		}
		if updated, keep := stripEmscriptenFSRuntimeExport(flag); !keep {
			continue
		} else {
			flag = updated
		}
		flags = append(flags, flag)
	}
	return append(flags, "-sFILESYSTEM=0")
}

// ApplyFSLinkArgs transforms baseArgs according to mode (full/auto/none).
// When omitFS is true and mode is FSAuto, or when mode is FSNone, Emscripten
// filesystem hooks are stripped and -sFILESYSTEM=0 is appended. Otherwise
// browser FS hooks under llgoRoot are attached when not already present.
func ApplyFSLinkArgs(mode FSMode, baseArgs []string, llgoRoot string, omitFS bool) []string {
	if mode == FSNone || (mode == FSAuto && omitFS) {
		return StripFilesystemLinkArgs(baseArgs)
	}
	out := slices.Clone(baseArgs)
	if llgoRoot != "" && !slices.Contains(out, EmscriptenBrowserFSRoot) {
		out = append(out, BrowserFSLinkArgs(llgoRoot)...)
	}
	return out
}

func stripEmscriptenFSRuntimeExport(flag string) (string, bool) {
	const prefix = "-sEXPORTED_RUNTIME_METHODS="
	rest, ok := strings.CutPrefix(flag, prefix)
	if !ok {
		return flag, true
	}
	bracketed := strings.HasPrefix(rest, "[") && strings.HasSuffix(rest, "]")
	inner := rest
	if bracketed {
		inner = rest[1 : len(rest)-1]
	}
	parts := strings.Split(inner, ",")
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		unquoted := strings.Trim(trimmed, `"'`)
		if unquoted == "" || unquoted == "FS" {
			continue
		}
		kept = append(kept, trimmed)
	}
	if len(kept) == 0 {
		return "", false
	}
	if bracketed {
		return prefix + "[" + strings.Join(kept, ",") + "]", true
	}
	return prefix + strings.Join(kept, ","), true
}

// CheckNoFilesystemSettings verifies that neither explicit linker arguments nor
// EMCC_CFLAGS re-enable Emscripten's virtual filesystem or export Module.FS.
func CheckNoFilesystemSettings(args []string, emccFlags string) error {
	envArgs, err := splitShellArgs(emccFlags)
	if err != nil {
		return fmt.Errorf("invalid EMCC_CFLAGS for a link without the Emscripten filesystem: %w", err)
	}
	for _, source := range []struct {
		name string
		args []string
	}{
		{"linker arguments", args},
		{"EMCC_CFLAGS", envArgs},
	} {
		for i := 0; i < len(source.args); i++ {
			arg := source.args[i]
			if strings.HasPrefix(arg, "@") {
				return fmt.Errorf("cannot omit the Emscripten filesystem with a response file in %s", source.name)
			}
			if arg == "-s" && i+1 < len(source.args) {
				next := source.args[i+1]
				if !strings.HasPrefix(next, "-") && !strings.HasPrefix(next, "@") {
					i++
					arg += next
				}
			}
			name, value, assigned := strings.Cut(arg, "=")
			conflict := false
			switch name {
			case "-sFILESYSTEM", "-sFORCE_FILESYSTEM", "-sWASMFS", "-sNODERAWFS":
				conflict = !assigned || strings.Trim(value, "\"'") != "0"
			case "-sNO_FILESYSTEM", "-sNO_FORCE_FILESYSTEM", "-sNO_WASMFS", "-sNO_NODERAWFS":
				conflict = assigned && strings.Trim(value, "\"'") != "1"
			case "-sEXPORTED_RUNTIME_METHODS", "-sEXPORTED_RUNTIME_METHODS+":
				methods := strings.FieldsFunc(value, func(r rune) bool {
					return unicode.IsSpace(r) || strings.ContainsRune(`[],"'`, r)
				})
				conflict = strings.HasPrefix(value, "@") || slices.Contains(methods, "FS")
			}
			if conflict {
				return fmt.Errorf("cannot omit the Emscripten filesystem with %s in %s", name, source.name)
			}
		}
	}
	return nil
}

func splitShellArgs(input string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inToken := false
	var quote rune
	escaped := false

	for _, r := range input {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			inToken = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
				continue
			}
			if quote == '"' && r == '\\' {
				escaped = true
				continue
			}
			cur.WriteRune(r)
			continue
		}
		switch {
		case unicode.IsSpace(r):
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
		case r == '\'' || r == '"':
			quote = r
			inToken = true
		case r == '\\':
			escaped = true
			inToken = true
		default:
			cur.WriteRune(r)
			inToken = true
		}
	}
	if escaped {
		return nil, fmt.Errorf("dangling escape sequence")
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote %q", quote)
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args, nil
}
