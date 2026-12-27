package objpcln

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDecodePayloadAndResolveInlinedFrames(t *testing.T) {
	rec := &FuncRecord{
		AsmSym:  "_example.com/app.Outer",
		OrigSym: "example.com/app.Outer",
		GoName:  "example.com/app.Outer",
		FnSize:  0x40,
	}
	fOuter := rec.InternFile("app/outer.go")
	fInner := rec.InternFile("app/inner.go")
	rec.Lines = []LineEntry{
		{PCOff: 0x0, FileIdx: fOuter, Line: 10},
		{PCOff: 0x10, FileIdx: fInner, Line: 42},
		{PCOff: 0x20, FileIdx: fOuter, Line: 14},
	}
	innerName := rec.InternInlName("example.com/app.inner")
	rec.InlRanges = []InlinedSite{
		{
			StartOff:    0x10,
			EndOff:      0x20,
			NameIdx:     innerName,
			CallFileIdx: fOuter,
			CallLine:    12,
			ParentIdx:   -1,
		},
	}

	raw := EncodePayload(rec)
	// Appending trailing garbage must not break self-delimiting DecodePayload.
	pl, consumed, err := DecodePayload(append(append([]byte(nil), raw...), 0xff, 0xaa))
	if err != nil {
		t.Fatalf("DecodePayload: %v", err)
	}
	if consumed != len(raw) {
		t.Fatalf("consumed = %d, want %d", consumed, len(raw))
	}

	tbl := &SymbolTable{
		Entries: []SymbolEntry{{
			LinkedPC: 0x100001000,
			FnSize:   0x40,
			Payload:  pl,
		}},
	}

	// Non-inlined PC.
	frames := tbl.Resolve(0x100001004)
	if len(frames) != 1 || frames[0].Func != "example.com/app.Outer" || frames[0].File != "app/outer.go" || frames[0].Line != 10 {
		t.Fatalf("Resolve(non-inlined) = %+v", frames)
	}

	// Inlined PC resolves innermost inlined callee first, then physical caller.
	frames = tbl.Resolve(0x100001014)
	if len(frames) != 2 {
		t.Fatalf("Resolve(inlined) len = %d, want 2: %+v", len(frames), frames)
	}
	if !frames[0].Inlined || frames[0].Func != "example.com/app.inner" || frames[0].File != "app/inner.go" || frames[0].Line != 42 {
		t.Fatalf("inner frame = %+v", frames[0])
	}
	if frames[1].Inlined || frames[1].Func != "example.com/app.Outer" || frames[1].File != "app/outer.go" || frames[1].Line != 12 {
		t.Fatalf("outer frame = %+v", frames[1])
	}

	// Out-of-bounds PC returns nil.
	if got := tbl.Resolve(0x100002000); got != nil {
		t.Fatalf("Resolve(oob) = %+v, want nil", got)
	}
}

func TestLoadExternalSymbolTableAndSymbolizeStream(t *testing.T) {
	rec := &FuncRecord{
		AsmSym:  "_main.boom",
		OrigSym: "main.boom",
		GoName:  "main.boom",
		FnSize:  0x30,
	}
	fIdx := rec.InternFile("main.go")
	rec.Lines = []LineEntry{
		{PCOff: 0x0, FileIdx: fIdx, Line: 20},
		{PCOff: 0x10, FileIdx: fIdx, Line: 25},
	}
	unit := EncodeUnit([]*FuncRecord{rec})
	linkedSyms := map[string]LinkedSymbol{
		"_main.boom":       {Addr: 0x100004000, Size: 0x30},
		"_" + AnchorSymbol: {Addr: 0x100001000, Size: 0x10},
	}

	tmpDir := t.TempDir()
	fakeBin := filepath.Join(tmpDir, "app")
	if err := os.WriteFile(fakeBin, []byte("synthetic-binary-image"), 0o755); err != nil {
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
	pclnPath := fakeBin + ".pclntab"
	if err := WriteExternalPCLN(pclnPath, sidecar); err != nil {
		t.Fatalf("WriteExternalPCLN: %v", err)
	}

	// Direct external pclntab loading.
	tbl, err := LoadSymbolTable(pclnPath, "")
	if err != nil {
		t.Fatalf("LoadSymbolTable(pclntab): %v", err)
	}
	if tbl.AnchorPC != 0x100001000 {
		t.Fatalf("AnchorPC = %#x, want 0x100001000", tbl.AnchorPC)
	}

	// Binary + explicit -pclntab verification.
	tblVerified, err := LoadSymbolTable(fakeBin, pclnPath)
	if err != nil {
		t.Fatalf("LoadSymbolTable(bin, pclntab): %v", err)
	}
	if len(tblVerified.Entries) != 1 {
		t.Fatalf("Entries len = %d, want 1", len(tblVerified.Entries))
	}

	// SymbolizeStream with slide, raw hex PCs, and ??? [pc=0x...] frames.
	input := strings.Join([]string{
		"panic: boom",
		"0x100014014",
		"??? [pc=0x100014014](...)",
		"\t???:0",
		"keep unrelated line",
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := SymbolizeStream(strings.NewReader(input), &out, tbl, 0x10000); err != nil {
		t.Fatalf("SymbolizeStream: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"panic: boom",
		"main.boom(...)",
		"\tmain.go:25",
		"keep unrelated line",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("symbolized output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "???:0") {
		t.Fatalf("symbolized output did not replace ???:0 placeholder:\n%s", got)
	}
}
