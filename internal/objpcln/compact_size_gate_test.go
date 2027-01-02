package objpcln

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func buildCompactSizeGateCorpus() []*FuncRecord {
	const numFuncs = 64
	pkgs := []string{
		"net/http",
		"encoding/json",
		"fmt",
		"runtime",
	}
	filesByPkg := map[string][]string{
		"net/http":      {"/opt/go/src/net/http/client.go", "/opt/go/src/net/http/transport.go", "/opt/go/src/net/http/request.go"},
		"encoding/json": {"/opt/go/src/encoding/json/encode.go", "/opt/go/src/encoding/json/decode.go", "/opt/go/src/encoding/json/stream.go"},
		"fmt":           {"/opt/go/src/fmt/print.go", "/opt/go/src/fmt/format.go"},
		"runtime":       {"/opt/go/src/runtime/proc.go", "/opt/go/src/runtime/malloc.go", "/opt/go/src/runtime/slice.go"},
	}
	sharedInl := []string{
		"runtime.mallocgc",
		"runtime.growslice",
		"encoding/json.(*encodeState).WriteByte",
		"fmt.(*buffer).writeString",
		"net/http.(*Header).Get",
	}

	recs := make([]*FuncRecord, 0, numFuncs)
	for i := range numFuncs {
		pkg := pkgs[i%len(pkgs)]
		files := filesByPkg[pkg]
		rec := &FuncRecord{
			AsmSym:  fmt.Sprintf("_%s.(*Worker).Handle%02d", pkg, i),
			OrigSym: fmt.Sprintf("%s.(*Worker).Handle%02d", pkg, i),
			GoName:  fmt.Sprintf("%s.(*Worker).Handle%02d", pkg, i),
			FnSize:  uint32(64 + (i%5)*32),
		}
		if i%4 == 0 {
			rec.GoName = fmt.Sprintf("%s.helperLeaf%02d", pkg, i)
			rec.AsmSym = "_" + rec.GoName
			rec.OrigSym = rec.GoName
			rec.Files = []string{files[0]}
			rec.Lines = []LineEntry{
				{PCOff: 0, FileIdx: 0, Line: uint32(40 + i*3)},
				{PCOff: 12, FileIdx: 0, Line: uint32(41 + i*3)},
				{PCOff: 24, FileIdx: 0, Line: uint32(43 + i*3)},
				{PCOff: 36, FileIdx: 0, Line: uint32(44 + i*3)},
			}
			recs = append(recs, rec)
			continue
		}

		rec.Files = append([]string(nil), files...)
		baseLine := uint32(100 + (i%16)*20)
		for k := range 10 {
			fIdx := uint32(0)
			if k == 4 || k == 5 {
				fIdx = 1 % uint32(len(files))
			}
			rec.Lines = append(rec.Lines, LineEntry{
				PCOff:   uint32(k * 8),
				FileIdx: fIdx,
				Line:    baseLine + uint32(k*2),
			})
		}
		if i%2 == 1 {
			rec.InlNames = []string{
				sharedInl[i%len(sharedInl)],
				sharedInl[(i+1)%len(sharedInl)],
				fmt.Sprintf("%s.uniqueCallee%02d", pkg, i),
			}
			rec.InlRanges = []InlinedSite{
				{StartOff: 8, EndOff: 40, NameIdx: 0, CallFileIdx: 0, CallLine: baseLine + 2, ParentIdx: -1},
				{StartOff: 16, EndOff: 32, NameIdx: 1, CallFileIdx: 0, CallLine: baseLine + 4, ParentIdx: 0},
				{StartOff: 48, EndOff: 64, NameIdx: 2, CallFileIdx: 0, CallLine: baseLine + 10, ParentIdx: -1},
			}
		}
		recs = append(recs, rec)
	}
	return recs
}

func TestCompactPCLNSizeCeilingGate(t *testing.T) {
	t.Parallel()
	recs := buildCompactSizeGateCorpus()

	// 1. Embedded canonical compact v4 encoding + validation + round-trip.
	batch := EncodeCompactBatch(recs)
	if batch.Pool == nil || len(batch.Pool.Bytes) == 0 {
		t.Fatal("expected non-empty compactPool for 64-function corpus")
	}
	if batch.Pool.Root != "/opt/go/src" {
		t.Fatalf("expected factored dominant root /opt/go/src, got %q", batch.Pool.Root)
	}

	payOffs, img := buildCompactVMImage(t, batch)
	readAt := func(va uint64) ([]byte, bool) {
		if va == 0 || va >= uint64(len(img)) {
			return nil, false
		}
		return img[va:], true
	}

	// Validate pool and every payload through the strict untrusted validator.
	poolOff := uint64(1)
	if batch.Pool.Root != "" {
		poolOff += uint64(len(batch.Pool.Root)) + 1
	}
	validatedPools := make(map[uint64]uint64)
	if _, err := ValidateCompactPool(img, poolOff); err != nil {
		t.Fatalf("ValidateCompactPool: %v", err)
	}

	payloadBytes := 0
	v1TotalBytes := 0
	for i, rec := range recs {
		cp := batch.Payloads[i]
		payloadBytes += len(cp.Bytes)
		v1Raw := EncodePayload(rec)
		v1TotalBytes += len(v1Raw)
		want, _, err := DecodePayload(v1Raw)
		if err != nil {
			t.Fatalf("DecodePayload(v1)[%d]: %v", i, err)
		}
		if err := ValidateCompactPayload(img, payOffs[i], uint64(len(cp.Bytes)), cp.Flags, validatedPools); err != nil {
			t.Fatalf("ValidateCompactPayload[%d] (%s): %v", i, rec.GoName, err)
		}
		patchedPay := img[payOffs[i] : payOffs[i]+uint64(len(cp.Bytes))]
		got, err := DecodeCompactPayload(payOffs[i], patchedPay, cp.Flags, readAt)
		if err != nil {
			t.Fatalf("DecodeCompactPayload[%d] (%s): %v", i, rec.GoName, err)
		}
		if got.GoName != want.GoName {
			t.Fatalf("rec[%d] GoName = %q, want %q", i, got.GoName, want.GoName)
		}
		tblGot := &SymbolTable{Entries: []SymbolEntry{{LinkedPC: 0x1000, FnSize: rec.FnSize, Flags: cp.Flags, Payload: got}}}
		tblWant := &SymbolTable{Entries: []SymbolEntry{{LinkedPC: 0x1000, FnSize: rec.FnSize, Flags: rec.Flags, Payload: want}}}
		for off := uint32(0); off < rec.FnSize; off += 4 {
			gf := tblGot.Resolve(0x1000 + uint64(off))
			wf := tblWant.Resolve(0x1000 + uint64(off))
			if len(gf) != len(wf) {
				t.Fatalf("rec[%d] %q off=%d frames=%d want %d", i, rec.GoName, off, len(gf), len(wf))
			}
			for k := range gf {
				if gf[k] != wf[k] {
					t.Fatalf("rec[%d] %q off=%d frame[%d]=%+v want %+v", i, rec.GoName, off, k, gf[k], wf[k])
				}
			}
		}
	}

	embeddedTotal := len(batch.Pool.Root) + 1 + len(batch.Pool.Bytes) + payloadBytes
	embeddedPerFunc := float64(embeddedTotal) / float64(len(recs))
	t.Logf("compact v4 embedded (64 funcs): root=%d B, pool=%d B, payloads=%d B, total=%d B (%.1f B/func, vs V1=%d B, %.1f%% of V1)",
		len(batch.Pool.Root)+1, len(batch.Pool.Bytes), payloadBytes, embeddedTotal, embeddedPerFunc,
		v1TotalBytes, 100*float64(embeddedTotal)/float64(v1TotalBytes))

	// Deterministic size ceiling gate: fail if PCLN encoding bloats back.
	// Canonical v3 encodes this 64-func corpus in 2,697 B (42.1 B/func, 23.3% of
	// V1's 11,575 B); lock a tight ceiling so regressions fail immediately.
	const maxEmbeddedTotalBytes = 2850
	const maxEmbeddedBytesPerFunc = 44.5
	const maxExternalPayloadBytes = 2650
	if embeddedTotal > maxEmbeddedTotalBytes || embeddedPerFunc > maxEmbeddedBytesPerFunc {
		t.Fatalf("compact PCLN embedded size regression: total=%d B (%.1f B/func), ceiling=%d B (%.1f B/func)",
			embeddedTotal, embeddedPerFunc, maxEmbeddedTotalBytes, maxEmbeddedBytesPerFunc)
	}

	// 2. External .pclntab sidecar encoding + verification + compact ceiling.
	unit := EncodeUnit(recs)
	linkedSyms := make(map[string]LinkedSymbol, len(recs)+1)
	linkedSyms["_"+AnchorSymbol] = LinkedSymbol{Addr: 0x100001000, Size: 0x10}
	curAddr := uint64(0x100002000)
	for _, r := range recs {
		linkedSyms[r.AsmSym] = LinkedSymbol{Addr: curAddr, Size: r.FnSize}
		curAddr += uint64(r.FnSize) + 16
	}
	tmpDir := t.TempDir()
	fakeBin := filepath.Join(tmpDir, "compact-gate-app")
	binData := []byte("deterministic-binary-fixture")
	if err := os.WriteFile(fakeBin, binData, 0o755); err != nil {
		t.Fatal(err)
	}
	sidecar, err := BuildExternalPCLN(fakeBin, linkedSyms, [][]byte{unit}, ExternalOptions{
		GOOS:    "darwin",
		GOARCH:  "arm64",
		PtrSize: 8,
	})
	if err != nil {
		t.Fatalf("BuildExternalPCLN: %v", err)
	}
	_, extEntries, _, err := ParseAndVerifyExternalPCLN(sidecar, binData)
	if err != nil {
		t.Fatalf("ParseAndVerifyExternalPCLN: %v", err)
	}
	if len(extEntries) != len(recs) {
		t.Fatalf("external entries = %d, want %d", len(extEntries), len(recs))
	}
	for i, ee := range extEntries {
		if ee.Flags&(FlagCompact|FlagCompactV4) != (FlagCompact | FlagCompactV4) {
			t.Fatalf("external entry %d missing FlagCompact|FlagCompactV4 (got %#x)", i, ee.Flags)
		}
	}
	pclnPath := fakeBin + ".pclntab"
	if err := WriteExternalPCLN(pclnPath, sidecar); err != nil {
		t.Fatal(err)
	}
	tbl, err := LoadSymbolTable(fakeBin, pclnPath)
	if err != nil {
		t.Fatalf("LoadSymbolTable: %v", err)
	}
	if len(tbl.Entries) != len(recs) {
		t.Fatalf("symbol table entries = %d, want %d", len(tbl.Entries), len(recs))
	}

	// Fixed overhead: 64B header + 24B*64 entries + 32B trailer = 1632 B.
	fixedOverhead := 64 + 24*len(recs) + 32
	extPayloadSection := len(sidecar) - fixedOverhead
	extPerFunc := float64(extPayloadSection) / float64(len(recs))
	t.Logf("compact v4 external (64 funcs): sidecar=%d B, payloadSection=%d B (%.1f B/func)",
		len(sidecar), extPayloadSection, extPerFunc)
	if extPayloadSection > maxExternalPayloadBytes {
		t.Fatalf("compact PCLN external payload regression: %d B > ceiling %d B", extPayloadSection, maxExternalPayloadBytes)
	}
}
