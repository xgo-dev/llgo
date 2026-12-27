package gotest

import (
	"reflect"
	"testing"
)

type noInterfaceE struct{}

//go:nointerface
func (noInterfaceE) EBad() int { return 1 }

func (noInterfaceE) EGood() int { return 2 }

type noInterfaceX[T any] struct {
	noInterfaceE
}

//go:nointerface
func (noInterfaceX[T]) XBad() int { return 3 }

func (noInterfaceX[T]) XGood() int { return 4 }

type noInterfaceW struct {
	noInterfaceX[int]
}

type noInterfacePtrBase struct{}

//go:nointerface
func (*noInterfacePtrBase) PBad() int { return 5 }

func (*noInterfacePtrBase) PGood() int { return 6 }

type noInterfacePtrWrap struct {
	noInterfacePtrBase
}

func TestNoInterfaceMethodsDoNotImplementInterfaces(t *testing.T) {
	if got := (noInterfaceE{}).EBad(); got != 1 {
		t.Fatalf("direct nointerface method call = %d, want 1", got)
	}
	if got := (noInterfaceX[int]{}).XBad(); got != 3 {
		t.Fatalf("direct generic nointerface method call = %d, want 3", got)
	}
	ptrWrap := noInterfacePtrWrap{}
	if got := ptrWrap.PBad(); got != 5 {
		t.Fatalf("direct promoted pointer nointerface method call = %d, want 5", got)
	}

	checkNoInterface[noInterfaceE, interface{ EBad() int }, interface{ EGood() int }](t, "E")
	checkNoInterface[noInterfaceX[int], interface{ EBad() int }, interface{ EGood() int }](t, "X.E")
	checkNoInterface[noInterfaceX[int], interface{ XBad() int }, interface{ XGood() int }](t, "X")
	checkNoInterface[noInterfaceW, interface{ EBad() int }, interface{ EGood() int }](t, "W.E")
	checkNoInterface[noInterfaceW, interface{ XBad() int }, interface{ XGood() int }](t, "W.X")
	checkNoInterface[noInterfacePtrWrap, interface{ PBad() int }, interface{ PGood() int }](t, "promoted pointer")
}

func checkNoInterface[T any, Bad any, Good any](t *testing.T, name string) {
	t.Helper()
	v := any(new(T))
	_, badOK := v.(Bad)
	if want := !noInterfaceMethodsFiltered; badOK != want {
		t.Fatalf("%s: nointerface method assertion = %v, want %v", name, badOK, want)
	}
	if _, goodOK := v.(Good); !goodOK {
		t.Fatalf("%s: normal method did not satisfy interface", name)
	}
}

type noInterfaceOnlyBad struct{}

//go:nointerface
func (noInterfaceOnlyBad) OnlyBad() int { return 7 }

type noInterfaceShadowGood struct {
	noInterfaceE
}

func (noInterfaceShadowGood) EBad() int { return 10 }

type noInterfaceShadowBad struct {
	noInterfaceE
}

//go:nointerface
func (noInterfaceShadowBad) EGood() int { return 20 }

func TestNoInterfaceReflectAndExpressions(t *testing.T) {
	// Direct method expressions and bound method values remain callable.
	if got := noInterfaceE.EBad(noInterfaceE{}); got != 1 {
		t.Fatalf("E.EBad method expr = %d, want 1", got)
	}
	if got := (*noInterfaceE).EBad(&noInterfaceE{}); got != 1 {
		t.Fatalf("(*E).EBad method expr = %d, want 1", got)
	}
	if got := noInterfaceX[int].XBad(noInterfaceX[int]{}); got != 3 {
		t.Fatalf("X[int].XBad method expr = %d, want 3", got)
	}
	if got := noInterfaceW.EBad(noInterfaceW{}); got != 1 {
		t.Fatalf("W.EBad method expr = %d, want 1", got)
	}
	if got := noInterfaceW.XBad(noInterfaceW{}); got != 3 {
		t.Fatalf("W.XBad method expr = %d, want 3", got)
	}
	var pw noInterfacePtrWrap
	if got := (*noInterfacePtrWrap).PBad(&pw); got != 5 {
		t.Fatalf("(*PWrap).PBad method expr = %d, want 5", got)
	}
	eVal := noInterfaceE{}
	eMethodVal := eVal.EBad
	if got := eMethodVal(); got != 1 {
		t.Fatalf("e.EBad method value = %d, want 1", got)
	}
	wVal := noInterfaceW{}
	wMethodVal := wVal.XBad
	if got := wMethodVal(); got != 3 {
		t.Fatalf("w.XBad method value = %d, want 3", got)
	}
	if got := (noInterfaceOnlyBad{}).OnlyBad(); got != 7 {
		t.Fatalf("OnlyBad direct call = %d, want 7", got)
	}
	if got := (noInterfaceShadowBad{}).EGood(); got != 20 {
		t.Fatalf("ShadowBad direct call = %d, want 20", got)
	}

	// Non-pointer value assertions and anonymous embedded structs.
	wantBad := !noInterfaceMethodsFiltered
	if _, ok := any(noInterfaceE{}).(interface{ EBad() int }); ok != wantBad {
		t.Fatalf("value E.(EBad) = %v, want %v", ok, wantBad)
	}
	if _, ok := any(noInterfaceE{}).(interface{ EGood() int }); !ok {
		t.Fatal("value E.(EGood) = false, want true")
	}
	if _, ok := any(noInterfaceOnlyBad{}).(interface{ OnlyBad() int }); ok != wantBad {
		t.Fatalf("value OnlyBad.(OnlyBad) = %v, want %v", ok, wantBad)
	}
	if _, ok := any(&noInterfaceOnlyBad{}).(interface{ OnlyBad() int }); ok != wantBad {
		t.Fatalf("ptr OnlyBad.(OnlyBad) = %v, want %v", ok, wantBad)
	}
	anonVal := struct{ noInterfaceE }{}
	if _, ok := any(anonVal).(interface{ EBad() int }); ok != wantBad {
		t.Fatalf("anon struct.(EBad) = %v, want %v", ok, wantBad)
	}
	if _, ok := any(anonVal).(interface{ EGood() int }); !ok {
		t.Fatal("anon struct.(EGood) = false, want true")
	}

	// Shadowing: normal outer method overrides embedded nointerface method, and
	// nointerface outer method hides embedded normal method from interfaces.
	if sg, ok := any(noInterfaceShadowGood{}).(interface{ EBad() int }); !ok || sg.EBad() != 10 {
		t.Fatalf("ShadowGood.(EBad) ok=%v, want true returning 10", ok)
	}
	if _, ok := any(&noInterfaceShadowBad{}).(interface{ EGood() int }); ok != wantBad {
		t.Fatalf("ShadowBad.(EGood) = %v, want %v", ok, wantBad)
	}

	// Type switch matching.
	switch any(new(noInterfaceW)).(type) {
	case interface{ XBad() int }:
		if noInterfaceMethodsFiltered {
			t.Fatal("type switch unexpectedly matched nointerface XBad")
		}
	case interface{ XGood() int }:
		// expected when filtered
	default:
		t.Fatal("type switch did not match XGood")
	}

	// reflect.Type method table inspection (NumMethod, MethodByName, Implements).
	badEface := reflect.TypeOf((*interface{ EBad() int })(nil)).Elem()
	goodEface := reflect.TypeOf((*interface{ EGood() int })(nil)).Elem()
	checkReflect := func(name string, rt reflect.Type, wantFilteredCount, wantUnfilteredCount int, badName, goodName string) {
		t.Helper()
		wantCount := wantUnfilteredCount
		if noInterfaceMethodsFiltered {
			wantCount = wantFilteredCount
		}
		if got := rt.NumMethod(); got != wantCount {
			t.Fatalf("%s: NumMethod() = %d, want %d", name, got, wantCount)
		}
		if _, ok := rt.MethodByName(badName); ok != wantBad {
			t.Fatalf("%s: MethodByName(%q) = %v, want %v", name, badName, ok, wantBad)
		}
		if goodName != "" {
			if _, ok := rt.MethodByName(goodName); !ok {
				t.Fatalf("%s: MethodByName(%q) = false, want true", name, goodName)
			}
		}
	}

	rtE := reflect.TypeOf(noInterfaceE{})
	checkReflect("E", rtE, 1, 2, "EBad", "EGood")
	if got := rtE.Implements(badEface); got != wantBad {
		t.Fatalf("E.Implements(EBad) = %v, want %v", got, wantBad)
	}
	if !rtE.Implements(goodEface) {
		t.Fatal("E.Implements(EGood) = false, want true")
	}
	checkReflect("*E", reflect.TypeOf(&noInterfaceE{}), 1, 2, "EBad", "EGood")
	checkReflect("*X[int]", reflect.TypeOf(&noInterfaceX[int]{}), 2, 4, "XBad", "XGood")
	checkReflect("*W", reflect.TypeOf(&noInterfaceW{}), 2, 4, "EBad", "EGood")
	checkReflect("*PWrap", reflect.TypeOf(&noInterfacePtrWrap{}), 1, 2, "PBad", "PGood")
	checkReflect("OnlyBad", reflect.TypeOf(noInterfaceOnlyBad{}), 0, 1, "OnlyBad", "")
	checkReflect("*OnlyBad", reflect.TypeOf(&noInterfaceOnlyBad{}), 0, 1, "OnlyBad", "")
}
