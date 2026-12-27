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

package session

import (
	"debug/macho"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// PrepareDarwinLTOSymbols materializes a temporary private dSYM via dsymutil
// for Darwin LTO executables whose Mach-O symtab carries N_OSO debug-map
// entries, returning LLDB arguments that attach the dSYM and a cleanup func.
func PrepareDarwinLTOSymbols(artifact string, enabled bool) (arguments []string, cleanup func(), err error) {
	cleanup = func() {}
	if runtime.GOOS != "darwin" || !enabled {
		return nil, cleanup, nil
	}
	image, err := macho.Open(artifact)
	if err != nil {
		return nil, cleanup, fmt.Errorf("llgo debug: read Darwin LTO debug map: %w", err)
	}
	defer image.Close()
	hasMap := false
	if image.Symtab != nil {
		for _, symbol := range image.Symtab.Syms {
			if symbol.Type == 0x66 { // N_OSO: retained object in a Darwin debug map.
				hasMap = true
				break
			}
		}
	}
	if !hasMap {
		return nil, cleanup, nil
	}
	directory, err := os.MkdirTemp("", "llgo-debug-dsym-")
	if err != nil {
		return nil, cleanup, err
	}
	cleanup = func() { _ = os.RemoveAll(directory) }
	symbols := filepath.Join(directory, "program.dSYM")
	output, err := exec.Command("dsymutil", artifact, "-o", symbols).CombinedOutput()
	if err != nil {
		cleanup()
		return nil, func() {}, fmt.Errorf("llgo debug: prepare Darwin LTO symbols with dsymutil: %w\n%s", err, output)
	}
	file, err := macho.Open(filepath.Join(symbols, "Contents", "Resources", "DWARF", filepath.Base(artifact)))
	if err == nil {
		defer file.Close()
		if section := file.Section("__debug_info"); section == nil || section.Size == 0 {
			err = fmt.Errorf("empty dSYM; retained LTO debug objects are unavailable")
		}
	}
	if err != nil {
		cleanup()
		return nil, func() {}, fmt.Errorf("llgo debug: read Darwin LTO symbols: %w\n%s", err, output)
	}
	return []string{"-o", "target symbols add " + quoteLLDBArgument(symbols)}, cleanup, nil
}
