package lower_test

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
)

func findLowerGlobal(cgu *lir.CGU, sym string) *lir.Global {
	for i := range cgu.Globals {
		if cgu.Globals[i].Sym == sym {
			return &cgu.Globals[i]
		}
	}
	return nil
}

func TestLowerRunRetainsTypelinksAndFieldsWhenNotClosedWorld(t *testing.T) {
	const pkgPath = "example.com/partial"
	pkg := goir.NewPackage(pkgPath, 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	recT := pkg.DeclareNamedType(pkgPath + ".Record")
	pkg.CompleteStructType(recT, []goir.FieldDesc{
		{Name: "Value", PkgPath: pkgPath, TypeID: intT, Offset: 0},
	})
	sig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder(pkgPath+".Run", sig)
	b0 := fb.NewBlock()
	b0.Set(goir.Ret())
	pkg.AddFunc(fb)
	pkg.Freeze()

	sum := goir.ComputeSummary(pkg)
	salt := sha256.Sum256([]byte("partial-facts"))
	recSym := reflectdata.TypeSymbol(pkgPath, pkg.Type(recT))

	// 1. ipa.NewFactsFromSummaries produces ClosedTypeDomain() == false with zero caps.
	//    lower.Run MUST conservatively retain open-world typelinks and struct fields.
	partialFacts := ipa.NewFactsFromSummaries([]*goir.RawSummary{sum}, salt)
	if partialFacts.ClosedTypeDomain() {
		t.Fatal("expected NewFactsFromSummaries to report ClosedTypeDomain() == false")
	}
	if !partialFacts.NeedsTypeLinksForPkg(pkgPath) {
		t.Fatal("expected NeedsTypeLinksForPkg == true when !ClosedTypeDomain()")
	}

	cguPartial, err := lower.Run(pkg, partialFacts, lower.Options{GoVersion: "go1.27"})
	if err != nil {
		t.Fatalf("lower.Run(partial): %v", err)
	}
	tlG := findLowerGlobal(cguPartial, pkgPath+".$typelinks")
	if tlG == nil {
		t.Fatal("expected $typelinks to be retained when !ClosedTypeDomain()")
	}
	if cguPartial.Func(lower.TypelinkRegisterSym(pkgPath)) == nil {
		t.Fatal("expected $registerTypelinks to be retained when !ClosedTypeDomain()")
	}
	foundRecInTL := false
	for _, rel := range tlG.Relocs {
		if rel.Sym == recSym {
			foundRecInTL = true
			break
		}
	}
	if !foundRecInTL {
		t.Fatalf("expected OpenWorldTypelinks to retain named type %q in $typelinks when !ClosedTypeDomain()", recSym)
	}
	if findLowerGlobal(cguPartial, recSym+"$fields") == nil {
		t.Fatalf("expected %s$fields to be retained when !ClosedTypeDomain()", recSym)
	}

	// 2. Full closed-world ipa.Analyze with no reflect typelinks omits $typelinks and drops unobserved Record.$fields.
	closedFacts := ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{EntryID: pkgPath, BuildConfigSalt: salt})
	if !closedFacts.ClosedTypeDomain() {
		t.Fatal("expected Analyze to prove ClosedTypeDomain() == true")
	}
	cguClosed, err := lower.Run(pkg, closedFacts, lower.Options{GoVersion: "go1.27"})
	if err != nil {
		t.Fatalf("lower.Run(closed): %v", err)
	}
	if findLowerGlobal(cguClosed, pkgPath+".$typelinks") != nil || cguClosed.Func(lower.TypelinkRegisterSym(pkgPath)) != nil {
		t.Fatal("expected closed-world non-typelinks lowering to omit $typelinks and $registerTypelinks")
	}
	if findLowerGlobal(cguClosed, recSym+"$fields") != nil {
		t.Fatalf("expected closed-world unobserved %s$fields to be dropped", recSym)
	}
}
