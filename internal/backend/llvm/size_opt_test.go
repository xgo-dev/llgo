package llvm

import (
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestEmitMinSizeUnnamedAddrAndELFSections(t *testing.T) {
	cgu := lir.NewCGU("example.com/sizeir", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	arr4T := cgu.AddArrayType(i8T, 4)

	// Immutable byte-payload globals that SHOULD get unnamed_addr.
	for _, sym := range []string{
		"rtti.name.0123456789abcdef01234567",
		"rtti.type.Foo$gcdata",
		"example.com/sizeir.S$strdata",
		"example.com/sizeir.$str.0",
	} {
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym:     sym,
			TypeID:  arr4T,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   1,
			Data:    []byte("abcd"),
		})
	}
	// Identity-sensitive RTTI globals that MUST NOT get unnamed_addr.
	for _, sym := range []string{
		"rtti.type.example.com_sizeir.T",
		"rtti.itab.I.T",
	} {
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym:     sym,
			TypeID:  arr4T,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   8,
			Data:    []byte("wxyz"),
		})
	}

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/sizeir.Small",
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrCold | lir.AttrOptSize | lir.AttrMinSize | lir.AttrNoUnwind,
		Sig:     lir.FuncSig{Results: nil},
	})
	b0 := fn.AddBlock()
	_ = voidT
	fn.SetBlock(b0, lir.BlockRet, nil, nil)

	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	ir, err := EmitIR(cgu, backend.Options{Target: darwinSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}

	for _, want := range []string{
		`@"rtti.name.0123456789abcdef01234567" = linkonce_odr hidden unnamed_addr constant`,
		`@"rtti.type.Foo$gcdata" = linkonce_odr hidden unnamed_addr constant`,
		`@"example.com/sizeir.S$strdata" = linkonce_odr hidden unnamed_addr constant`,
		`@"example.com/sizeir.$str.0" = linkonce_odr hidden unnamed_addr constant`,
		`@"rtti.type.example.com_sizeir.T" = linkonce_odr hidden constant`,
		`@"rtti.itab.I.T" = linkonce_odr hidden constant`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("missing %q in emitted IR:\n%s", want, ir)
		}
	}
	if !strings.Contains(ir, "optsize") || !strings.Contains(ir, "minsize") || !strings.Contains(ir, "cold") || !strings.Contains(ir, "nounwind") {
		t.Fatalf("missing size/cold/nounwind attrs on Small:\n%s", ir)
	}

	// Verify ELF targets pass -ffunction-sections -fdata-sections and Darwin does not.
	be := &Backend{}
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	rtLinux, err := resolveTarget(linuxSpec, 8)
	if err != nil {
		t.Fatal(err)
	}
	elfArgs, err := be.buildClangBaseArgs(rtLinux, backend.Options{Target: linuxSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(elfArgs, "-ffunction-sections") || !slices.Contains(elfArgs, "-fdata-sections") {
		t.Fatalf("ELF clang args missing section flags: %v", elfArgs)
	}

	rtDarwin, err := resolveTarget(darwinSpec, 8)
	if err != nil {
		t.Fatal(err)
	}
	darwinArgs, err := be.buildClangBaseArgs(rtDarwin, backend.Options{Target: darwinSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(darwinArgs, "-ffunction-sections") || slices.Contains(darwinArgs, "-fdata-sections") {
		t.Fatalf("Darwin clang args should not include ELF section flags: %v", darwinArgs)
	}
}
