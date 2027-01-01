package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

// TestPromotedForeignUnexportedMethodWrapper verifies that embedding a type
// from another package emits a wrapper for exported promoted methods, emits
// an external declaration for foreign unexported promoted methods (whose
// forwarding thunk is synthesized lazily in reflectdata without colliding with
// local unexported methods), and records the delegated ConcreteMethod and
// outer Receiver in BoxedImpls.
func TestPromotedForeignUnexportedMethodWrapper(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	foreignSrc := `package foreign

type Object interface {
	Name() string
	secret() int
}

type Base struct {
	N int
}

func (b *Base) Name() string { return "base" }
func (b *Base) secret() int  { return b.N }
`
	fPkg, _, _, _, _ := checkPkgForGenericsTest(t, spec, "example.com/foreign", foreignSrc, nil)

	userSrc := `package user

import "example.com/foreign"

type Wrapped struct {
	*foreign.Base
}

func Box(b *foreign.Base) foreign.Object {
	return &Wrapped{Base: b}
}
`
	imp := types.ImporterFromExportData(map[string][]byte{
		"example.com/foreign": fPkg.ExportData(),
	}, nil)
	uTPkg, uFset, uFiles, uDirs, uInfo := checkPkgForGenericsTest(t, spec, "example.com/user", userSrc, imp)
	uPkg, uCGU, uIR := buildPkgForGenericsTest(t, spec, uTPkg, uFset, uFiles, uDirs, uInfo, nil)

	assertLinkOnceDefined(t, uPkg, uCGU, uIR, "(*example.com/user.Wrapped).Name")
	if decl := uPkg.Func("(*example.com/foreign.Base).secret"); !decl.Valid() {
		t.Fatal("missing external GoIR declaration for (*example.com/foreign.Base).secret")
	}

	sum := uPkg.Summary()
	if sum == nil {
		t.Fatal("missing RawSummary")
	}
	foundSecret := false
	for _, bi := range sum.BoxedImpls {
		if bi.ConcreteMethod == "(*example.com/foreign.Base).secret" && bi.Receiver == "*example.com/user.Wrapped" {
			foundSecret = true
			break
		}
	}
	if !foundSecret {
		t.Fatalf("BoxedImpls missing delegated foreign unexported method (*example.com/foreign.Base).secret for *example.com/user.Wrapped; got %+v", sum.BoxedImpls)
	}
	boxFS, ok := sum.Func("example.com/user.Box")
	if !ok {
		t.Fatal("missing FuncSummary for example.com/user.Box")
	}
	foundFuncSecret := false
	for _, bi := range sum.ResolveFuncBoxedImpls(&boxFS) {
		if bi.ConcreteMethod == "(*example.com/foreign.Base).secret" && bi.Receiver == "*example.com/user.Wrapped" {
			foundFuncSecret = true
			break
		}
	}
	if !foundFuncSecret {
		t.Fatalf("FuncSummary(Box) boxed impls missing delegated foreign unexported method (*example.com/foreign.Base).secret for *example.com/user.Wrapped; got %+v", sum.ResolveFuncBoxedImpls(&boxFS))
	}
}

func TestForeignEmbeddedStructDeclaresDirectMethods(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	foreignSrc := `package foreign

type Encoder interface {
	Encode(v int) int
	ID() int
}

type Wrapper struct {
	Encoder
}

func (w Wrapper) Encode(v int) int { return w.Encoder.Encode(v + 1) }

type Inner struct{ N int }

func (i Inner) String() string { return "inner" }
func (i Inner) secret() int    { return i.N }

type Config struct {
	Inner
}

func (c *Config) String() string { return "config" }
func (c *Config) secret() int    { return c.N + 1 }

type EmbedOnly struct {
	Inner
}
`
	fPkg, _, _, _, _ := checkPkgForGenericsTest(t, spec, "example.com/foreign", foreignSrc, nil)

	userSrc := `package user

import "example.com/foreign"

type LocalConfig struct {
	foreign.Config
}

func BoxWrapper(w foreign.Wrapper) foreign.Encoder {
	return w
}

func InspectTypes() (any, any) {
	return (**foreign.Config)(nil), (**foreign.EmbedOnly)(nil)
}

func UseLocal(c LocalConfig) any { return c }
`
	imp := types.ImporterFromExportData(map[string][]byte{
		"example.com/foreign": fPkg.ExportData(),
	}, nil)
	uTPkg, uFset, uFiles, uDirs, uInfo := checkPkgForGenericsTest(t, spec, "example.com/user", userSrc, imp)
	uPkg, _, _ := buildPkgForGenericsTest(t, spec, uTPkg, uFset, uFiles, uDirs, uInfo, nil)

	// Foreign direct methods on embedded structs (including colliding unexported
	// pointer-receiver methods) must have bodyless external declarations without
	// PolicyWrapper so Stage 6 reflectdata sees them as overriding/shadowing.
	for _, sym := range []string{
		"(example.com/foreign.Wrapper).Encode",
		"(*example.com/foreign.Config).String",
		"(*example.com/foreign.Config).secret",
		"(example.com/foreign.Inner).String",
	} {
		fn := uPkg.Func(sym)
		if !fn.Valid() || !fn.IsDecl() {
			t.Fatalf("%s: valid=%v isDecl=%v, want bodyless external declaration", sym, fn.Valid(), fn.IsDecl())
		}
		if fn.IsWrapper() {
			t.Fatalf("%s must not carry PolicyWrapper", sym)
		}
	}
	if wrapID := uPkg.Func("(example.com/foreign.Wrapper).ID"); !wrapID.Valid() || !wrapID.IsDefined() {
		t.Fatalf("(example.com/foreign.Wrapper).ID: valid=%v defined=%v, want promoted wrapper", wrapID.Valid(), wrapID.IsDefined())
	}
}
