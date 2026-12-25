package lir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestShardCGUReplicatesInlineHelpersAndExternGlobals(t *testing.T) {
	cgu := lir.NewCGU("example.com/rep", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)

	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:        "runtime.gTLS",
		TypeID:     cgu.AddArrayType(ptrT, 5),
		Linkage:    lir.LinkExternal,
		TLSModel:   lir.TLSInitialExec,
		ExternDecl: true,
		Align:      8,
	})
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:        "runtime.gcPhase",
		TypeID:     i32T,
		Linkage:    lir.LinkExternal,
		ExternDecl: true,
		Align:      4,
	})

	// Available-externally TLS helper referencing runtime.gTLS.
	tlsFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.tlsPtr",
		Linkage: lir.LinkAvailableExternally,
		Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
		Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
	})
	tb := tlsFn.AddBlock()
	taddr := tlsFn.AddValue(tb, lir.OpSymAddr, ptrT, 0, "runtime.gTLS")
	tlsFn.SetBlock(tb, lir.BlockRet, []ssa.ValueID{taddr}, nil)

	// Internal alwaysinline write-barrier wrapper referencing runtime.gcPhase.
	wbFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "__llgo.inline.gcWriteBarrier",
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})
	wb := wbFn.AddBlock()
	_ = wbFn.AddValue(wb, lir.OpParam, ptrT, 0, "tls")
	pAddr := wbFn.AddValue(wb, lir.OpSymAddr, ptrT, 0, "runtime.gcPhase")
	_ = wbFn.AddValue(wb, lir.OpLoad, i32T, 4, "", pAddr)
	wbFn.SetBlock(wb, lir.BlockRet, nil, nil)

	// Create 6 ordinary functions calling both helpers so they land across multiple shards.
	for i := range 6 {
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/rep.F" + string(rune('A'+i)),
			Linkage: lir.LinkExternal,
		})
		b0 := fn.AddBlock()
		tls := fn.AddValue(b0, lir.OpCall, ptrT, 0, "runtime.tlsPtr")
		_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "__llgo.inline.gcWriteBarrier", tls)
		fn.SetBlock(b0, lir.BlockRet, nil, nil)
	}

	if err := cgu.Verify(); err != nil {
		t.Fatalf("input CGU verify failed: %v", err)
	}
	shards, err := lir.ShardCGU(cgu, lir.ShardOptions{
		TargetShardWeight: 1,
		MinFuncsToShard:   2,
		FixedBuckets:      2,
	})
	if err != nil {
		t.Fatalf("ShardCGU failed: %v", err)
	}
	if len(shards) < 2 {
		t.Fatalf("expected >= 2 shards, got %d", len(shards))
	}
	if err := verifyShardPartitionIndependently(cgu, shards, 64); err != nil {
		t.Fatalf("independent shard verification failed: %v", err)
	}
	for _, sc := range shards {
		if sc.Func("runtime.tlsPtr") == nil || sc.Func("__llgo.inline.gcWriteBarrier") == nil {
			t.Errorf("shard %q missing replicated inline helpers", sc.ID)
		}
		hasTLS, hasPhase := false, false
		for _, g := range sc.Globals {
			if g.Sym == "runtime.gTLS" && g.ExternDecl && g.TLSModel == lir.TLSInitialExec {
				hasTLS = true
			}
			if g.Sym == "runtime.gcPhase" && g.ExternDecl {
				hasPhase = true
			}
		}
		if !hasTLS || !hasPhase {
			t.Errorf("shard %q missing replicated ExternDecl globals (tls=%v phase=%v)", sc.ID, hasTLS, hasPhase)
		}
	}
}
