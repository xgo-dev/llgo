package cl

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/optlevel"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
)

func TestSmallCheckedLeaf(t *testing.T) {
	src := `package packet
func At(s []byte, i int) byte { return s[i] }
func Head(s []byte, n int) []byte { return s[:n] }
func Plain(x int) int { return x + 1 }
//go:noinline
func Keep(s []byte, i int) byte { return s[i] }
func WithCall(s []byte, i int) byte { return s[Plain(i)] }
func WithAppend(s []byte, i int) []byte { return append(s, s[i]) }
func Receive(s []byte, ch chan byte) byte { return s[0] + <-ch }
func CopyString(s string, i int) byte { return []byte(s)[i] }
func Concat(s, t string, i int) byte { return (s+t)[i] }
func MapLen(s []byte, m map[int]int) byte { return s[len(m)] }
func Full(s []byte) []byte { return s[:] }
func WithLoop(s []byte) byte {
	var v byte
	for i := 0; i < len(s); i++ { v ^= s[i] }
	return v
}
func Large(s []byte, i int) int {
	x := int(s[i])
` + strings.Repeat("x = 3*x + i\n", 24) + "return x\n}"
	pkg, _, _ := buildGoSSAPkg(t, src)
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"At", true}, {"Head", true}, {"Plain", false}, {"Keep", false},
		{"Receive", false}, {"CopyString", false}, {"Concat", false}, {"MapLen", false}, {"Full", false},
		{"WithCall", false}, {"WithAppend", false}, {"WithLoop", false}, {"Large", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := smallCheckedLeaf(pkg.Func(tc.name)); got != tc.want {
				t.Errorf("smallCheckedLeaf(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestSmallCheckedLeafInlineHint(t *testing.T) {
	const src = `package wire
type Cursor struct { words []uint32 }
func Reserve(c *Cursor, n int) (int, bool) {
	l := len(c.words)
	if n <= cap(c.words)-l { c.words = c.words[:l+n]; return l, true }
	return 0, false
}
//go:noinline
func Keep(s []uint32, i int) uint32 { return s[i] }
func Step(c *Cursor) bool { _, ok := Reserve(c, 1); return ok }
`
	pkg, _, files := buildGoSSAPkg(t, src)
	for _, tc := range []struct {
		name    string
		level   optlevel.Level
		options Options
		want    bool
	}{
		{"Os", optlevel.Os, Options{}, true},
		{"O2", optlevel.O2, Options{}, false},
		{"Oz", optlevel.Oz, Options{}, false},
		{"OsFullLTO", optlevel.Os, Options{DisableInlineBodyImports: true}, false},
		{"OsPGO", optlevel.Os, Options{PGO: writeInlineProfile(t, "wire.Reserve")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64", OptLevel: tc.level})
			defer prog.Dispose()
			out, _, err := NewPackageExWithEmbedMetaOptions(prog, nil, nil, nil, pkg, files, nil, false, tc.options)
			if err != nil {
				t.Fatal(err)
			}
			mod := out.Module()
			defer mod.Dispose()
			fn := mustNamedFunction(t, mod, "wire.Reserve")
			if got := !fn.GetEnumFunctionAttribute(llvm.AttributeKindID("inlinehint")).IsNil(); got != tc.want {
				t.Fatalf("inlinehint = %v, want %v:\n%s", got, tc.want, fn)
			}
			if !fn.GetEnumFunctionAttribute(llvm.AttributeKindID("alwaysinline")).IsNil() {
				t.Fatal("the owner of Reserve must remain eligible for LLVM's cost decision")
			}
			keep := mustNamedFunction(t, mod, "wire.Keep")
			if keep.GetEnumFunctionAttribute(llvm.AttributeKindID("noinline")).IsNil() ||
				!keep.GetEnumFunctionAttribute(llvm.AttributeKindID("inlinehint")).IsNil() {
				t.Fatalf("conflicting or missing attributes on go:noinline function:\n%s", keep)
			}
			if tc.want {
				if before := mustNamedFunction(t, mod, "wire.Step").String(); !strings.Contains(before, "@wire.Reserve(") {
					t.Fatalf("missing direct call before optimization:\n%s", before)
				}
				runModulePasses(t, prog, mod, "default<Os>")
				if caller := mustNamedFunction(t, mod, "wire.Step").String(); strings.Contains(caller, "@wire.Reserve(") {
					t.Errorf("call to Reserve survived the default -Os pipeline:\n%s", caller)
				}
			}
		})
	}
}
