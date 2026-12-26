package specialize

import (
	"slices"
	"testing"
)

func TestBinaryFixedEndianSpecialization(t *testing.T) {
	const src = `package main

import (
	bin "encoding/binary"
)

var evalCount int

func nextBuf(b []byte) []byte {
	evalCount++
	return b
}

func testShortPanic() (panicked bool) {
	defer func() {
		if recover() != nil {
			panicked = true
		}
	}()
	_ = bin.LittleEndian.Uint32([]byte{1, 2})
	return false
}

func main() {
	var b2 [2]byte
	var b4 [4]byte
	var b8 [8]byte

	bin.LittleEndian.PutUint16(nextBuf(b2[:]), 0x1234)
	u16le := bin.LittleEndian.Uint16(nextBuf(b2[:]))

	bin.BigEndian.PutUint16(b2[:], 0x1234)
	u16be := bin.BigEndian.Uint16(b2[:])

	bin.LittleEndian.PutUint32(nextBuf(b4[:]), 0x89abcdef)
	u32le := bin.LittleEndian.Uint32(nextBuf(b4[:]))

	bin.BigEndian.PutUint32(b4[:], 0x89abcdef)
	u32be := bin.BigEndian.Uint32(b4[:])

	bin.LittleEndian.PutUint64(b8[:], 0x0102030405060708)
	u64le := bin.LittleEndian.Uint64(b8[:])

	bin.BigEndian.PutUint64(b8[:], 0x0102030405060708)
	u64be := bin.BigEndian.Uint64(b8[:])

	println(u16le, u16be, u32le, u32be, u64le, u64be, b8[0], b8[7], evalCount, testShortPanic())
}
`
	fset, files := parseTestFiles(t, map[string]string{"main.go": src})
	g := makeCodecStdGraph("encoding/binary")

	res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
	if err != nil {
		t.Fatalf("AnalyzeAndRewrite failed: %v", err)
	}
	if res.Stats.BinaryCallsRewritten != 13 {
		t.Fatalf("BinaryCallsRewritten = %d, want 13", res.Stats.BinaryCallsRewritten)
	}
	if !slices.Equal(res.PrunedImports, []string{"encoding/binary"}) {
		t.Fatalf("PrunedImports = %v, want [encoding/binary]", res.PrunedImports)
	}
	if res.Stats.PackagesPruned != 2 {
		t.Fatalf("PackagesPruned = %d, want 2 (encoding/binary, reflect)", res.Stats.PackagesPruned)
	}
	if res.PrunedGraph.Node("encoding/binary") != nil || res.PrunedGraph.Node("reflect") != nil {
		t.Fatal("PrunedGraph failed to prune encoding/binary and reflect")
	}

	// Verify rewritten code type-checks with ZERO imports.
	typeCheckFiles(t, "example.com/app", res.FileSet, res.Files)

	// Verify runtime behavior (including single-evaluation and short-slice panic) matches stdlib.
	wantOut, wantErr := runGoProgram(t, map[string][]byte{"main.go": []byte(src)})
	gotOut, gotErr := runGoProgram(t, res.Overlays)
	if gotOut != wantOut || gotErr != wantErr {
		t.Fatalf("binary output mismatch:\ngot stdout=%q stderr=%q\nwant stdout=%q stderr=%q", gotOut, gotErr, wantOut, wantErr)
	}
}

func TestBinaryNegativeSafety(t *testing.T) {
	tests := []struct {
		name         string
		src          string
		wantRewrites int
	}{
		{
			name: "BinaryReadBlocksPruning",
			src: `package main
import (
	"bytes"
	"encoding/binary"
)
func main() {
	var v uint32
	_ = binary.Read(bytes.NewReader([]byte{1, 2, 3, 4}), binary.LittleEndian, &v)
	_ = binary.LittleEndian.Uint32([]byte{1, 2, 3, 4})
}
`,
			wantRewrites: 0,
		},
		{
			name: "BinaryWriteBlocksPruning",
			src: `package main
import (
	"bytes"
	"encoding/binary"
)
func main() {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, uint16(7))
	_ = binary.BigEndian.Uint16([]byte{0, 7})
}
`,
			wantRewrites: 0,
		},
		{
			name: "ByteOrderValueBlocksPruning",
			src: `package main
import "encoding/binary"
func main() {
	var order binary.ByteOrder = binary.LittleEndian
	_ = order.Uint16([]byte{1, 0})
}
`,
			wantRewrites: 0,
		},
		{
			name: "ShadowedBinary",
			src: `package main
import "encoding/binary"
type fakeOrder struct{}
func (fakeOrder) Uint32(b []byte) uint32 { return 0 }
type fakeBin struct{ LittleEndian fakeOrder }
func main() {
	_ = binary.BigEndian
	binary := fakeBin{}
	_ = binary.LittleEndian.Uint32([]byte{1, 2, 3, 4})
}
`,
			wantRewrites: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fset, files := parseTestFiles(t, map[string]string{"main.go": tc.src})
			g := makeCodecStdGraph("encoding/binary")
			res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
			if err != nil {
				t.Fatalf("AnalyzeAndRewrite failed: %v", err)
			}
			if res.Stats.BinaryCallsRewritten != tc.wantRewrites {
				t.Fatalf("BinaryCallsRewritten = %d, want %d", res.Stats.BinaryCallsRewritten, tc.wantRewrites)
			}
			if len(res.PrunedImports) != 0 {
				t.Fatalf("PrunedImports = %v, want empty", res.PrunedImports)
			}
			if res.PrunedGraph.Node("encoding/binary") == nil || res.PrunedGraph.Node("reflect") == nil {
				t.Fatal("encoding/binary or reflect was unexpectedly pruned")
			}
		})
	}
}
