package semantics

import (
	"reflect"
	"testing"

	"github.com/xgo-dev/llgo/test/go/semantics/internal/foreignmethod"
)

// TestUncomparableIfaceEqDiscard verifies that discarded interface and
// composite equality expressions (`_ = v1 == v2`) still panic when dynamic
// types are uncomparable instead of being pruned as dead code.
func TestUncomparableIfaceEqDiscard(t *testing.T) {
	mustPanic := func(label string, fn func()) {
		t.Helper()
		defer func() {
			if r := recover(); r == nil {
				t.Fatalf("did not panic: %s", label)
			}
		}()
		fn()
	}

	at := reflect.ArrayOf(6, reflect.TypeOf([]int(nil)))
	av := reflect.New(at).Elem()
	mustPanic("ArrayOf", func() { _ = av.Interface() == av.Interface() })

	st := reflect.StructOf([]reflect.StructField{{Name: "X", Type: reflect.TypeOf([]int(nil))}})
	sv := reflect.New(st).Elem()
	mustPanic("StructOf", func() { _ = sv.Interface() == sv.Interface() })

	type box struct{ v any }
	b1 := box{v: []int{1}}
	b2 := box{v: []int{1}}
	mustPanic("StructWithIface", func() { _ = b1 == b2 })
}

type foreignMethodWrapped struct {
	*foreignmethod.Base
}

// TestPromotedForeignUnexportedMethod verifies that embedding a type from
// another package promotes its unexported methods so the outer type satisfies
// foreign interfaces containing unexported methods.
func TestPromotedForeignUnexportedMethod(t *testing.T) {
	var obj foreignmethod.Object = &foreignMethodWrapped{Base: foreignmethod.NewBase("ok", 77)}
	name, code := foreignmethod.Inspect(obj)
	if name != "ok" || code != 77 {
		t.Fatalf("Inspect = (%q, %d), want (\"ok\", 77)", name, code)
	}
}
