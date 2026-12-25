package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func TestWave5D1SourcePositions(t *testing.T) {
	const src = `package pospkg

type I interface {
	M()
}

var sink int
var sinkS []int
var sinkB byte
var sinkStr string

var initVal = helper() // line 12

func helper() int { return 7 }

func deferClosingBrace() {
	defer func() {
		sink = 1
	}()
} // line 20

func indexAndSliceLbrack(s []int, a [3]int, pa *[3]int, str string, i int) {
	sink = s /*line :901:1*/ [ /*line :101:1*/ i]
	sink = a /*line :902:1*/ [ /*line :102:1*/ i]
	sink = pa /*line :903:1*/ [ /*line :103:1*/ i]
	sinkB = str /*line :904:1*/ [ /*line :104:1*/ i]
	sinkS = s /*line :905:1*/ [ /*line :105:1*/ i:]
	sinkS = a /*line :906:1*/ [: /*line :106:1*/ i]
	sinkStr = str /*line :907:1*/ [ /*line :107:1*/ i:]
}

//line /tmp/pospkg.go:50
func multilineIface(v I) {
	v.
		M() // line 52
}

func lineDirectives() {
//line :1
	_ = helper()
//line custom.go:42
	_ = helper()
}
`
	pkg := buildGoIRFromNamedSrc(t, "example.com/pospkg", "/tmp/pospkg.go", src)

	// 1. //line :1 preserves file "??" and line 1.
	fnLD := pkg.Func("example.com/pospkg.lineDirectives")
	if !fnLD.IsDefined() {
		t.Fatal("missing lineDirectives")
	}
	var sawUnknownFile, sawCustomFile bool
	for bi := range fnLD.NumBlocks() {
		b := fnLD.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() != goir.OpCall {
				continue
			}
			f, ln, _ := pkg.ResolveLoc(v.Loc())
			if f == "??" && ln == 1 {
				sawUnknownFile = true
			}
			if f == "/tmp/custom.go" && ln == 42 {
				sawCustomFile = true
			}
		}
	}
	if !sawUnknownFile || !sawCustomFile {
		t.Fatalf("line directives mismatch: sawUnknown=%v sawCustom=%v", sawUnknownFile, sawCustomFile)
	}

	// 2. OpDeferRun carries closing brace line 20.
	fnDef := pkg.Func("example.com/pospkg.deferClosingBrace")
	var sawDeferRunLine uint32
	for bi := range fnDef.NumBlocks() {
		b := fnDef.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpDeferRun {
				_, ln, _ := pkg.ResolveLoc(v.Loc())
				sawDeferRunLine = ln
			}
		}
	}
	if sawDeferRunLine != 20 {
		t.Fatalf("OpDeferRun line = %d, want 20", sawDeferRunLine)
	}

	// 3. pkg.init carries line 12 on its declaration Loc.
	fnInit := pkg.Func("example.com/pospkg.init")
	if !fnInit.IsDefined() {
		t.Fatal("missing pkg.init")
	}
	if _, ln, _ := pkg.ResolveLoc(fnInit.Loc()); ln != 12 {
		t.Fatalf("pkg.init Loc line = %d, want 12", ln)
	}

	// 4. All OpBoundsCheck / OpSliceBoundsCheck carry the '[' token line (901..907).
	fnIdx := pkg.Func("example.com/pospkg.indexAndSliceLbrack")
	seenLines := make(map[uint32]bool)
	for bi := range fnIdx.NumBlocks() {
		b := fnIdx.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpBoundsCheck || v.Op() == goir.OpSliceBoundsCheck {
				_, ln, _ := pkg.ResolveLoc(v.Loc())
				seenLines[ln] = true
			}
		}
	}
	for want := uint32(901); want <= 907; want++ {
		if !seenLines[want] {
			t.Errorf("missing bounds/slice check at '[' line %d (saw %v)", want, seenLines)
		}
	}

	// 5. Multiline v.\n M() OpIfaceCall carries line of M() (not v.).
	fnIfc := pkg.Func("example.com/pospkg.multilineIface")
	var ifaceCallLine uint32
	for bi := range fnIfc.NumBlocks() {
		b := fnIfc.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpIfaceCall {
				_, ln, _ := pkg.ResolveLoc(v.Loc())
				ifaceCallLine = ln
			}
		}
	}
	if ifaceCallLine != 52 {
		t.Fatalf("multiline OpIfaceCall line = %d, want 52", ifaceCallLine)
	}
}
