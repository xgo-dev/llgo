package e2e

import (
	"testing"
)

// TestE2E_PromotedAliasAnonStruct_Issue2844 verifies issue #2844 and
// cross-package promoted methods on aliases to anonymous structs (including
// embedded generics, shadow/body ordering, late fixed-point returned structs,
// reflect.PointerTo without static *T, diamond shared-ancestor ambiguity, and
// independent named generic structs) at both -O0 and default optimization.
func TestE2E_PromotedAliasAnonStruct_Issue2844(t *testing.T) {
	t.Parallel()
	requireClang(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/alias2844\n\ngo 1.24\n")
	writeTestFile(t, modDir, "pkg0/pkg0.go", `package pkg0

type S struct{ V int }

func (s S) Val() int  { return s.V + 10 }
func (s *S) Ptr() int { return s.V + 20 }

type Conflict struct{}

func (Conflict) Dup() int { return 99 }

type GenConflict struct{}

func (GenConflict) GenDup() int { return 88 }

type GenBase struct{ N int }

func (g GenBase) BaseVal() int  { return g.N + 100 }
func (g GenBase) Override() int { return g.N + 1 }

type Box[T any] struct{ X T }

func (b Box[T]) Get() T     { return b.X }
func (b *Box[T]) GetPtr() T { return b.X }

type First[T any] struct{ V T }

func (f First[T]) Next() struct{ Box[T] } {
	return struct{ Box[T] }{Box: Box[T]{X: f.V}}
}

type DiamondLeaf struct{ K int }

func (d DiamondLeaf) LeafVal() int { return d.K + 7 }

type DiamondCommon struct{ DiamondLeaf }
type DiamondA struct{ DiamondCommon }
type DiamondB struct{ DiamondCommon }
`)
	writeTestFile(t, modDir, "pkga/pkga.go", `package pkga

import "example.com/alias2844/pkg0"

type LocalConflict struct{}

func (LocalConflict) Dup() int { return 11 }

type LocalGenConflict struct{}

func (LocalGenConflict) GenDup() int { return 22 }

type LocalGet struct{}

func (LocalGet) Get() int { return -1 }

type Alias = struct{ pkg0.S }
type BadBoxAlias = struct {
	LocalGet
	pkg0.Box[int]
}
type AliasGen = struct{ pkg0.Box[int] }
type AliasAmb = struct {
	LocalConflict
	pkg0.Conflict
}
type FirstAlias = struct{ pkg0.First[string] }
type DiamondAlias = struct {
	pkg0.DiamondA
	pkg0.DiamondB
}
type SingleDiamondA = struct{ pkg0.DiamondA }

type GenAmb[T any] struct {
	LocalGenConflict
	pkg0.GenConflict
	pkg0.GenBase
	Extra T
}

func (g GenAmb[T]) Override() int { return g.GenBase.N + 500 }

type Wrapper struct {
	A       Alias
	Anon    struct{ pkg0.S }
	BadBox  BadBoxAlias
	AG      AliasGen
	Amb     AliasAmb
	GA      GenAmb[int]
	First   FirstAlias
	Diamond DiamondAlias
	Single  SingleDiamondA
}

var GlobalW Wrapper
var GlobalA Alias
`)
	writeTestFile(t, modDir, "alias_test.go", `package alias2844

import (
	"reflect"
	"testing"

	"example.com/alias2844/pkga"
)

type I int

func (i I) M() int   { return int(i) + 1 }
func (i *I) PM() int { return int(*i) + 2 }

type T = struct{ I }
type T2 = T

var layoutMetadata any = (*T)(nil)

func TestIssue2844ReproAndCrossPkg(t *testing.T) {
	f1 := T.M
	f2 := struct{ I }.M
	f3 := (*T).PM
	f4 := T2.M
	v := T{I: 5}
	if f1(v) != 6 || f2(v) != 6 || f3(&v) != 7 || f4(v) != 6 || v.M() != 6 || (&v).PM() != 7 {
		t.Fatal("direct/method-expr mismatch on T")
	}
	if !reflect.ValueOf(layoutMetadata).MethodByName("M").IsValid() {
		t.Fatal("(*T)(nil).MethodByName(M) invalid")
	}
	if !reflect.ValueOf(layoutMetadata).MethodByName("PM").IsValid() {
		t.Fatal("(*T)(nil).MethodByName(PM) invalid")
	}
	var valOnly any = T{I: 8}
	ptLocal := reflect.PointerTo(reflect.TypeOf(valOnly))
	if _, ok := ptLocal.MethodByName("PM"); !ok {
		t.Fatalf("PointerTo(T) missing PM (NumMethod=%d)", ptLocal.NumMethod())
	}

	wt := reflect.TypeOf(pkga.GlobalW)
	for _, idx := range []int{0, 1} {
		ft := wt.Field(idx).Type
		m, ok := ft.MethodByName("Val")
		if !ok {
			t.Fatalf("Wrapper.Field(%d) missing Val (NumMethod=%d)", idx, ft.NumMethod())
		}
		pft := reflect.PointerTo(ft)
		pm, pok := pft.MethodByName("Ptr")
		if !pok {
			t.Fatalf("*Wrapper.Field(%d) missing Ptr (NumMethod=%d)", idx, pft.NumMethod())
		}
		nv := reflect.New(ft)
		if got := int(m.Func.Call([]reflect.Value{nv.Elem()})[0].Int()); got != 10 {
			t.Fatalf("Field(%d).Val() = %d, want 10", idx, got)
		}
		if got := int(pm.Func.Call([]reflect.Value{nv})[0].Int()); got != 20 {
			t.Fatalf("*Field(%d).Ptr() = %d, want 20", idx, got)
		}
	}

	av := reflect.ValueOf(&pkga.GlobalA)
	if !av.MethodByName("Ptr").IsValid() {
		t.Fatalf("&pkga.GlobalA missing Ptr (NumMethod=%d)", av.Type().NumMethod())
	}
	if got := int(av.MethodByName("Ptr").Call(nil)[0].Int()); got != 20 {
		t.Fatalf("GlobalA.Ptr() = %d, want 20", got)
	}

	// BadBox (field 2) must reject ambiguous Get without suppressing Box[int].Get on AG (field 3).
	badBoxT := wt.Field(2).Type
	if _, ok := badBoxT.MethodByName("Get"); ok {
		t.Fatal("BadBoxAlias wrongly promoted ambiguous Get")
	}
	agt := wt.Field(3).Type
	gm, gok := agt.MethodByName("Get")
	if !gok {
		t.Fatalf("AliasGen missing Get (NumMethod=%d)", agt.NumMethod())
	}
	gpm, gpok := reflect.PointerTo(agt).MethodByName("GetPtr")
	if !gpok {
		t.Fatalf("*AliasGen missing GetPtr (NumMethod=%d)", reflect.PointerTo(agt).NumMethod())
	}
	gnv := reflect.New(agt)
	if got := int(gm.Func.Call([]reflect.Value{gnv.Elem()})[0].Int()); got != 0 {
		t.Fatalf("AliasGen.Get() = %d, want 0", got)
	}
	if got := int(gpm.Func.Call([]reflect.Value{gnv})[0].Int()); got != 0 {
		t.Fatalf("*AliasGen.GetPtr() = %d, want 0", got)
	}

	// AliasAmb (field 4) must omit ambiguous Dup.
	ambT := wt.Field(4).Type
	if _, ok := ambT.MethodByName("Dup"); ok {
		t.Fatal("AliasAmb wrongly promoted ambiguous Dup")
	}

	// GenAmb[int] (field 5): independent GenDup ambiguity + callable promoted BaseVal & overriding Override.
	gaVal := reflect.ValueOf(pkga.GlobalW).Field(5)
	if gaVal.MethodByName("GenDup").IsValid() {
		t.Fatal("GenAmb[int] wrongly promoted ambiguous GenDup")
	}
	if reflect.PointerTo(gaVal.Type()).NumMethod() == 0 {
		t.Fatal("*GenAmb[int] has 0 methods")
	}
	if _, ok := reflect.PointerTo(gaVal.Type()).MethodByName("GenDup"); ok {
		t.Fatal("*GenAmb[int] wrongly promoted ambiguous GenDup")
	}
	if got := int(gaVal.MethodByName("BaseVal").Call(nil)[0].Int()); got != 100 {
		t.Fatalf("GenAmb[int].BaseVal() = %d, want 100", got)
	}
	if got := int(gaVal.MethodByName("Override").Call(nil)[0].Int()); got != 500 {
		t.Fatalf("GenAmb[int].Override() = %d, want 500", got)
	}

	// Fixed-point late generic return (field 6): First[string].Next() returns struct{ Box[string] }.
	firstVal := reflect.New(wt.Field(6).Type).Elem()
	firstVal.Field(0).Field(0).SetString("hello")
	nextM := firstVal.MethodByName("Next")
	if !nextM.IsValid() {
		t.Fatal("FirstAlias missing Next")
	}
	retBox := nextM.Call(nil)[0]
	retGet := retBox.MethodByName("Get")
	if !retGet.IsValid() {
		t.Fatalf("returned struct{Box[string]} missing Get (NumMethod=%d)", retBox.Type().NumMethod())
	}
	if got := retGet.Call(nil)[0].String(); got != "hello" {
		t.Fatalf("returned struct{Box[string]}.Get() = %q, want hello", got)
	}

	// Diamond shared-ancestor ambiguity (field 7) vs unambiguous single path (field 8).
	diamT := wt.Field(7).Type
	if _, ok := diamT.MethodByName("LeafVal"); ok {
		t.Fatal("DiamondAlias wrongly promoted ambiguous LeafVal")
	}
	if _, ok := reflect.PointerTo(diamT).MethodByName("LeafVal"); ok {
		t.Fatal("*DiamondAlias wrongly promoted ambiguous LeafVal")
	}
	singleVal := reflect.ValueOf(pkga.GlobalW).Field(8)
	if got := int(singleVal.MethodByName("LeafVal").Call(nil)[0].Int()); got != 7 {
		t.Fatalf("SingleDiamondA.LeafVal() = %d, want 7", got)
	}
}
`)

	for _, opt := range []string{"-O0", ""} {
		opts := buildOpts{Dir: modDir, Opt: opt}
		args := opts.commonArgs(t, "test")
		stdout, stderr, err := runLLGOCommand(t, modDir, nil, args...)
		if err != nil {
			t.Fatalf("llgo test (opt=%q) failed: %v\nstdout:\n%s\nstderr:\n%s", opt, err, stdout, stderr)
		}
	}
}
