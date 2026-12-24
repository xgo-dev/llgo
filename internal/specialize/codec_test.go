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

func TestCanSpecializeJSONStruct(t *testing.T) {
	const src = `package demo

type FlatOK struct {
	Name   string ` + "`json:\"name\"`" + `
	Count  int64  ` + "`json:\"count\"`" + `
	Flags  uint32 ` + "`json:\"flags\"`" + `
	Active bool   ` + "`json:\"active\"`" + `
	Dash   string ` + "`json:\"-,\"`" + `
	Skip   string ` + "`json:\"-\"`" + `
	DefaultName uint8
	hidden any
}

type CustomVal struct {
	Name string
}
func (CustomVal) MarshalJSON() ([]byte, error) { return []byte("{}"), nil }

type CustomPtr struct {
	Name string
}
func (*CustomPtr) MarshalJSON() ([]byte, error) { return []byte("{}"), nil }

type CustomText struct {
	Name string
}
func (CustomText) MarshalText() ([]byte, error) { return []byte("x"), nil }

type WithPtr struct {
	Name *string
}

type WithAny struct {
	Extra any
}

type WithEmptyIface struct {
	Extra interface{}
}

type Base struct {
	ID int
}

type WithEmbedded struct {
	Base
	Name string
}

type WithOmitEmpty struct {
	Name string ` + "`json:\"name,omitempty\"`" + `
}

type WithOmitZero struct {
	Count int ` + "`json:\"count,omitzero\"`" + `
}

type WithStringOpt struct {
	Count int ` + "`json:\"count,string\"`" + `
}

type WithFloat struct {
	Score float64
}

type WithSlice struct {
	Items []string
}

type WithByteSlice struct {
	Data []byte
}

type WithUint8Slice struct {
	Data []uint8
}

type WithFixedArray struct {
	Arr [4]int
}

type WithMap struct {
	M map[string]int
}

type WithChan struct {
	Ch chan int
}

type WithFunc struct {
	Fn func()
}

type CustomUnmarshal struct {
	Name string
}
func (*CustomUnmarshal) UnmarshalJSON(b []byte) error { return nil }

type CustomUnmarshalText struct {
	Name string
}
func (*CustomUnmarshalText) UnmarshalText(b []byte) error { return nil }

type SelfRec struct {
	Val  int
	Next []SelfRec
}

type MutA struct {
	B []MutB
}
type MutB struct {
	A MutA
}

type NestedChild struct {
	Code int ` + "`json:\"code\"`" + `
}

type WithNested struct {
	Child NestedChild   ` + "`json:\"child\"`" + `
	List  []NestedChild ` + "`json:\"list,omitempty\"`" + `
}

type MyStr string
type WithNamedPrim struct {
	Name MyStr
}

type WithDupJSONKey struct {
	A string ` + "`json:\"k\"`" + `
	B string ` + "`json:\"k\"`" + `
}

type Generic[T any] struct {
	V string
}
`
	_, files := parseTestFiles(t, map[string]string{"demo.go": src})

	spec, ok := CanSpecializeJSONStruct(files, "FlatOK")
	if !ok || spec == nil {
		t.Fatal("expected FlatOK to be eligible for JSON specialization")
	}
	wantFields := []JSONFieldSpec{
		{GoName: "Name", JSONName: "name", Kind: JSONPrimString, Type: JSONTypeSpec{Kind: JSONPrimString, Prim: primString, GoType: "string"}},
		{GoName: "Count", JSONName: "count", Kind: JSONPrimInt, Type: JSONTypeSpec{Kind: JSONPrimInt, Prim: primInt64, GoType: "int64"}},
		{GoName: "Flags", JSONName: "flags", Kind: JSONPrimUint, Type: JSONTypeSpec{Kind: JSONPrimUint, Prim: primUint32, GoType: "uint32"}},
		{GoName: "Active", JSONName: "active", Kind: JSONPrimBool, Type: JSONTypeSpec{Kind: JSONPrimBool, Prim: primBool, GoType: "bool"}},
		{GoName: "Dash", JSONName: "-", Kind: JSONPrimString, Type: JSONTypeSpec{Kind: JSONPrimString, Prim: primString, GoType: "string"}},
		{GoName: "DefaultName", JSONName: "DefaultName", Kind: JSONPrimUint, Type: JSONTypeSpec{Kind: JSONPrimUint, Prim: primUint8, GoType: "uint8"}},
	}
	if !slices.Equal(spec.Fields, wantFields) {
		t.Fatalf("FlatOK fields = %+v, want %+v", spec.Fields, wantFields)
	}

	accepted := []string{
		"WithOmitEmpty",
		"WithFloat",
		"WithSlice",
		"WithNested",
	}
	for _, name := range accepted {
		if sp, ok := CanSpecializeJSONStruct(files, name); !ok || sp == nil {
			t.Errorf("CanSpecializeJSONStruct(%q) = (%+v, %v), want eligible", name, sp, ok)
		}
	}

	rejected := []string{
		"CustomVal",
		"CustomPtr",
		"CustomText",
		"CustomUnmarshal",
		"CustomUnmarshalText",
		"WithPtr",
		"WithAny",
		"WithEmptyIface",
		"WithEmbedded",
		"WithOmitZero",
		"WithStringOpt",
		"WithByteSlice",
		"WithUint8Slice",
		"WithFixedArray",
		"WithMap",
		"WithChan",
		"WithFunc",
		"SelfRec",
		"MutA",
		"MutB",
		"WithNamedPrim",
		"WithDupJSONKey",
		"Generic",
		"DoesNotExist",
	}
	for _, name := range rejected {
		if sp, ok := CanSpecializeJSONStruct(files, name); ok || sp != nil {
			t.Errorf("CanSpecializeJSONStruct(%q) = (%+v, %v), want (nil, false)", name, sp, ok)
		}
	}
}

func TestJSONFlatStructSpecializationAndParity(t *testing.T) {
	const src = `package main

import encjson "encoding/json"

type Event struct {
	Msg    string ` + "`json:\"msg\"`" + `
	Neg    int64  ` + "`json:\"neg\"`" + `
	MaxU   uint64 ` + "`json:\"max_u\"`" + `
	Zero   int    ` + "`json:\"zero\"`" + `
	OK     bool   ` + "`json:\"ok\"`" + `
	Dash   string ` + "`json:\"-,\"`" + `
	Secret string ` + "`json:\"-\"`" + `
	plain  int
}

type Empty struct {
	hidden string
}

func main() {
	ev := Event{
		Msg:    "hello \"world\"\n\r\t\b\f\\<tag>&\x00\x1f\u2028\u2029\ufffd\u4f60\u597d",
		Neg:    -1 << 63,
		MaxU:   ^uint64(0),
		Zero:   0,
		OK:     true,
		Dash:   "lit",
		Secret: "must-not-appear",
		plain:  99,
	}
	b1, err1 := encjson.Marshal(ev)
	if err1 != nil {
		panic(err1)
	}
	b2, err2 := encjson.Marshal(Empty{hidden: "x"})
	if err2 != nil {
		panic(err2)
	}
	b3, err3 := encjson.Marshal(Event{OK: false})
	if err3 != nil {
		panic(err3)
	}
	println(string(b1))
	println(string(b2))
	println(string(b3))
}
`
	fset, files := parseTestFiles(t, map[string]string{"main.go": src})
	g := makeCodecStdGraph("encoding/json")

	res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
	if err != nil {
		t.Fatalf("AnalyzeAndRewrite failed: %v", err)
	}
	if res.Stats.JSONCallsRewritten != 3 {
		t.Fatalf("JSONCallsRewritten = %d, want 3", res.Stats.JSONCallsRewritten)
	}
	if !slices.Equal(res.PrunedImports, []string{"encoding/json"}) {
		t.Fatalf("PrunedImports = %v, want [encoding/json]", res.PrunedImports)
	}
	if res.Stats.PackagesPruned != 2 {
		t.Fatalf("PackagesPruned = %d, want 2 (encoding/json, reflect)", res.Stats.PackagesPruned)
	}
	if res.PrunedGraph.Node("encoding/json") != nil || res.PrunedGraph.Node("reflect") != nil {
		t.Fatal("PrunedGraph failed to prune encoding/json and reflect")
	}

	// Verify rewritten code type-checks with ZERO imports.
	typeCheckFiles(t, "example.com/app", res.FileSet, res.Files)

	// Verify byte-for-byte JSON parity against stdlib encoding/json.Marshal.
	wantOut, wantErr := runGoProgram(t, map[string][]byte{"main.go": []byte(src)})
	gotOut, gotErr := runGoProgram(t, res.Overlays)
	if gotOut != wantOut || gotErr != wantErr {
		t.Fatalf("JSON output mismatch:\ngot stdout=%q stderr=%q\nwant stdout=%q stderr=%q", gotOut, gotErr, wantOut, wantErr)
	}

	// Verify invalid UTF-8 is escaped to valid JSON (\ufffd) cleanly.
	if got := escapeJSONString("a\xff\xc2b"); got != `"a\ufffd\ufffdb"` {
		t.Fatalf("escapeJSONString invalid UTF-8 = %s, want %s", got, `"a\ufffd\ufffdb"`)
	}
}

func TestJSONNegativeSafety(t *testing.T) {
	tests := []struct {
		name         string
		src          string
		wantRewrites int
	}{
		{
			name: "CustomMarshalJSON",
			src: `package main
import "encoding/json"
type Custom struct{ Name string }
func (Custom) MarshalJSON() ([]byte, error) { return []byte(` + "`\"custom\"`" + `), nil }
func main() {
	_, _ = json.Marshal(Custom{Name: "a"})
}
`,
			wantRewrites: 0,
		},
		{
			name: "InterfaceField",
			src: `package main
import "encoding/json"
type Dynamic struct{ Val any }
func main() {
	_, _ = json.Marshal(Dynamic{Val: 1})
}
`,
			wantRewrites: 0,
		},
		{
			name: "CustomUnmarshalJSON",
			src: `package main
import "encoding/json"
type Custom struct{ Name string }
func (*Custom) UnmarshalJSON(b []byte) error { return nil }
func main() {
	var c Custom
	_, _ = json.Marshal(c)
	_ = json.Unmarshal([]byte("{}"), &c)
}
`,
			wantRewrites: 0,
		},
		{
			name: "ByteSliceFieldRejected",
			src: `package main
import "encoding/json"
type Blob struct{ Raw []byte }
func main() {
	b, _ := json.Marshal(Blob{Raw: []byte("abc")})
	var out Blob
	_ = json.Unmarshal(b, &out)
}
`,
			wantRewrites: 0,
		},
		{
			name: "OmitZeroAndStringTagRejected",
			src: `package main
import "encoding/json"
type Opt struct {
	A int ` + "`json:\"a,omitzero\"`" + `
}
type StrOpt struct {
	A int ` + "`json:\"a,string\"`" + `
}
func main() {
	_, _ = json.Marshal(Opt{})
	_, _ = json.Marshal(StrOpt{})
}
`,
			wantRewrites: 0,
		},
		{
			name: "FloatWithoutStrconvInGraphFallsBack",
			src: `package main
import "encoding/json"
type Metric struct{ Score float64 }
func main() {
	b, _ := json.Marshal(Metric{Score: 1.5})
	var m Metric
	_ = json.Unmarshal(b, &m)
}
`,
			wantRewrites: 0,
		},
		{
			name: "NonPointerUnmarshalAndDoublePtrRejected",
			src: `package main
import "encoding/json"
type User struct{ Name string }
func main() {
	var u User
	var p *User
	_ = json.Unmarshal([]byte(` + "`{}`" + `), u)
	_ = json.Unmarshal([]byte(` + "`{}`" + `), &p)
}
`,
			wantRewrites: 0,
		},
		{
			name: "MixedWithUnsupportedJSONCallKeepsJSON",
			src: `package main
import "encoding/json"
type User struct{ Name string }
func main() {
	u := User{Name: "a"}
	b, _ := json.Marshal(u)
	_ = json.Valid(b)
}
`,
			wantRewrites: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fset, files := parseTestFiles(t, map[string]string{"main.go": tc.src})
			g := makeCodecStdGraph("encoding/json")
			res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
			if err != nil {
				t.Fatalf("AnalyzeAndRewrite failed: %v", err)
			}
			if res.Stats.JSONCallsRewritten != tc.wantRewrites {
				t.Fatalf("JSONCallsRewritten = %d, want %d", res.Stats.JSONCallsRewritten, tc.wantRewrites)
			}
			if len(res.PrunedImports) != 0 {
				t.Fatalf("PrunedImports = %v, want empty", res.PrunedImports)
			}
			if res.PrunedGraph.Node("encoding/json") == nil || res.PrunedGraph.Node("reflect") == nil {
				t.Fatal("encoding/json or reflect was unexpectedly pruned")
			}
			typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, "*")
		})
	}
}
