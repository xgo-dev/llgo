package reflectabi

import (
	"reflect"
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/test/go/reflectabi/internal/ptrtothisdep"
)

type ptrToThisLocal struct {
	N int
}

type ptrToThisPlainNew struct {
	N int
}

func TestReflectPointerToLazyAndCanonicalIdentity(t *testing.T) {
	pointerTo := reflect.PointerTo

	// No static *ptrToThisLocal is referenced anywhere, exercising runtime synthesis.
	local := reflect.TypeOf(ptrToThisLocal{})
	localPtr := pointerTo(local)
	if localPtr.Kind() != reflect.Pointer || localPtr.Elem() != local {
		t.Fatalf("synthesized pointer type mismatch: %v", localPtr)
	}

	plainNew := reflect.TypeOf(ptrToThisPlainNew{})
	wantNew := reflect.TypeOf((*ptrToThisPlainNew)(nil))
	if reflect.New(plainNew).Type() != wantNew {
		t.Fatal("reflect.New returned non-canonical local pointer type")
	}
	var localValue ptrToThisPlainNew
	if reflect.NewAt(plainNew, unsafe.Pointer(&localValue)).Type() != wantNew {
		t.Fatal("reflect.NewAt returned non-canonical local pointer type")
	}
	if reflect.ValueOf(&localValue).Elem().Addr().Type() != wantNew {
		t.Fatal("reflect.Value.Addr returned non-canonical local pointer type")
	}

	plain := reflect.TypeOf(ptrtothisdep.Plain{})
	plainPtr := reflect.TypeOf((*ptrtothisdep.Plain)(nil))
	if pointerTo(plain) != plainPtr {
		t.Fatal("reflect.PointerTo returned non-canonical imported pointer type")
	}
	if reflect.New(plain).Type() != plainPtr {
		t.Fatal("reflect.New returned non-canonical imported pointer type")
	}
	var value ptrtothisdep.Plain
	if reflect.NewAt(plain, unsafe.Pointer(&value)).Type() != plainPtr {
		t.Fatal("reflect.NewAt returned non-canonical imported pointer type")
	}
	if reflect.ValueOf(&value).Elem().Addr().Type() != plainPtr {
		t.Fatal("reflect.Value.Addr returned non-canonical imported pointer type")
	}

	withMethod := reflect.TypeOf(ptrtothisdep.WithMethod{})
	withMethodPtr := reflect.TypeOf((*ptrtothisdep.WithMethod)(nil))
	if pointerTo(withMethod) != withMethodPtr {
		t.Fatal("method-bearing pointer type is not canonical")
	}
	if _, ok := withMethodPtr.MethodByName("Value"); !ok {
		t.Fatal("promoted value-receiver method missing")
	}
	if _, ok := withMethodPtr.MethodByName("Pointer"); !ok {
		t.Fatal("pointer-receiver method missing")
	}
	result := reflect.New(withMethod).MethodByName("Pointer").Call(nil)
	if len(result) != 1 || result[0].Int() != 42 {
		t.Fatalf("pointer-receiver method call = %v, want [42]", result)
	}
}
