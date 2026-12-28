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

package wasmpack_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/internal/objpcln"
	"github.com/xgo-dev/llgo/internal/wasmpack"
)

// TestPclntabSidecarObjpclnCompatibility verifies that binary `.pclntab`
// sidecars produced by wasmpack are 100% compatible with internal/objpcln's
// ParseAndVerifyExternalPCLN and LoadExternalSymbolTable (used by `llgo tool symbolize`).
func TestPclntabSidecarObjpclnCompatibility(t *testing.T) {
	// Build a minimal valid wasm binary with 1 function body and a name section.
	var wasm []byte
	wasm = append(wasm, 0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00)
	// Code section (id=10): 1 body of length 4 -> offset 12, size 4
	wasm = append(wasm, 10, 6, 1, 4, 0, 0x41, 0x01, 0x0b)
	// Name custom section: func 0 -> "main.hello"
	nameSub := []byte{1, 0, byte(len("main.hello"))}
	nameSub = append(nameSub, "main.hello"...)
	nameSec := []byte{1, byte(len(nameSub))}
	nameSec = append(nameSec, nameSub...)
	wasm = wasmpack.AppendCustomSection(wasm, "name", nameSec)

	sc, err := wasmpack.BuildPclntabSidecar(wasm, "lazy")
	if err != nil {
		t.Fatalf("BuildPclntabSidecar: %v", err)
	}
	// Enrich entry with lines and inline site to exercise full objpcln payload validation.
	if len(sc.Entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(sc.Entries))
	}
	pc := sc.Entries[0].PC
	sc.Entries[0].Files = []string{"app/main.go"}
	sc.Entries[0].Lines = []wasmpack.PclntabLine{
		{PCOff: 0, FileIdx: 0, Line: 10},
		{PCOff: 2, FileIdx: 0, Line: 14},
	}
	sc.Entries[0].InlNames = []string{"app.leaf"}
	sc.Entries[0].InlRanges = []wasmpack.PclntabInlinedSite{
		{StartOff: 2, EndOff: 4, NameIdx: 0, CallFileIdx: 0, CallLine: 11, ParentIdx: -1},
	}

	encoded, err := sc.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	// Verify directly with objpcln.ParseAndVerifyExternalPCLN against the Wasm bytes.
	hdr, entries, _, err := objpcln.ParseAndVerifyExternalPCLN(encoded, wasm)
	if err != nil {
		t.Fatalf("objpcln.ParseAndVerifyExternalPCLN: %v", err)
	}
	if string(hdr.Magic[:]) != objpcln.ExternalMagic || hdr.Version != objpcln.ExternalVersion {
		t.Fatalf("unexpected header: %+v", hdr)
	}
	if len(entries) != 1 || entries[0].LinkedPC != pc {
		t.Fatalf("unexpected objpcln entries: %+v", entries)
	}

	// Verify LoadExternalSymbolTable and SymbolTable.Resolve (including inline frames).
	dir := t.TempDir()
	wasmPath := filepath.Join(dir, "app.wasm")
	pclnPath := wasmPath + ".pclntab"
	if err := os.WriteFile(wasmPath, wasm, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pclnPath, encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	tbl, err := objpcln.LoadExternalSymbolTable(pclnPath, wasmPath)
	if err != nil {
		t.Fatalf("objpcln.LoadExternalSymbolTable: %v", err)
	}
	frames := tbl.Resolve(pc + 2)
	if len(frames) != 2 {
		t.Fatalf("Resolve(pc+2) returned %d frames (%+v), want 2 (inlined + physical)", len(frames), frames)
	}
	if !frames[0].Inlined || frames[0].Func != "app.leaf" || frames[0].File != "app/main.go" || frames[0].Line != 14 {
		t.Fatalf("inner frame mismatch: %+v", frames[0])
	}
	if frames[1].Inlined || frames[1].Func != "main.hello" || frames[1].File != "app/main.go" || frames[1].Line != 11 {
		t.Fatalf("outer frame mismatch: %+v", frames[1])
	}
}
