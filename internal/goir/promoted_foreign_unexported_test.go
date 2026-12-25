package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

// TestPromotedForeignUnexportedMethodWrapper verifies that embedding a type
// from another package promotes its unexported methods into synthesized
// wrappers and BoxedImpls so the outer struct satisfies foreign interfaces
// with unexported methods (e.g. go/types.Object in _demo/go/gobuild).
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

	for _, sym := range []string{
		"(*example.com/user.Wrapped).Name",
		"(*example.com/user.Wrapped).secret",
	} {
		assertLinkOnceDefined(t, uPkg, uCGU, uIR, sym)
	}

	sum := uPkg.Summary()
	if sum == nil {
		t.Fatal("missing RawSummary")
	}
	foundSecret := false
	for _, bi := range sum.BoxedImpls {
		if bi.ConcreteMethod == "(*example.com/user.Wrapped).secret" {
			foundSecret = true
			break
		}
	}
	if !foundSecret {
		t.Fatalf("BoxedImpls missing promoted foreign unexported method (*example.com/user.Wrapped).secret; got %+v", sum.BoxedImpls)
	}
	boxFS, ok := sum.Func("example.com/user.Box")
	if !ok {
		t.Fatal("missing FuncSummary for example.com/user.Box")
	}
	foundFuncSecret := false
	for _, bi := range boxFS.BoxedImpls {
		if bi.ConcreteMethod == "(*example.com/user.Wrapped).secret" {
			foundFuncSecret = true
			break
		}
	}
	if !foundFuncSecret {
		t.Fatalf("FuncSummary(Box).BoxedImpls missing promoted foreign unexported method (*example.com/user.Wrapped).secret; got %+v", boxFS.BoxedImpls)
	}
}
