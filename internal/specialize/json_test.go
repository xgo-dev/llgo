package specialize

import (
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/packages"
)

func makeJSONStdGraph(extraEntryImports []string, includeStrconv bool) *packages.Graph {
	entryImports := append([]string{"encoding/json", "runtime"}, extraEntryImports...)
	mainNode := &packages.GraphNode{
		ID:      "example.com/app",
		PkgPath: "example.com/app",
		Name:    "main",
		GoFiles: []string{"main.go"},
		Imports: entryImports,
	}
	jsonDeps := []string{"reflect"}
	if includeStrconv {
		jsonDeps = append(jsonDeps, "strconv")
	}
	jsonNode := &packages.GraphNode{ID: "encoding/json", PkgPath: "encoding/json", Imports: jsonDeps}
	reflectNode := &packages.GraphNode{ID: "reflect", PkgPath: "reflect"}
	runtimeNode := &packages.GraphNode{ID: "runtime", PkgPath: "runtime"}
	nodes := map[string]*packages.GraphNode{
		mainNode.ID:    mainNode,
		jsonNode.ID:    jsonNode,
		reflectNode.ID: reflectNode,
		runtimeNode.ID: runtimeNode,
	}
	if includeStrconv {
		nodes["strconv"] = &packages.GraphNode{ID: "strconv", PkgPath: "strconv"}
	}
	for _, imp := range extraEntryImports {
		if nodes[imp] == nil {
			nodes[imp] = &packages.GraphNode{ID: imp, PkgPath: imp}
		}
	}
	return &packages.Graph{
		Roots: []*packages.GraphNode{mainNode},
		Nodes: nodes,
	}
}

func TestJSONBasicMsgPrunesAllZeroStrconv(t *testing.T) {
	const src = `package main

import "encoding/json"

type Msg struct {
	Name  string ` + "`json:\"name\"`" + `
	Count int    ` + "`json:\"count\"`" + `
}

func main() {
	m := Msg{Name: "llgo", Count: 42}
	b1, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	b2, err := json.Marshal(&m)
	if err != nil {
		panic(err)
	}
	var nilMsg *Msg
	b3, err := json.Marshal(nilMsg)
	if err != nil {
		panic(err)
	}
	var out Msg
	if err := json.Unmarshal(b1, &out); err != nil {
		panic(err)
	}
	errNilDst := json.Unmarshal(b1, nilMsg)
	errNilData := json.Unmarshal(nil, &out)
	println(string(b1), string(b2), string(b3), out.Name, out.Count, errNilDst != nil, errNilData != nil)
}
`
	fset, files := parseTestFiles(t, map[string]string{"main.go": src})
	g := makeJSONStdGraph(nil, true)

	res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
	if err != nil {
		t.Fatalf("AnalyzeAndRewrite failed: %v", err)
	}
	if res.Stats.JSONCallsRewritten != 6 {
		t.Fatalf("JSONCallsRewritten = %d, want 6", res.Stats.JSONCallsRewritten)
	}
	if !slices.Equal(res.PrunedImports, []string{"encoding/json"}) {
		t.Fatalf("PrunedImports = %v, want [encoding/json]", res.PrunedImports)
	}
	// Non-float struct must prune encoding/json, reflect, AND strconv.
	for _, dead := range []string{"encoding/json", "reflect", "strconv"} {
		if res.PrunedGraph.Node(dead) != nil {
			t.Errorf("PrunedGraph unexpectedly retained %q for non-float Msg", dead)
		}
	}
	if res.Stats.PackagesPruned != 3 {
		t.Fatalf("PackagesPruned = %d, want 3", res.Stats.PackagesPruned)
	}
	helperSrc := string(res.Overlays["zz_llgo_specialize_gen.go"])
	if strings.Contains(helperSrc, `"strconv"`) {
		t.Fatalf("non-float helper unexpectedly imported strconv:\n%s", helperSrc)
	}

	// Must type-check with ZERO imports.
	typeCheckFiles(t, "example.com/app", res.FileSet, res.Files)

	wantOut, wantErr := runGoProgram(t, map[string][]byte{"main.go": []byte(src)})
	gotOut, gotErr := runGoProgram(t, res.Overlays)
	if gotOut != wantOut || gotErr != wantErr {
		t.Fatalf("Msg parity mismatch:\ngot stdout=%q stderr=%q\nwant stdout=%q stderr=%q", gotOut, gotErr, wantOut, wantErr)
	}
}

func TestJSONPerfSuiteItemRoundTripParity(t *testing.T) {
	const src = `package main

import (
	"encoding/json"
	"math"
)

type Item struct {
	ID    int      ` + "`json:\"id\"`" + `
	Name  string   ` + "`json:\"name\"`" + `
	Score float64  ` + "`json:\"score\"`" + `
	Tags  []string ` + "`json:\"tags\"`" + `
	OK    bool     ` + "`json:\"ok\"`" + `
}

type FloatPair struct {
	F32 float32 ` + "`json:\"f32\"`" + `
	F64 float64 ` + "`json:\"f64\"`" + `
}

func main() {
	sample := Item{
		ID:    12345,
		Name:  "llgo-benchmark-item",
		Score: 98.765,
		Tags:  []string{"go", "llvm", "compiler", "fast"},
		OK:    true,
	}
	total := 0
	for i := 0; i < 8; i++ {
		b, err := json.Marshal(sample)
		if err != nil {
			panic(err)
		}
		var out Item
		if err := json.Unmarshal(b, &out); err != nil {
			panic(err)
		}
		if i == 0 {
			println(string(b))
			println(out.ID, out.Name, len(out.Tags), out.Tags[0], out.Tags[3], out.OK)
		}
		total += len(b) + out.ID
	}
	println("total:", total)

	// Nil slice vs empty non-nil slice.
	bNil, err := json.Marshal(&Item{ID: 1, Name: "nil-tags", Tags: nil})
	if err != nil {
		panic(err)
	}
	bEmpty, err := json.Marshal(Item{ID: 2, Name: "empty-tags", Tags: []string{}})
	if err != nil {
		panic(err)
	}
	var outNil, outEmpty Item
	outNil.Tags = []string{"stale"}
	if err := json.Unmarshal(bNil, &outNil); err != nil {
		panic(err)
	}
	if err := json.Unmarshal(bEmpty, &outEmpty); err != nil {
		panic(err)
	}
	println(string(bNil), outNil.Tags == nil, string(bEmpty), outEmpty.Tags == nil, len(outEmpty.Tags))

	// Float formatting cutoffs and special values (ES6 rules + NaN/Inf errors).
	pairs := []FloatPair{
		{F32: 0, F64: 0},
		{F32: float32(math.Copysign(0, -1)), F64: math.Copysign(0, -1)},
		{F32: 1e-6, F64: 1e-6},
		{F32: 1e-7, F64: 1e-7},
		{F32: 1e-9, F64: 1e-9},
		{F32: 1e-12, F64: 1e-12},
		{F32: 1e20, F64: 1e20},
		{F32: 1e21, F64: 1e21},
		{F32: -3.25, F64: -123456.789},
	}
	for i := range pairs {
		fp := pairs[i]
		b, err := json.Marshal(fp)
		if err != nil {
			panic(err)
		}
		var dec FloatPair
		if err := json.Unmarshal(b, &dec); err != nil {
			panic(err)
		}
		println(string(b), dec.F32 == fp.F32, dec.F64 == fp.F64)
	}
	_, errNaN := json.Marshal(FloatPair{F64: math.NaN()})
	_, errPosInf := json.Marshal(FloatPair{F64: math.Inf(1)})
	_, errNegInf := json.Marshal(FloatPair{F32: float32(math.Inf(-1))})
	println("floatErrs:", errNaN != nil, errPosInf != nil, errNegInf != nil)
}
`
	fset, files := parseTestFiles(t, map[string]string{"main.go": src})
	g := makeJSONStdGraph([]string{"math"}, true)

	res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
	if err != nil {
		t.Fatalf("AnalyzeAndRewrite failed: %v", err)
	}
	if res.Stats.JSONCallsRewritten != 11 {
		t.Fatalf("JSONCallsRewritten = %d, want 11", res.Stats.JSONCallsRewritten)
	}
	if !slices.Equal(res.PrunedImports, []string{"encoding/json"}) {
		t.Fatalf("PrunedImports = %v, want [encoding/json]", res.PrunedImports)
	}
	if res.PrunedGraph.Node("encoding/json") != nil || res.PrunedGraph.Node("reflect") != nil {
		t.Fatal("PrunedGraph failed to prune encoding/json and reflect")
	}
	if res.PrunedGraph.Node("strconv") == nil {
		t.Fatal("PrunedGraph unexpectedly dropped strconv needed for float fields")
	}

	typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, "math", "strconv")

	wantOut, wantErr := runGoProgram(t, map[string][]byte{"main.go": []byte(src)})
	gotOut, gotErr := runGoProgram(t, res.Overlays)
	if gotOut != wantOut || gotErr != wantErr {
		t.Fatalf("Item parity mismatch:\ngot stdout=%q stderr=%q\nwant stdout=%q stderr=%q", gotOut, gotErr, wantOut, wantErr)
	}
}

func TestJSONRichSchemaAndUnmarshalEdgeCasesParity(t *testing.T) {
	const src = `package main

import (
	"encoding/json"
	"math"
)

type AllInts struct {
	I   int     ` + "`json:\"i\"`" + `
	I8  int8    ` + "`json:\"i8\"`" + `
	I16 int16   ` + "`json:\"i16\"`" + `
	I32 int32   ` + "`json:\"i32\"`" + `
	R   rune    ` + "`json:\"r\"`" + `
	I64 int64   ` + "`json:\"i64\"`" + `
	U   uint    ` + "`json:\"u\"`" + `
	U8  uint8   ` + "`json:\"u8\"`" + `
	B   byte    ` + "`json:\"b\"`" + `
	U16 uint16  ` + "`json:\"u16\"`" + `
	U32 uint32  ` + "`json:\"u32\"`" + `
	U64 uint64  ` + "`json:\"u64\"`" + `
	UP  uintptr ` + "`json:\"up\"`" + `
}

type Leaf struct {
	Code int    ` + "`json:\"code\"`" + `
	Note string ` + "`json:\"note,omitempty\"`" + `
}

type Empty struct {
	hidden int
}

type SingleOmit struct {
	Only string ` + "`json:\"only,omitempty\"`" + `
}

type Complex struct {
	A     string     ` + "`json:\"a,omitempty\"`" + `
	B     int        ` + "`json:\",omitempty\"`" + `
	C     bool       ` + "`json:\"c,omitempty\"`" + `
	D     float64    ` + "`json:\"d,omitempty\"`" + `
	Tags  []string   ` + "`json:\"tags,omitempty\"`" + `
	Nums  []int64    ` + "`json:\"nums\"`" + `
	Mat   [][]string ` + "`json:\"mat\"`" + `
	First Leaf       ` + "`json:\"first,omitempty\"`" + `
	Items []Leaf     ` + "`json:\"items\"`" + `
	Zero  Empty      ` + "`json:\"zero\"`" + `
}

type Folded struct {
	Lower int ` + "`json:\"foo\"`" + `
	Upper int ` + "`json:\"FOO\"`" + `
	Dash  int ` + "`json:\"-,\"`" + `
}

func makeLeafBytes() []byte {
	return []byte("{\"code\":7,\"note\":\"from-fn\"}")
}

func main() {
	// 1. All integer bounds round-trip.
	ai := AllInts{
		I: -123456, I8: -128, I16: -32768, I32: -2147483648, R: 0x4f60, I64: -1 << 63,
		U: 42, U8: 255, B: 17, U16: 65535, U32: 4294967295, U64: ^uint64(0), UP: 999,
	}
	bAI, err := json.Marshal(ai)
	if err != nil {
		panic(err)
	}
	var aiOut AllInts
	if err := json.Unmarshal(bAI, &aiOut); err != nil {
		panic(err)
	}
	println("allints:", string(bAI), ai == aiOut)

	// 2. OmitEmpty (zero, -0.0, empty slice, struct NEVER omitted, single field).
	cEmpty := Complex{
		D:    math.Copysign(0, -1),
		Tags: []string{},
		Nums: []int64{},
		Mat:  [][]string{nil, {}, {"x"}},
	}
	bCE, err := json.Marshal(cEmpty)
	if err != nil {
		panic(err)
	}
	bSO0, err := json.Marshal(SingleOmit{})
	if err != nil {
		panic(err)
	}
	bSO1, err := json.Marshal(SingleOmit{Only: "hi"})
	if err != nil {
		panic(err)
	}
	println("omit:", string(bCE), string(bSO0), string(bSO1))
	_, errOmitNaN := json.Marshal(Complex{D: math.NaN()})
	println("omitNaN:", errOmitNaN != nil)

	// 3. Full nested + slice round-trip.
	full := Complex{
		A:     "a<>&\"\\\n\t\x00\u2028\u2029",
		B:     9,
		C:     true,
		D:     2.5,
		Tags:  []string{"t1", "t2"},
		Nums:  []int64{-5, 0, 5},
		Mat:   [][]string{{"p", "q"}, nil, {}},
		First: Leaf{Code: 10, Note: "leaf1"},
		Items: []Leaf{{Code: 1}, {Code: 2, Note: "two"}},
	}
	bFull, err := json.Marshal(full)
	if err != nil {
		panic(err)
	}
	var fullOut Complex
	if err := json.Unmarshal(bFull, &fullOut); err != nil {
		panic(err)
	}
	bFull2, err := json.Marshal(&fullOut)
	if err != nil {
		panic(err)
	}
	println("fullMatch:", string(bFull) == string(bFull2), string(bFull))

	// 4. Top-level null, field-level null, partial nested update, unknown nested fields.
	keep := Complex{A: "keep", B: 7, C: true, D: 1.25, Tags: []string{"old"}, First: Leaf{Code: 55, Note: "stay"}}
	if err := json.Unmarshal([]byte("  \t\r\n null \n "), &keep); err != nil {
		panic(err)
	}
	println("afterNull:", keep.A, keep.B, keep.C, len(keep.Tags), keep.First.Code, keep.First.Note)

	rawMixed := []byte("{\n" +
		"  \"unknownObj\": {\"x\": [1, -2.5e+3, true, false, null, \"esc\\\"\\\\\\/\\b\\f\\n\\r\\t\\u0041\"], \"empty\": {}, \"arr\": []},\n" +
		"  \"a\": null,\n" +
		"  \"B\": -0,\n" +
		"  \"c\": null,\n" +
		"  \"d\": null,\n" +
		"  \"tags\": null,\n" +
		"  \"first\": {\"code\": 88},\n" +
		"  \"zero\": {\"ignored\": [1, 2, 3]},\n" +
		"  \"\\u006eums\": [10, null, 20],\n" +
		"  \"\\u006eums\": [30, 40]\n" +
		"}")
	if err := json.Unmarshal(rawMixed, &keep); err != nil {
		panic(err)
	}
	println("afterMixed:", keep.A, keep.B, keep.C, keep.Tags == nil, keep.First.Code, keep.First.Note, len(keep.Nums), keep.Nums[0], keep.Nums[1])

	// 5. Case-insensitive key precedence & escaped strings (surrogate pairs + invalid UTF-8).
	var f1, f2, f3 Folded
	if err := json.Unmarshal([]byte("{\"foo\":1,\"FOO\":2,\"-\":3}"), &f1); err != nil {
		panic(err)
	}
	if err := json.Unmarshal([]byte("{\"Foo\":9}"), &f2); err != nil {
		panic(err)
	}
	if err := json.Unmarshal([]byte("{\"fOo\":4,\"FOO\":5}"), &f3); err != nil {
		panic(err)
	}
	println("folded:", f1.Lower, f1.Upper, f1.Dash, f2.Lower, f2.Upper, f3.Lower, f3.Upper)

	var esc Leaf
	rawEsc := append([]byte("{\"note\":\"a\\\"\\\\\\/\\b\\f\\n\\r\\t\\u0000\\u4f60\\u597d\\uD83D\\uDE00\\uD83D\\u0041\\uDC00\\uD83D\\uD83D\\uDE00"), 0xe4, 0xbd, 0xa0, 0xff, 0xc2, '"', '}')
	if err := json.Unmarshal(rawEsc, &esc); err != nil {
		panic(err)
	}
	bEsc, err := json.Marshal(esc)
	if err != nil {
		panic(err)
	}
	println("esc:", string(bEsc))

	// 6. Helper function returning []byte, new(Leaf), and var b, err = json.Marshal.
	leafPtr := new(Leaf)
	if err := json.Unmarshal(makeLeafBytes(), leafPtr); err != nil {
		panic(err)
	}
	var bVar, errVar = json.Marshal(*leafPtr)
	if errVar != nil {
		panic(errVar)
	}
	println("fnLeaf:", string(bVar))
}
`
	fset, files := parseTestFiles(t, map[string]string{"main.go": src})
	g := makeJSONStdGraph([]string{"math"}, true)

	res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
	if err != nil {
		t.Fatalf("AnalyzeAndRewrite failed: %v", err)
	}
	if !slices.Equal(res.PrunedImports, []string{"encoding/json"}) {
		t.Fatalf("PrunedImports = %v, want [encoding/json]\nrewritten:\n%s", res.PrunedImports, string(res.Overlays["main.go"]))
	}
	if res.PrunedGraph.Node("encoding/json") != nil || res.PrunedGraph.Node("reflect") != nil {
		t.Fatal("PrunedGraph failed to prune encoding/json and reflect")
	}

	typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, "math", "strconv")

	wantOut, wantErr := runGoProgram(t, map[string][]byte{"main.go": []byte(src)})
	gotOut, gotErr := runGoProgram(t, res.Overlays)
	if gotOut != wantOut || gotErr != wantErr {
		t.Fatalf("Rich schema parity mismatch:\n--- got stdout ---\n%s\n--- want stdout ---\n%s\n--- got stderr ---\n%s\n--- want stderr ---\n%s",
			gotOut, wantOut, gotErr, wantErr)
	}
}

func TestJSONErrorParityAndNoPanic(t *testing.T) {
	const src = `package main

import "encoding/json"

type Box struct {
	I8   int8     ` + "`json:\"i8\"`" + `
	I64  int64    ` + "`json:\"i64\"`" + `
	U8   uint8    ` + "`json:\"u8\"`" + `
	U64  uint64   ` + "`json:\"u64\"`" + `
	F32  float32  ` + "`json:\"f32\"`" + `
	F64  float64  ` + "`json:\"f64\"`" + `
	Name string   ` + "`json:\"name\"`" + `
	OK   bool     ` + "`json:\"ok\"`" + `
	Tags []string ` + "`json:\"tags\"`" + `
	Sub  SubBox   ` + "`json:\"sub\"`" + `
}

type SubBox struct {
	V int ` + "`json:\"v\"`" + `
}

func main() {
	badInputs := []string{
		"",
		"   \t\r\n",
		"{",
		"}",
		"[]",
		"\"str\"",
		"123",
		"true",
		"nullx",
		"null 1",
		"{} extra",
		"{\"i8\":1,}",
		"{,\"i8\":1}",
		"{\"i8\":}",
		"{\"i8\" 1}",
		"{\"i8\":128}",
		"{\"i8\":-129}",
		"{\"i64\":9223372036854775808}",
		"{\"i64\":-9223372036854775809}",
		"{\"i64\":01}",
		"{\"i64\":-01}",
		"{\"i64\":1.0}",
		"{\"i64\":1.5}",
		"{\"i64\":1e2}",
		"{\"i64\":\"1\"}",
		"{\"u8\":256}",
		"{\"u8\":-1}",
		"{\"u8\":-0}",
		"{\"u64\":18446744073709551616}",
		"{\"f32\":1e39}",
		"{\"f64\":1e309}",
		"{\"f64\":1.}",
		"{\"f64\":.5}",
		"{\"f64\":+1}",
		"{\"f64\":01}",
		"{\"f64\":1e}",
		"{\"f64\":1e+}",
		"{\"f64\":NaN}",
		"{\"name\":123}",
		"{\"name\":\"unterminated}",
		"{\"name\":\"a\nb\"}",
		"{\"name\":\"\x00\"}",
		"{\"name\":\"\\x\"}",
		"{\"name\":\"\\'\"}",
		"{\"name\":\"\\u123\"}",
		"{\"name\":\"\\u123g\"}",
		"{\"name\":\"\\uD83D\\uZZZZ\"}",
		"{\"ok\":1}",
		"{\"ok\":truex}",
		"{\"ok\":fals}",
		"{\"tags\":{}}",
		"{\"tags\":[\"a\",]}",
		"{\"tags\":[,\"a\"]}",
		"{\"tags\":[1]}",
		"{\"sub\":[]}",
		"{\"sub\":{\"v\":\"bad\"}}",
		"{\"unknown\":[1,]}",
		"{\"unknown\":\"\x01\"}",
		"{\"unknown\":01}",
		"{\"unknown\":truex}",
		"{\"unknown\":{\"a\":1,}}",
		"{\"unknown\":1.}",
	}
	for i := range badInputs {
		var b Box
		err := json.Unmarshal([]byte(badInputs[i]), &b)
		println(i, err != nil)
	}

	// Truncated prefixes of a valid payload must all return errors without panicking.
	valid := "{\"i8\":1,\"name\":\"hi\\n\\u0041\",\"f64\":1.5,\"ok\":true,\"tags\":[\"a\",\"b\"],\"sub\":{\"v\":9},\"extra\":{\"k\":[1,2]}}"
	truncErrs := 0
	for k := 0; k < len(valid); k++ {
		var b Box
		if err := json.Unmarshal([]byte(valid[:k]), &b); err != nil {
			truncErrs++
		}
	}
	println("trunc:", truncErrs, len(valid))

	// Deeply nested unknown value must error cleanly without stack overflow.
	deep := make([]byte, 0, 20030)
	deep = append(deep, "{\"u\":"...)
	for i := 0; i < 10005; i++ {
		deep = append(deep, '[')
	}
	for i := 0; i < 10005; i++ {
		deep = append(deep, ']')
	}
	deep = append(deep, '}')
	var db Box
	println("deepErr:", json.Unmarshal(deep, &db) != nil)
}
`
	fset, files := parseTestFiles(t, map[string]string{"main.go": src})
	g := makeJSONStdGraph(nil, true)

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
	if res.PrunedGraph.Node("encoding/json") != nil || res.PrunedGraph.Node("reflect") != nil {
		t.Fatal("PrunedGraph failed to prune encoding/json and reflect")
	}

	typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, "strconv")

	wantOut, wantErr := runGoProgram(t, map[string][]byte{"main.go": []byte(src)})
	gotOut, gotErr := runGoProgram(t, res.Overlays)
	if gotOut != wantOut || gotErr != wantErr {
		t.Fatalf("Error parity mismatch:\n--- got stdout ---\n%s\n--- want stdout ---\n%s\n--- got stderr ---\n%s\n--- want stderr ---\n%s",
			gotOut, wantOut, gotErr, wantErr)
	}
}

func TestJSONShadowingAndLocalTypeSafety(t *testing.T) {
	tests := []struct {
		name         string
		src          string
		wantRewrites int
	}{
		{
			name: "LocalTypeShadowsPkgStruct",
			src: `package main
import "encoding/json"
type User struct{ Name string }
func main() {
	type User struct{ Val any }
	var u User
	b, _ := json.Marshal(u)
	_ = json.Unmarshal(b, &u)
}
`,
			wantRewrites: 0,
		},
		{
			name: "ShadowedStrconvHelperAliasBlocksFloat",
			src: `package main
import "encoding/json"
var __llgo_spec_strconv = 1
type Metric struct{ Score float64 }
func main() {
	_ = __llgo_spec_strconv
	b, _ := json.Marshal(Metric{Score: 1.5})
	var m Metric
	_ = json.Unmarshal(b, &m)
}
`,
			wantRewrites: 0,
		},
		{
			name: "ShadowedInt8BlocksStruct",
			src: `package main
import "encoding/json"
type int8 int
type Small struct{ N int8 }
func main() {
	var s Small
	_, _ = json.Marshal(s)
	_ = json.Unmarshal([]byte("{}"), &s)
}
`,
			wantRewrites: 0,
		},
		{
			name: "NonASCIIJSONKeyMarshalOKUnmarshalFallback",
			src: `package main
import "encoding/json"
type NonASCII struct {
	V int ` + "`json:\"\\u00e9\"`" + `
}
func main() {
	b, _ := json.Marshal(NonASCII{V: 1})
	var out NonASCII
	_ = json.Unmarshal(b, &out)
}
`,
			wantRewrites: 1,
		},
		{
			name: "CustomMarshalerInterfaceByteSliceAndNonPtrRejected",
			src: `package main
import "encoding/json"
type Custom struct{ Name string }
func (Custom) MarshalJSON() ([]byte, error) { return []byte("{}"), nil }
type Dyn struct{ Val any }
type Blob struct{ Raw []byte }
type Opt struct{ A int ` + "`json:\"a,omitzero\"`" + ` }
type User struct{ Name string }
func main() {
	_, _ = json.Marshal(Custom{Name: "a"})
	_, _ = json.Marshal(Dyn{Val: 1})
	_, _ = json.Marshal(Blob{Raw: []byte("x")})
	_, _ = json.Marshal(Opt{})
	var u User
	var p *User
	_ = json.Unmarshal([]byte("{}"), u)
	_ = json.Unmarshal([]byte("{}"), &p)
}
`,
			wantRewrites: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fset, files := parseTestFiles(t, map[string]string{"main.go": tc.src})
			g := makeJSONStdGraph(nil, true)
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
			typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, "*")
		})
	}
}
