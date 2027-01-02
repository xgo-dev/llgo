package e2e

import (
	"testing"
)

// TestE2E_PromotedAliasAnonStruct_Issue2844 verifies issue #2844 and
// cross-package promoted methods on aliases to anonymous structs (including
// embedded generics, reflect.PointerTo without static *T, and ambiguous
// embedded method shadows) at both -O0 and default optimization.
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

type Box[T any] struct{ X T }

func (b Box[T]) Get() T     { return b.X }
func (b *Box[T]) GetPtr() T { return b.X }
`)
	writeTestFile(t, modDir, "pkga/pkga.go", `package pkga

import "example.com/alias2844/pkg0"

type LocalConflict struct{}

func (LocalConflict) Dup() int { return 11 }

type Alias = struct{ pkg0.S }
type AliasGen = struct{ pkg0.Box[int] }
type AliasAmb = struct {
	LocalConflict
	pkg0.Conflict
}

type GenAmb[T any] struct {
	LocalConflict
	pkg0.Conflict
	Extra T
}

type Wrapper struct {
	A    Alias
	Anon struct{ pkg0.S }
	AG   AliasGen
	Amb  AliasAmb
	GA   GenAmb[int]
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
	// Value-only boxing: PointerTo(T) must still expose pointer-receiver PM.
	var valOnly any = T{I: 8}
	ptLocal := reflect.PointerTo(reflect.TypeOf(valOnly))
	if _, ok := ptLocal.MethodByName("PM"); !ok {
		t.Fatalf("PointerTo(T) missing PM (NumMethod=%d)", ptLocal.NumMethod())
	}

	// Cross-package unboxed aliases held inside pkga.Wrapper.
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

	// Direct GlobalA must not be poisoned by pkga's LinkOnceODR descriptor.
	av := reflect.ValueOf(&pkga.GlobalA)
	if !av.MethodByName("Ptr").IsValid() {
		t.Fatalf("&pkga.GlobalA missing Ptr (NumMethod=%d)", av.Type().NumMethod())
	}
	if got := int(av.MethodByName("Ptr").Call(nil)[0].Int()); got != 20 {
		t.Fatalf("GlobalA.Ptr() = %d, want 20", got)
	}

	// Embedded foreign generic Box[int] inside unboxed AliasGen (value-only).
	agt := wt.Field(2).Type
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

	// Ambiguous embedded methods must not be promoted on AliasAmb or GenAmb[int].
	for _, idx := range []int{3, 4} {
		at := wt.Field(idx).Type
		if _, ok := at.MethodByName("Dup"); ok {
			t.Fatalf("Field(%d) wrongly promoted ambiguous method Dup", idx)
		}
		if _, ok := reflect.PointerTo(at).MethodByName("Dup"); ok {
			t.Fatalf("*Field(%d) wrongly promoted ambiguous method Dup", idx)
		}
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
