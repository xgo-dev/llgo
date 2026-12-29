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
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func assertCGUHasNoPrunedIPAFuncRefs(t *testing.T, cgu *lir.CGU, facts *ipa.ProgramFacts) {
	t.Helper()
	for _, g := range cgu.Globals {
		for _, r := range g.Relocs {
			if r.Sym != "" && facts.HasFunc(r.Sym) && !facts.Func(r.Sym).Reachable() {
				t.Errorf("global %s references IPA-pruned function %s", g.Sym, r.Sym)
			}
		}
	}
	for _, fn := range cgu.Funcs {
		if fn.NumBlocks() > 0 && facts.HasFunc(fn.Spec.Sym) && !facts.Func(fn.Spec.Sym).Reachable() {
			t.Errorf("lowered body for IPA-pruned function %s", fn.Spec.Sym)
		}
		for bi := range fn.NumBlocks() {
			b := fn.Block(lir.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.AuxSym != "" && facts.HasFunc(v.AuxSym) && !facts.Func(v.AuxSym).Reachable() {
					t.Errorf("function %s references IPA-pruned function %s", fn.Spec.Sym, v.AuxSym)
				}
			}
		}
	}
}

func TestClosedWorldReflectRPCUnexportedMethodLinkSoundness(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	// Mirrors net/rpc/jsonrpc:
	// - (*rpc.Server).Register boxes *rpc.service into any (like sync.Map.LoadOrStore)
	// - (*rpc.service).call(s *rpc.Server) is live and unexported
	// - (*rpc.Server).HandleHTTP is uncalled and exported, calling ext.Handle and reading rpc.connected
	rpcPkg := goir.NewPackage("example.com/rpc", 8, 8)
	i64 := rpcPkg.AddBasicType(goir.TypeInt64)
	anyT := rpcPkg.AddInterfaceType("", nil)
	srvT := rpcPkg.DeclareNamedType("example.com/rpc.Server")
	rpcPkg.CompleteStructType(srvT, []goir.FieldDesc{{Name: "N", TypeID: i64, Offset: 0}})
	ptrSrvT := rpcPkg.AddPointerType(srvT)
	svcT := rpcPkg.DeclareNamedType("example.com/rpc.service")
	rpcPkg.CompleteStructType(svcT, []goir.FieldDesc{{Name: "ID", TypeID: i64, Offset: 0}})
	ptrSvcT := rpcPkg.AddPointerType(svcT)

	rpcPkg.AddGlobal(goir.Global{
		Sym:    "example.com/rpc.connected",
		TypeID: i64,
	})

	// (*rpc.service).call(s *rpc.Server)
	callSig := rpcPkg.AddFuncType([]goir.TypeID{ptrSvcT, ptrSrvT}, nil, directive.CallConvGo, false)
	fbCall := rpcPkg.NewFuncBuilder("(*example.com/rpc.service).call", callSig)
	fbCall.NewBlock().Set(goir.Ret())
	rpcPkg.AddFunc(fbCall)

	// (*rpc.Server).Register(): boxes *rpc.service and calls (*rpc.service).call
	regSig := rpcPkg.AddFuncType([]goir.TypeID{ptrSrvT}, []goir.TypeID{anyT}, directive.CallConvGo, false)
	fbReg := rpcPkg.NewFuncBuilder("(*example.com/rpc.Server).Register", regSig)
	rb0 := fbReg.NewBlock()
	zSvc := rb0.AddOp(goir.OpConstZero, ptrSvcT, ssa.NoValue, 0, 0, 0)
	boxed, m1 := rb0.AddMemOp(goir.OpMakeIface, fbReg.InitMem(), 0, 0, ptrSvcT, []goir.TypeID{anyT}, zSvc.ID())
	_, _ = rb0.AddCall(m1.ID(), rpcPkg.InternSymbol("(*example.com/rpc.service).call"), nil, zSvc.ID(), fbReg.Param(0))
	rb0.Set(goir.Ret(boxed[0].ID()))
	rpcPkg.AddFunc(fbReg)

	// (*rpc.Server).HandleHTTP(): dead exported method calling ext.Handle and reading rpc.connected
	handleSig := rpcPkg.AddFuncType([]goir.TypeID{ptrSrvT}, nil, directive.CallConvGo, false)
	fbHandle := rpcPkg.NewFuncBuilder("(*example.com/rpc.Server).HandleHTTP", handleSig)
	hb0 := fbHandle.NewBlock()
	gAddr := hb0.AddOp(goir.OpGlobalAddr, rpcPkg.AddPointerType(i64), ssa.NoValue, 0, rpcPkg.InternSymbol("example.com/rpc.connected"), 0)
	_ = hb0.AddOp(goir.OpLoad, i64, fbHandle.InitMem(), 0, 0, 0, gAddr.ID())
	_, _ = hb0.AddCall(fbHandle.InitMem(), rpcPkg.InternSymbol("example.com/ext.Handle"), nil)
	hb0.Set(goir.Ret())
	rpcPkg.AddFunc(fbHandle)

	rpcPkg.SetSummary(&goir.RawSummary{
		PkgPath: "example.com/rpc",
		Reach: &goir.ReachSummary{
			Imports:  []string{"example.com/ext"},
			InitPure: true,
			InitStmts: []goir.InitStmtSummary{
				{Pure: true, Defines: []string{"example.com/rpc.connected"}},
			},
		},
	})
	if err := rpcPkg.VerifyAndFreeze(); err != nil {
		t.Fatalf("rpcPkg VerifyAndFreeze: %v", err)
	}
	rpcSum := goir.ComputeSummary(rpcPkg)

	extSum := &goir.RawSummary{
		PkgPath: "example.com/ext",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "example.com/ext.Handle"}},
	}
	mainSum := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/rpc"}},
		Funcs: []goir.FuncSummary{
			{
				Sym:         "main.main",
				IsRoot:      true,
				DirectCalls: []string{"(*example.com/rpc.Server).Register"},
				ReachUses:   goir.ReachUses{UsesReflect: true, UsesTypeLinks: true},
			},
		},
	}

	salt := sha256.Sum256([]byte("lower-rpc-soundness-v1"))
	facts := ipa.Analyze([]*goir.RawSummary{mainSum, rpcSum, extSum}, ipa.PlanOptions{
		EntryID:         "main",
		BuildConfigSalt: salt,
	})
	if facts.Func("(*example.com/rpc.Server).HandleHTTP").Reachable() {
		t.Fatal("expected (*rpc.Server).HandleHTTP pruned by IPA")
	}
	if facts.Func("example.com/ext.Handle").Reachable() {
		t.Fatal("expected ext.Handle pruned by IPA")
	}

	cgu, err := lower.Run(rpcPkg, facts, lower.Options{
		Target:              spec,
		HideInternalSymbols: true,
	})
	if err != nil {
		t.Fatalf("lower.Run(rpcPkg): %v", err)
	}
	assertCGUHasNoPrunedIPAFuncRefs(t, cgu, facts)
	for _, g := range cgu.Globals {
		if g.Sym == "example.com/rpc.connected" {
			t.Fatal("expected pruned static global example.com/rpc.connected to remain omitted")
		}
	}
}

func TestClosedWorldReflectDeadUnexportedAndSyntheticPtrMethodLinkSoundness(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	// Mirrors google.golang.org/protobuf/proto.MarshalOptions (Etcdctl):
	// Value-receiver struct (no *MarshalOptions in pkg.Types, triggering
	// maybeEmitSyntheticPtrType) with:
	//   - exported method (MarshalOptions).Size
	//   - dead unexported method (MarshalOptions).marshalMessageSetField calling
	//     messageset.AppendFieldStart.
	// Subcase A: MarshalOptions IS boxed (typeObservable=true) -> exported Size
	//   is kept, dead unexported marshalMessageSetField MUST NOT be emitted.
	// Subcase B: MarshalOptions is NOT boxed (only used in OpMapMake,
	//   typeObservable=false) -> NEITHER dead exported nor dead unexported
	//   methods may be resurrected via maybeEmitSyntheticPtrType.
	for _, tc := range []struct {
		name     string
		boxValue bool
	}{
		{"visible_type_prunes_dead_unexported_method", true},
		{"unboxed_map_key_synthetic_ptr_prunes_dead_methods", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			protoPkg := goir.NewPackage("example.com/proto", 8, 8)
			i64 := protoPkg.AddBasicType(goir.TypeInt64)
			anyT := protoPkg.AddInterfaceType("", nil)
			optsT := protoPkg.DeclareNamedType("example.com/proto.MarshalOptions")
			protoPkg.CompleteStructType(optsT, []goir.FieldDesc{{Name: "Det", TypeID: i64, Offset: 0}})
			mapT := protoPkg.AddMapType(optsT, i64)

			// Exported value-receiver method: (MarshalOptions).Size() int64
			sizeSig := protoPkg.AddFuncType([]goir.TypeID{optsT}, []goir.TypeID{i64}, directive.CallConvGo, false)
			fbSize := protoPkg.NewFuncBuilder("(example.com/proto.MarshalOptions).Size", sizeSig)
			sb0 := fbSize.NewBlock()
			c1 := sb0.AddOp(goir.OpConstInt, i64, ssa.NoValue, 1, 0, 0)
			sb0.Set(goir.Ret(c1.ID()))
			protoPkg.AddFunc(fbSize)

			// Unexported dead value-receiver method calling messageset.AppendFieldStart
			msSig := protoPkg.AddFuncType([]goir.TypeID{optsT}, nil, directive.CallConvGo, false)
			fbMS := protoPkg.NewFuncBuilder("(example.com/proto.MarshalOptions).marshalMessageSetField", msSig)
			mb0 := fbMS.NewBlock()
			_, _ = mb0.AddCall(fbMS.InitMem(), protoPkg.InternSymbol("example.com/messageset.AppendFieldStart"), nil)
			mb0.Set(goir.Ret())
			protoPkg.AddFunc(fbMS)

			// Entry helper in protoPkg: either boxes MarshalOptions or creates map[MarshalOptions]int64
			useSig := protoPkg.AddFuncType(nil, []goir.TypeID{anyT}, directive.CallConvGo, false)
			fbUse := protoPkg.NewFuncBuilder("example.com/proto.Use", useSig)
			ub0 := fbUse.NewBlock()
			if tc.boxValue {
				zv := ub0.AddOp(goir.OpConstZero, optsT, ssa.NoValue, 0, 0, 0)
				bx, _ := ub0.AddMemOp(goir.OpMakeIface, fbUse.InitMem(), 0, 0, optsT, []goir.TypeID{anyT}, zv.ID())
				ub0.Set(goir.Ret(bx[0].ID()))
			} else {
				hint := ub0.AddOp(goir.OpConstInt, i64, ssa.NoValue, 1, 0, 0)
				_, _ = ub0.AddMemOp(goir.OpMapMake, fbUse.InitMem(), 0, 0, mapT, []goir.TypeID{mapT}, hint.ID())
				za := ub0.AddOp(goir.OpConstZero, anyT, ssa.NoValue, 0, 0, 0)
				ub0.Set(goir.Ret(za.ID()))
			}
			protoPkg.AddFunc(fbUse)

			protoPkg.SetSummary(&goir.RawSummary{
				PkgPath: "example.com/proto",
				Reach:   &goir.ReachSummary{Imports: []string{"example.com/messageset"}, InitPure: true},
			})
			if err := protoPkg.VerifyAndFreeze(); err != nil {
				t.Fatalf("protoPkg VerifyAndFreeze: %v", err)
			}
			protoSum := goir.ComputeSummary(protoPkg)
			msgSetSum := &goir.RawSummary{
				PkgPath: "example.com/messageset",
				Reach:   &goir.ReachSummary{InitPure: true},
				Funcs:   []goir.FuncSummary{{Sym: "example.com/messageset.AppendFieldStart"}},
			}
			mainSum := &goir.RawSummary{
				PkgPath: "main",
				Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/proto"}},
				Funcs: []goir.FuncSummary{
					{
						Sym:         "main.main",
						IsRoot:      true,
						DirectCalls: []string{"example.com/proto.Use"},
						ReachUses:   goir.ReachUses{UsesReflect: true, UsesTypeLinks: true},
					},
				},
			}

			salt := sha256.Sum256([]byte("lower-proto-soundness-v1"))
			facts := ipa.Analyze([]*goir.RawSummary{mainSum, protoSum, msgSetSum}, ipa.PlanOptions{
				EntryID:         "main",
				BuildConfigSalt: salt,
			})
			if facts.Func("(example.com/proto.MarshalOptions).marshalMessageSetField").Reachable() {
				t.Fatal("expected dead unexported marshalMessageSetField pruned by IPA")
			}
			if facts.Func("example.com/messageset.AppendFieldStart").Reachable() {
				t.Fatal("expected messageset.AppendFieldStart pruned by IPA")
			}
			if tc.boxValue && !facts.Func("(example.com/proto.MarshalOptions).Size").Reachable() {
				t.Fatal("expected exported Size reachable when MarshalOptions is boxed")
			}
			if !tc.boxValue && facts.Func("(example.com/proto.MarshalOptions).Size").Reachable() {
				t.Fatal("expected unboxed MarshalOptions.Size pruned by IPA")
			}

			cgu, err := lower.Run(protoPkg, facts, lower.Options{
				Target:              spec,
				HideInternalSymbols: true,
			})
			if err != nil {
				t.Fatalf("lower.Run(protoPkg): %v", err)
			}
			assertCGUHasNoPrunedIPAFuncRefs(t, cgu, facts)

			if tc.boxValue {
				optsSym := reflectdata.TypeSymbol("example.com/proto", protoPkg.Type(optsT))
				foundSizeReloc := false
				for _, g := range cgu.Globals {
					if g.Sym != optsSym {
						continue
					}
					for _, r := range g.Relocs {
						if r.Sym == "(example.com/proto.MarshalOptions).Size" {
							foundSizeReloc = true
						}
					}
				}
				if !foundSizeReloc {
					t.Fatalf("expected exported Size method reloc on visible descriptor %s", optsSym)
				}
			}
		})
	}
}

func TestClosedWorldReflectMatchedUnexpMethodKeptAndPrunedPromotedOmitted(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	// Positive case: boxing *Outer and *SecretIface keeps both exported Public
	// and matched unexported secret in Outer's descriptor while pruning deadUnexp.
	// Negative case: unnamed struct{ *dep.Base } used only in OpMapMake (unboxed)
	// must NOT emit a promoted wrapper referencing IPA-pruned (*dep.Base).hidden.
	depPkg := goir.NewPackage("example.com/dep", 8, 8)
	i64 := depPkg.AddBasicType(goir.TypeInt64)
	anyT := depPkg.AddInterfaceType("", nil)

	outerT := depPkg.DeclareNamedType("example.com/dep.Outer")
	depPkg.CompleteStructType(outerT, []goir.FieldDesc{{Name: "X", TypeID: i64, Offset: 0}})
	ptrOuterT := depPkg.AddPointerType(outerT)

	secretMethSig := depPkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	secretIfaceT := depPkg.DeclareNamedType("example.com/dep.SecretIface")
	depPkg.CompleteInterfaceType(secretIfaceT, []goir.MethodDesc{
		{Name: "secret", PkgPath: "example.com/dep", SigID: secretMethSig},
	})
	ptrSecretIfaceT := depPkg.AddPointerType(secretIfaceT)

	baseT := depPkg.DeclareNamedType("example.com/dep.Base")
	depPkg.CompleteStructType(baseT, []goir.FieldDesc{{Name: "B", TypeID: i64, Offset: 0}})
	ptrBaseT := depPkg.AddPointerType(baseT)

	pubSig := depPkg.AddFuncType([]goir.TypeID{ptrOuterT}, nil, directive.CallConvGo, false)
	fbPub := depPkg.NewFuncBuilder("(*example.com/dep.Outer).Public", pubSig)
	fbPub.NewBlock().Set(goir.Ret())
	depPkg.AddFunc(fbPub)

	fbSec := depPkg.NewFuncBuilder("(*example.com/dep.Outer).secret", pubSig)
	fbSec.NewBlock().Set(goir.Ret())
	depPkg.AddFunc(fbSec)

	fbDead := depPkg.NewFuncBuilder("(*example.com/dep.Outer).deadUnexp", pubSig)
	db0 := fbDead.NewBlock()
	_, _ = db0.AddCall(fbDead.InitMem(), depPkg.InternSymbol("example.com/ext.Dead"), nil)
	db0.Set(goir.Ret())
	depPkg.AddFunc(fbDead)

	baseHiddenSig := depPkg.AddFuncType([]goir.TypeID{ptrBaseT}, nil, directive.CallConvGo, false)
	fbBaseHidden := depPkg.NewFuncBuilder("(*example.com/dep.Base).hidden", baseHiddenSig)
	bhb := fbBaseHidden.NewBlock()
	_, _ = bhb.AddCall(fbBaseHidden.InitMem(), depPkg.InternSymbol("example.com/ext.Dead"), nil)
	bhb.Set(goir.Ret())
	depPkg.AddFunc(fbBaseHidden)

	// Entry helper in depPkg boxes *Outer and *SecretIface.
	touchSig := depPkg.AddFuncType(nil, []goir.TypeID{anyT}, directive.CallConvGo, false)
	fbTouch := depPkg.NewFuncBuilder("example.com/dep.Touch", touchSig)
	tb0 := fbTouch.NewBlock()
	zo := tb0.AddOp(goir.OpConstZero, ptrOuterT, ssa.NoValue, 0, 0, 0)
	b1, m1 := tb0.AddMemOp(goir.OpMakeIface, fbTouch.InitMem(), 0, 0, ptrOuterT, []goir.TypeID{anyT}, zo.ID())
	zs := tb0.AddOp(goir.OpConstZero, ptrSecretIfaceT, ssa.NoValue, 0, 0, 0)
	_, _ = tb0.AddMemOp(goir.OpMakeIface, m1.ID(), 0, 0, ptrSecretIfaceT, []goir.TypeID{anyT}, zs.ID())
	tb0.Set(goir.Ret(b1[0].ID()))
	depPkg.AddFunc(fbTouch)

	depPkg.SetSummary(&goir.RawSummary{
		PkgPath: "example.com/dep",
		Reach:   &goir.ReachSummary{Imports: []string{"example.com/ext"}, InitPure: true},
	})
	if err := depPkg.VerifyAndFreeze(); err != nil {
		t.Fatalf("depPkg VerifyAndFreeze: %v", err)
	}
	depSum := goir.ComputeSummary(depPkg)

	// Consumer package embeds *dep.Base in an unboxed unnamed struct used only as a map key,
	// with a foreign FuncDecl for (*dep.Base).hidden.
	userPkg := goir.NewPackage("example.com/user", 8, 8)
	uI64 := userPkg.AddBasicType(goir.TypeInt64)
	uBase := userPkg.DeclareNamedType("example.com/dep.Base")
	userPkg.CompleteStructType(uBase, []goir.FieldDesc{{Name: "B", TypeID: uI64, Offset: 0}})
	uPtrBase := userPkg.AddPointerType(uBase)
	uAnonEmbed := userPkg.AddStructType("", []goir.FieldDesc{
		{Name: "Base", TypeID: uPtrBase, Offset: 0, Embedded: true},
	})
	uMapT := userPkg.AddMapType(uAnonEmbed, uI64)
	uHiddenSig := userPkg.AddFuncType([]goir.TypeID{uPtrBase}, nil, directive.CallConvGo, false)
	userPkg.AddFunc(userPkg.NewFuncBuilder("(*example.com/dep.Base).hidden", uHiddenSig))

	runSig := userPkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	fbRun := userPkg.NewFuncBuilder("example.com/user.Run", runSig)
	rb0 := fbRun.NewBlock()
	hint := rb0.AddOp(goir.OpConstInt, uI64, ssa.NoValue, 1, 0, 0)
	_, m1u := rb0.AddMemOp(goir.OpMapMake, fbRun.InitMem(), 0, 0, uMapT, []goir.TypeID{uMapT}, hint.ID())
	_, _ = rb0.AddCall(m1u.ID(), userPkg.InternSymbol("example.com/dep.Touch"), nil)
	rb0.Set(goir.Ret())
	userPkg.AddFunc(fbRun)

	userPkg.SetSummary(&goir.RawSummary{
		PkgPath: "example.com/user",
		Reach:   &goir.ReachSummary{Imports: []string{"example.com/dep"}, InitPure: true},
	})
	if err := userPkg.VerifyAndFreeze(); err != nil {
		t.Fatalf("userPkg VerifyAndFreeze: %v", err)
	}
	userSum := goir.ComputeSummary(userPkg)

	extSum := &goir.RawSummary{
		PkgPath: "example.com/ext",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "example.com/ext.Dead"}},
	}
	mainSum := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/user"}},
		Funcs: []goir.FuncSummary{
			{
				Sym:         "main.main",
				IsRoot:      true,
				DirectCalls: []string{"example.com/user.Run"},
				ReachUses:   goir.ReachUses{UsesReflect: true, UsesTypeLinks: true},
			},
		},
	}

	salt := sha256.Sum256([]byte("lower-unexp-promoted-v1"))
	facts := ipa.Analyze([]*goir.RawSummary{mainSum, userSum, depSum, extSum}, ipa.PlanOptions{
		EntryID:         "main",
		BuildConfigSalt: salt,
	})
	if !facts.Func("(*example.com/dep.Outer).Public").Reachable() ||
		!facts.Func("(*example.com/dep.Outer).secret").Reachable() {
		t.Fatal("expected Outer.Public and matched Outer.secret reachable in IPA")
	}
	if facts.Func("(*example.com/dep.Outer).deadUnexp").Reachable() ||
		facts.Func("(*example.com/dep.Base).hidden").Reachable() {
		t.Fatal("expected deadUnexp and (*dep.Base).hidden pruned in IPA")
	}

	depCGU, err := lower.Run(depPkg, facts, lower.Options{
		Target:              spec,
		HideInternalSymbols: true,
	})
	if err != nil {
		t.Fatalf("lower.Run(depPkg): %v", err)
	}
	assertCGUHasNoPrunedIPAFuncRefs(t, depCGU, facts)

	ptrOuterSym := reflectdata.TypeSymbol("example.com/dep", depPkg.Type(ptrOuterT))
	var hasPub, hasSec bool
	for _, g := range depCGU.Globals {
		if g.Sym != ptrOuterSym {
			continue
		}
		for _, r := range g.Relocs {
			if r.Sym == "(*example.com/dep.Outer).Public" {
				hasPub = true
			}
			if r.Sym == "(*example.com/dep.Outer).secret" {
				hasSec = true
			}
		}
	}
	if !hasPub || !hasSec {
		t.Fatalf("expected both Public (%v) and matched secret (%v) in %s", hasPub, hasSec, ptrOuterSym)
	}

	userCGU, err := lower.Run(userPkg, facts, lower.Options{
		Target:              spec,
		HideInternalSymbols: true,
	})
	if err != nil {
		t.Fatalf("lower.Run(userPkg): %v", err)
	}
	assertCGUHasNoPrunedIPAFuncRefs(t, userCGU, facts)
}
