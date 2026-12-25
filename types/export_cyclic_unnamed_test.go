package types

import (
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func TestExportDataUnnamedInterfaceAndAliasRoundTrip(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	// Package A defines a named type, alias chain, alias to unnamed interface,
	// global var with unnamed interface, nested unnamed interfaces, and a generic
	// function taking an unnamed interface referencing its type parameter.
	pkgA, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/a", map[string]string{
		"a.go": `package a

type Int int
type IntAlias = Int
type IntAlias2 = IntAlias

type I1 interface {
	M1(IntAlias2) float64
}

type I2 = interface {
	M1(Int) float64
	M2() string
}

type T struct{}

func (T) m() {}

type UnexpI interface{ m() }

var W = interface {
	Write() error
	Hello()
}(nil)

var Nested interface {
	Outer(interface{ Inner() int })
}

type G[T any] struct{}

func (*G[T]) M(T) {}

func UseGeneric[T any](iface interface{ M(T) }) bool {
	_, ok := iface.(*G[T])
	return ok
}
`,
	})
	if err != nil {
		t.Fatalf("check A failed: %v", err)
	}

	// Package B imports A and exposes an unnamed interface combining an explicit
	// unexported method with an embedded interface from A (mirroring issue24693).
	impB := ImporterFromExportData(map[string][]byte{
		"example.com/a": pkgA.ExportData(),
	}, nil)
	pkgB, _, err := checkFilesForTest(t, spec, directive.ScopeUser, impB, "example.com/b", map[string]string{
		"b.go": `package b

import "example.com/a"

type S struct{}

func (S) M1(x a.IntAlias) float64 { return float64(x) }
func (S) M2() string              { return "ok" }

var _ a.I1 = S{}
var _ a.I2 = S{}

type T struct{ a.T }

func (T) m() {}

func F1(i interface{ m() }) { i.m() }

func F2(i interface {
	m()
	a.UnexpI
}) {
	i.m()
}
`,
	})
	if err != nil {
		t.Fatalf("check B failed: %v", err)
	}

	// Package C imports both A and B and exercises every reconstructed type.
	impC := ImporterFromExportData(map[string][]byte{
		"example.com/a": pkgA.ExportData(),
		"example.com/b": pkgB.ExportData(),
	}, nil)
	pkgC, _, err := checkFilesForTest(t, spec, directive.ScopeUser, impC, "example.com/c", map[string]string{
		"c.go": `package c

import (
	"example.com/a"
	"example.com/b"
)

func Check() bool {
	var w1 interface {
		Write() error
		Hello()
	}
	_ = w1 == a.W
	_ = a.Nested
	b.F1(b.T{})
	b.F2(b.T{})
	var i2 a.I2 = b.S{}
	_ = i2.M1(1)
	_ = i2.M2()
	return a.UseGeneric[int](new(a.G[int]))
}
`,
	})
	if err != nil {
		t.Fatalf("check C failed: %v (diags: %v)", err, pkgC.Diagnostics())
	}

	// Verify reconstructed method receivers on unnamed interface a.W point to the
	// interface itself (not nil).
	importedA, err := impC.Import("example.com/a")
	if err != nil {
		t.Fatalf("re-import A: %v", err)
	}
	wIface, ok := importedA.Scope().Lookup("W").Type().(*gotypes.Interface)
	if !ok {
		t.Fatalf("a.W type = %T, want *types.Interface", importedA.Scope().Lookup("W").Type())
	}
	if wIface.NumMethods() != 2 {
		t.Fatalf("a.W NumMethods = %d, want 2", wIface.NumMethods())
	}
	for i := range wIface.NumMethods() {
		sig := wIface.Method(i).Type().(*gotypes.Signature)
		if sig.Recv() == nil || sig.Recv().Type() != wIface {
			t.Fatalf("a.W method %q recv = %v, want %v", wIface.Method(i).Name(), sig.Recv(), wIface)
		}
	}
}

func TestResolveInterfaceMethodSigRejectsInvalidAndCyclic(t *testing.T) {
	// Malformed: out-of-range index.
	re := &typeReconstructor{
		typeDefs: [][]byte{{encTypeBasic, byte(gotypes.Int)}},
		resolved: make([]gotypes.Type, 2),
		visiting: make([]bool, 2),
	}
	if _, err := re.resolveInterfaceMethodSig(0, 1); err == nil {
		t.Fatal("expected error for index 0")
	}
	if _, err := re.resolveInterfaceMethodSig(99, 1); err == nil {
		t.Fatal("expected error for out-of-range index")
	}
	// Non-signature tag falls back to resolve and returns Basic int.
	got, err := re.resolveInterfaceMethodSig(1, 2)
	if err != nil || got != gotypes.Typ[gotypes.Int] {
		t.Fatalf("non-sig resolve = (%v, %v), want (int, nil)", got, err)
	}
	// Cached hit returns immediately.
	got2, err := re.resolveInterfaceMethodSig(1, 2)
	if err != nil || got2 != gotypes.Typ[gotypes.Int] {
		t.Fatalf("cached resolve = (%v, %v), want (int, nil)", got2, err)
	}
	// Visiting cycle still returns cyclic error.
	re.resolved[1] = nil
	re.visiting[1] = true
	if _, err := re.resolveInterfaceMethodSig(1, 2); err == nil || !strings.Contains(err.Error(), "cyclic") {
		t.Fatalf("expected cyclic error, got %v", err)
	}
	// Empty typeDef triggers EOF on tag read.
	re.typeDefs = append(re.typeDefs, nil)
	re.resolved = append(re.resolved, nil)
	re.visiting = append(re.visiting, false)
	if _, err := re.resolveInterfaceMethodSig(2, 1); err == nil {
		t.Fatal("expected error for empty typeDef")
	}
}

func TestDecodeSignatureTruncatedAndValidationErrors(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/sig", map[string]string{
		"sig.go": `package sig

type Box[T any] struct{}

func (b *Box[T]) Variadic(prefix string, rest ...T) (int, error) { return 0, nil }

func Gen[U comparable](x U, more ...int) U { return x }
`,
	})
	if err != nil {
		t.Fatalf("check sig failed: %v", err)
	}
	dec, err := decodeExportRaw(pkg.ExportData())
	if err != nil {
		t.Fatalf("decodeExportRaw: %v", err)
	}
	// Truncate every encoded signature at every byte offset to verify clean EOF
	// handling across recv, recvTParams, tparams, params, and results.
	sigCount := 0
	for i, td := range dec.typeDefs {
		if len(td) == 0 || td[0] != encTypeSignature {
			continue
		}
		sigCount++
		for cut := 1; cut < len(td); cut++ {
			re := &typeReconstructor{
				imp:          ImporterFromExportData(nil, nil).(*exportImporter),
				ctxt:         gotypes.NewContext(),
				typeDefs:     append([][]byte(nil), dec.typeDefs...),
				resolved:     make([]gotypes.Type, len(dec.typeDefs)+1),
				visiting:     make([]bool, len(dec.typeDefs)+1),
				boundTParams: make(map[*gotypes.TypeParam]bool),
				imports:      make(map[string]*gotypes.Package),
			}
			re.typeDefs[i] = td[:cut]
			if _, derr := re.resolve(uint32(i + 1)); derr == nil {
				t.Fatalf("expected error for signature %d truncated at byte %d/%d", i+1, cut, len(td))
			}
		}
	}
	if sigCount < 2 {
		t.Fatalf("expected at least 2 encoded signatures, got %d", sigCount)
	}
}
