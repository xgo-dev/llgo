package pgo

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadHotFunctions(t *testing.T) {
	profile := buildTestProfile()
	gz := gzipBytes(t, profile)
	path := filepath.Join(t.TempDir(), "cpu.pgo")
	if err := os.WriteFile(path, gz, 0600); err != nil {
		t.Fatal(err)
	}
	p, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if p.Total() != 100 {
		t.Fatalf("total = %d, want 100", p.Total())
	}
	if !p.Hot("bytes.WriteByte") {
		t.Fatal("bytes.WriteByte is not hot")
	}
	if got := p.Weight("bytes.WriteByte"); got != 100 {
		t.Fatalf("bytes.WriteByte weight = %d, want 100", got)
	}
	if p.Hot("main.main") {
		t.Fatal("main.main is a caller, not a leaf; it must not be hot")
	}
	if p.Digest() == "" {
		t.Fatal("empty profile digest")
	}
}

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"bytes.(*Buffer).WriteByte":                                  "bytes.WriteByte",
		"encoding/xml.(*Decoder).text":                               "encoding/xml.text",
		"github.com/xgo-dev/llgo/runtime/internal/runtime.NewSlice2": "github.com/xgo-dev/llgo/runtime/internal/runtime.NewSlice2",
		"main.main":         "main.main",
		"":                  "",
		"funcwith[noslash]": "",
	} {
		if got := normalize(in); got != want {
			t.Errorf("normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func buildTestProfile() []byte {
	var b []byte
	// string table: index 0 empty, 1 WriteByte, 2 main.main.
	for _, s := range []string{"", "bytes.(*Buffer).WriteByte", "main.main"} {
		b = pbField(b, 6, []byte(s))
	}
	// function id 1 -> string 1; function id 2 -> string 2.
	b = pbField(b, 5, append(pbVarintField(nil, 1, 1), pbVarintField(nil, 2, 1)...))
	b = pbField(b, 5, append(pbVarintField(nil, 1, 2), pbVarintField(nil, 2, 2)...))
	// location id 1 -> function 1; location id 2 -> function 2.
	b = pbField(b, 4, append(pbVarintField(nil, 1, 1), pbField(nil, 4, pbVarintField(nil, 1, 1))...))
	b = pbField(b, 4, append(pbVarintField(nil, 1, 2), pbField(nil, 4, pbVarintField(nil, 1, 2))...))
	// sample: locations [1,2], values [50,100]. The parser uses the last
	// value (cpu) and the leaf location (1).
	sample := append(pbPackedField(nil, 1, 1, 2), pbPackedField(nil, 2, 50, 100)...)
	b = pbField(b, 2, sample)
	return b
}

func pbField(b []byte, field int, data []byte) []byte {
	b = pbVarint(b, uint64(field<<3|2))
	b = pbVarint(b, uint64(len(data)))
	return append(b, data...)
}

func pbVarintField(b []byte, field int, v uint64) []byte {
	b = pbVarint(b, uint64(field<<3))
	return pbVarint(b, v)
}

func pbPackedField(b []byte, field int, values ...uint64) []byte {
	var payload []byte
	for _, v := range values {
		payload = pbVarint(payload, v)
	}
	return pbField(b, field, payload)
}

func pbVarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
