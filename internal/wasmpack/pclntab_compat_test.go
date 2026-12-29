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

// TestWasmPclntabPreservesDualBodyDollarSBOwner verifies that a dual-body
// resume companion "main.F$sb$resume" (whose actual owner "main.F$sb" exists
// in the Wasm module) formats as "main.F$sb", while a true single-body
// "main.G$sb$resume" (with no "main.G$sb" owner) still formats as "main.G".
func TestWasmPclntabPreservesDualBodyDollarSBOwner(t *testing.T) {
	var wasm []byte
	wasm = append(wasm, 0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00)
	// Code section (id=10): 3 bodies of 4 bytes each -> total payload 1 + 3*5 = 16 bytes.
	wasm = append(wasm, 10, 16, 3,
		4, 0, 0x41, 0x01, 0x0b,
		4, 0, 0x41, 0x02, 0x0b,
		4, 0, 0x41, 0x03, 0x0b,
	)
	names := []string{"main.F$sb", "main.F$sb$resume", "main.G$sb$resume"}
	var sub []byte
	sub = append(sub, byte(len(names)))
	for i, nm := range names {
		sub = append(sub, byte(i), byte(len(nm)))
		sub = append(sub, nm...)
	}
	nameSec := append([]byte{1, byte(len(sub))}, sub...)
	wasm = wasmpack.AppendCustomSection(wasm, "name", nameSec)

	sc, err := wasmpack.BuildPclntabSidecar(wasm, "lazy")
	if err != nil {
		t.Fatalf("BuildPclntabSidecar: %v", err)
	}
	if len(sc.Entries) != 3 {
		t.Fatalf("expected 3 entries, got %d (%+v)", len(sc.Entries), sc.Entries)
	}
	want := []string{"main.F$sb", "main.F$sb", "main.G"}
	for i, w := range want {
		if sc.Entries[i].FuncName != w {
			t.Errorf("entry[%d] (%s) FuncName = %q, want %q", i, names[i], sc.Entries[i].FuncName, w)
		}
	}

	// Verify renamed collision resumes ($c1$resume and $c1$sb$resume) in
	// name-only Wasm PCLN resolve to their exact recorded owner via both the
	// embedded "llgo.coro_owners" custom section and explicit origOwners map.
	var wasmRen []byte
	wasmRen = append(wasmRen, 0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00)
	wasmRen = append(wasmRen, 10, 16, 3,
		4, 0, 0x41, 0x01, 0x0b,
		4, 0, 0x41, 0x02, 0x0b,
		4, 0, 0x41, 0x03, 0x0b,
	)
	renNames := []string{"main.F$c1$resume", "main.G$c1$sb$resume", "main.H$sb$resume"}
	var rsub []byte
	rsub = append(rsub, byte(len(renNames)))
	for i, nm := range renNames {
		rsub = append(rsub, byte(i), byte(len(nm)))
		rsub = append(rsub, nm...)
	}
	wasmRen = wasmpack.AppendCustomSection(wasmRen, "name", append([]byte{1, byte(len(rsub))}, rsub...))
	var ownerPayload []byte
	for _, p := range [][2]string{
		{"main.F$c1$resume", "main.F"},
		{"main.G$c1$sb$resume", "main.G"},
		{"main.H$sb$resume", "main.H$sb"},
	} {
		ownerPayload = append(ownerPayload, p[0]...)
		ownerPayload = append(ownerPayload, 0)
		ownerPayload = append(ownerPayload, p[1]...)
		ownerPayload = append(ownerPayload, 0)
	}
	wasmWithOwners := wasmpack.AppendCustomSection(wasmRen, wasmpack.CoroOwnersCustomSection, ownerPayload)

	scEmb, err := wasmpack.BuildPclntabSidecar(wasmWithOwners, "lazy")
	if err != nil {
		t.Fatalf("BuildPclntabSidecar(llgo.coro_owners): %v", err)
	}
	scArg, err := wasmpack.BuildPclntabSidecarWithOwners(wasmRen, "lazy", map[string]string{
		"main.F$c1$resume":    "main.F",
		"main.G$c1$sb$resume": "main.G",
		"main.H$sb$resume":    "main.H$sb",
	})
	if err != nil {
		t.Fatalf("BuildPclntabSidecarWithOwners: %v", err)
	}
	wantRen := []string{"main.F", "main.G", "main.H$sb"}
	for _, pair := range []struct {
		label string
		sc    *wasmpack.PclntabSidecar
	}{{"embedded", scEmb}, {"explicit", scArg}} {
		if len(pair.sc.Entries) != 3 {
			t.Fatalf("%s: expected 3 entries, got %d", pair.label, len(pair.sc.Entries))
		}
		for i, w := range wantRen {
			if pair.sc.Entries[i].FuncName != w {
				t.Errorf("%s entry[%d] (%s) FuncName = %q, want %q", pair.label, i, renNames[i], pair.sc.Entries[i].FuncName, w)
			}
		}
	}
}
