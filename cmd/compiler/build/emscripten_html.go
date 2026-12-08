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

package build

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/tdewolff/minify/v2/js"
	"github.com/xgo-dev/llgo/cmd/compiler/env"
	"github.com/xgo-dev/llgo/cmd/compiler/quoted"
)

const (
	wasmFSScriptName        = "wasm_fs.js"
	emscriptenBrowserFSRoot = "-sDEFAULT_LIBRARY_FUNCS_TO_INCLUDE=$llgoBrowserFS"
)

func emscriptenBrowserHostExt(output string) string {
	switch filepath.Ext(output) {
	case ".html", ".js", ".mjs":
		return filepath.Ext(output)
	default:
		return ""
	}
}

func isEmscriptenNamedTarget(conf *Config) bool {
	if conf == nil {
		return false
	}
	switch conf.Target {
	case "emscripten", "emscripten-memory64", "wasm":
		return true
	}
	return false
}

func needsEmscriptenBrowserHost(conf *Config, output string) bool {
	if conf == nil || conf.BuildMode != BuildModeExe || emscriptenBrowserHostExt(output) == "" {
		return false
	}
	// GoJS uses wasm_exec.js / Node fs. Only named Emscripten targets need
	// the Module.FS → Node-shaped fs sidecar.
	return isEmscriptenNamedTarget(conf)
}

func configureEmscriptenESMHost(ctx *context, output string) {
	conf, target := ctx.buildConf, &ctx.crossCompile
	if filepath.Ext(output) != ".mjs" || !isEmscriptenNamedTarget(conf) ||
		!hostedValueFormatSupport(conf, *target, ctx.frontendOptions) ||
		conf.LinkOptions.ExternalLinkerFlags != "" || len(conf.SourceOverlay) != 0 ||
		slices.Contains(target.BuildTags, "llgo.wasm.workers") ||
		ctx.commands.lookup("EMCC_CFLAGS") != "" || ctx.commands.lookup("LDFLAGS") != "" {
		return
	}
	targets := filepath.Join(env.LLGoROOT(), "targets")
	shim := filepath.Join(targets, wasmFSScriptName)
	for i := 0; i+1 < len(target.LDFLAGS); i++ {
		if target.LDFLAGS[i] == "--pre-js" && target.LDFLAGS[i+1] == shim {
			// The host is already published with the loader. Import it as an
			// ES module so applications can share one copy. Only the final
			// link selects this arrangement, leaving archives reusable.
			target.LDFLAGS = slices.Clone(target.LDFLAGS)
			target.LDFLAGS[i] = "--extern-pre-js"
			target.LDFLAGS[i+1] = filepath.Join(targets, "wasm_fs_import.mjs")
			return
		}
	}
}

// A link that requires only the libc allocator has no Go startup or
// filesystem calls. Keep the public Emscripten Module.FS export.
// A speculative link must still reject unresolved imports.
func configureEmscriptenLibcLink(ctx *context) {
	original := stripEmscriptenBrowserHostFlags(ctx.crossCompile.LDFLAGS)
	flags := make([]string, 0, len(original))
	for _, flag := range original {
		if flag == "-sMALLOC=none" {
			flag = "-sMALLOC=emmalloc"
		}
		flags = append(flags, flag)
	}
	ctx.crossCompile.LDFLAGS = flags
	ctx.omitEmscriptenBrowserHost = true
}

func configureEmscriptenNoBrowserHostLink(ctx *context) {
	ctx.crossCompile.LDFLAGS = stripEmscriptenBrowserHostFlags(ctx.crossCompile.LDFLAGS)
	ctx.omitEmscriptenBrowserHost = true
}

func configureEmscriptenNoFilesystemLink(ctx *context) {
	ctx.crossCompile.LDFLAGS = stripEmscriptenFilesystemFlags(ctx.crossCompile.LDFLAGS)
	ctx.omitEmscriptenBrowserHost = true
	ctx.omitEmscriptenFilesystem = true
}

func stripEmscriptenFilesystemFlags(original []string) []string {
	stripped := stripEmscriptenBrowserHostFlags(original)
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

// emcc appends EMCC_CFLAGS after the explicit arguments. Check both sources
// before declaring that a link can omit its virtual filesystem.
func checkEmscriptenNoFilesystemSettings(args []string, emccFlags string) error {
	envArgs, err := quoted.SplitShell(emccFlags)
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
				// emcc interprets NO_X=0 as X=1.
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

func linkedPackagesImportSyscall(linkedOrder []*aPackage) bool {
	for _, pkg := range linkedOrder {
		if pkg != nil && pkg.Package != nil && pkg.Package.PkgPath == "syscall" {
			return true
		}
	}
	return false
}

func validateEmscriptenWasmFS(ctx *context, linkedOrder []*aPackage) error {
	if ctx == nil || ctx.buildConf == nil || ctx.buildConf.WasmFS != WasmFSNone {
		return nil
	}
	if ctx.emscriptenDirectMain || ctx.emscriptenOmitBrowserFS || !linkedPackagesImportSyscall(linkedOrder) {
		return nil
	}
	return fmt.Errorf("-wasm-fs=none cannot omit the Emscripten virtual filesystem while Go package syscall filesystem support is required (use -wasm-fs=auto, or -Oz -lto=full -deadcodedrop for closed stdout-only executables)")
}

func stripEmscriptenBrowserHostFlags(original []string) []string {
	flags := make([]string, 0, len(original))
	for i := 0; i < len(original); i++ {
		flag := original[i]
		switch flag {
		case emscriptenBrowserFSRoot:
			continue
		case "--pre-js", "--extern-pre-js", "--js-library":
			if i+1 < len(original) {
				switch filepath.Base(original[i+1]) {
				case wasmFSScriptName, "wasm_fs_import.mjs", "browser_fs.js", "browser_fs_snapshot.js":
					i++
					continue
				}
			}
		}
		flags = append(flags, flag)
	}
	return flags
}

func publishEmscriptenBrowserHost(ctx *context, output string, verbose bool) error {
	return publishEmscriptenBrowserHostFrom(ctx, output, verbose, env.LLGoROOT())
}

func staleEmscriptenGluePath(driverOut string) string {
	ext := filepath.Ext(driverOut)
	base := strings.TrimSuffix(driverOut, ext)
	switch ext {
	case ".html", ".js":
		return base + ".mjs"
	case ".mjs":
		return base + ".js"
	default:
		return ""
	}
}

func removeStaleEmscriptenGlue(conf *Config, driverOut string) error {
	// Native and non-Emscripten links can use .js/.mjs names too. Only the
	// Emscripten JS executable contract owns the alternate glue sidecar
	// (.js ↔ .mjs) left behind when switching emcc -o suffixes.
	if !needsEmscriptenBrowserHost(conf, driverOut) {
		return nil
	}
	stale := staleEmscriptenGluePath(driverOut)
	if stale == "" {
		return nil
	}
	if err := os.Remove(stale); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale Emscripten glue %s: %w", stale, err)
	}
	return nil
}

func publishEmscriptenBrowserHostFrom(ctx *context, output string, verbose bool, root string) error {
	if ctx == nil || !needsEmscriptenBrowserHost(ctx.buildConf, output) {
		return nil
	}
	if ctx.omitEmscriptenBrowserHost {
		return checkEmscriptenBrowserHostCollision(output)
	}
	if root == "" {
		return fmt.Errorf("copy %s: LLGO_ROOT is not set", wasmFSScriptName)
	}
	src := filepath.Join(root, "targets", wasmFSScriptName)
	if err := installEmscriptenBrowserHost(src, output); err != nil {
		return err
	}
	if ctx.shouldPrintCommands(verbose) {
		fmt.Fprintf(os.Stderr, "copy %s -> %s\n", src, emscriptenBrowserHostSidecar(output))
	}
	return nil
}

func emscriptenBrowserHostSidecar(output string) string {
	return filepath.Join(filepath.Dir(output), wasmFSScriptName)
}

func checkEmscriptenBrowserHostCollision(output string) error {
	dst := emscriptenBrowserHostSidecar(output)
	same, err := sameFilePath(output, dst)
	if err != nil {
		return fmt.Errorf("copy %s: %w", wasmFSScriptName, err)
	}
	if same {
		return fmt.Errorf("copy %s: output %s collides with the browser host sidecar", wasmFSScriptName, output)
	}
	return nil
}

func installEmscriptenBrowserHost(src, output string) error {
	if err := checkEmscriptenBrowserHostCollision(output); err != nil {
		return err
	}
	dst := emscriptenBrowserHostSidecar(output)
	source, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("copy %s: %w", wasmFSScriptName, err)
	}
	// Publish the same script for every profile so different applications
	// can share the file and its manifest digest in one deployment directory.
	// Retain the source when a custom shim uses syntax unknown to the minifier.
	var compact bytes.Buffer
	minifier := &js.Minifier{Version: 2020}
	if err := minifier.Minify(nil, &compact, bytes.NewReader(source), nil); err == nil && compact.Len() < len(source) {
		source = compact.Bytes()
	}
	if err := writeFileAtomic(dst, source); err != nil {
		return fmt.Errorf("copy %s: %w", wasmFSScriptName, err)
	}
	if filepath.Ext(output) != ".html" {
		return nil
	}
	if err := injectLLGoFSScript(output); err != nil {
		return fmt.Errorf("insert %s into %s: %w", wasmFSScriptName, output, err)
	}
	return nil
}

// injectLLGoFSScript inserts the wasm_fs.js tag immediately before the first
// ES module script in toolchain-generated Emscripten HTML. It does not try to
// parse comments or string literals; emcc's shell always emits a module loader.
func injectLLGoFSScript(htmlPath string) error {
	data, err := os.ReadFile(htmlPath)
	if err != nil {
		return err
	}
	html := string(data)
	tag := `<script src="./` + wasmFSScriptName + `"></script>`
	if strings.Contains(html, tag) {
		return nil
	}
	insertAt := -1
	for _, marker := range []string{
		`<script type=module>`,
		`<script type="module">`,
		`<script type='module'>`,
		`<script type=module `,
		`<script type="module" `,
		`<script type='module' `,
	} {
		if i := strings.Index(html, marker); i >= 0 && (insertAt < 0 || i < insertAt) {
			insertAt = i
		}
	}
	if insertAt < 0 {
		return fmt.Errorf("no ES module script tag")
	}
	out := html[:insertAt] + tag + html[insertAt:]
	return os.WriteFile(htmlPath, []byte(out), 0o644)
}
