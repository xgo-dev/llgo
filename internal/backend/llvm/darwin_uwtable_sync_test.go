package llvm

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestDarwinArm64DisableShrinkWrapUsesUWTableSync(t *testing.T) {
	cgu := lir.NewCGU("example.com/darwinuw", 8)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/darwinuw.Load",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoInline | lir.AttrPreserveFPNonLeaf | lir.AttrUWTableSync,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}, Results: []lir.TypeID{i64T}},
	})
	b0 := fn.AddBlock()
	p0 := fn.AddValue(b0, lir.OpParam, ptrT, 0, "p")
	ld := fn.AddValue(b0, lir.OpLoad, i64T, 8, "", p0)
	fn.Value(ld).Loc = lir.SrcLoc{FileIdx: 1, Line: 10}
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{ld}, nil)

	fnRT := cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.memequal",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoInline | lir.AttrNoUnwind | lir.AttrUWTableSync,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	br0 := fnRT.AddBlock()
	pr0 := fnRT.AddValue(br0, lir.OpParam, i64T, 0, "x")
	fnRT.SetBlock(br0, lir.BlockRet, []ssa.ValueID{pr0}, nil)

	cgu.Debug = &lir.DebugInfo{
		Producer:     "LLGo",
		UnitName:     "darwinuw",
		AddrSize:     8,
		DWARFVersion: 5,
		Files:        []string{"uw.go"},
		Subprograms: []lir.DebugSubprogram{
			{Sym: "example.com/darwinuw.Load", LinkageName: "example.com/darwinuw.Load", Line: 9, IsDefined: true, Loc: lir.SrcLoc{FileIdx: 1, Line: 9}},
		},
	}

	darwinArm64, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	rt, err := resolveTarget(darwinArm64, 8)
	if err != nil {
		t.Fatal(err)
	}
	ir, err := emitModuleIRLineTables(cgu, rt, backend.Options{
		Target:            darwinArm64,
		OptLevel:          backend.OptOz,
		AsyncUnwind:       true,
		DisableShrinkWrap: true,
		PCLNMode:          backend.PCLNEmbedded,
	}, irCompat{enumNoOutline: true})
	if err != nil {
		t.Fatalf("emitModuleIRLineTables darwin/arm64: %v", err)
	}
	if !strings.Contains(ir, "uwtable(sync)") || strings.Contains(ir, "uwtable(async)") {
		t.Fatalf("darwin/arm64 DisableShrinkWrap+AsyncUnwind want uwtable(sync) without uwtable(async):\n%s", ir)
	}
	if !strings.Contains(ir, "nounwind uwtable(sync)") {
		t.Fatalf("darwin/arm64 runtime.memequal want nounwind uwtable(sync):\n%s", ir)
	}
	if !strings.Contains(ir, "nooutline") {
		t.Fatalf("darwin/arm64 faulting load with AttrUWTableSync must preserve nooutline under -Oz:\n%s", ir)
	}
	if !strings.Contains(ir, "load i64, ptr") || !strings.Contains(ir, "!dbg !") {
		t.Fatalf("darwin/arm64 faulting load with AttrUWTableSync must preserve !dbg line metadata:\n%s", ir)
	}
}
