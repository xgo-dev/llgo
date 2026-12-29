package semantics

import (
	"bytes"
	"fmt"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/test/go/semantics/internal/unexportediface"
)

type abiMethodT struct {
	n int
}

func (t abiMethodT) Demo1() int  { return t.n }
func (t *abiMethodT) Demo2() int { return t.n }
func (t *abiMethodT) demo3() int { return t.n }

type abiMethodI1 interface{ Demo1() int }
type abiMethodI2 interface{ Demo2() int }

type abiMethodPointer[T any] struct {
	_ [0]*T
	v unsafe.Pointer
}

func (x *abiMethodPointer[T]) Load() *T     { return (*T)(atomic.LoadPointer(&x.v)) }
func (x *abiMethodPointer[T]) Store(val *T) { atomic.StorePointer(&x.v, unsafe.Pointer(val)) }

type abiMethodIP interface {
	Store(*any)
	Load() *any
}

func TestAnonymousStructPromotedAndGenericInterfaceMethods(t *testing.T) {
	var p abiMethodIP = &abiMethodPointer[any]{}
	var a any = 100
	p.Store(&a)
	if (*p.Load()).(int) != 100 {
		t.Fatal("generic atomic Pointer[any] interface dispatch failed")
	}

	var n1 abiMethodI1 = &abiMethodT{100}
	var n2 abiMethodI1 = abiMethodT{100}
	var n3 abiMethodI2 = &abiMethodT{100}
	if n1.Demo1() != 100 || n2.Demo1() != 100 || n3.Demo2() != 100 {
		t.Fatal("named interface dispatch failed")
	}

	var a1 abiMethodI1 = &struct {
		m int
		*abiMethodT
	}{10, &abiMethodT{100}}
	var a2 abiMethodI1 = struct {
		m int
		*abiMethodT
	}{10, &abiMethodT{100}}
	var a3 abiMethodI1 = struct {
		m int
		abiMethodT
	}{10, abiMethodT{100}}
	var a4 abiMethodI1 = &struct {
		m int
		abiMethodT
	}{10, abiMethodT{100}}
	if a1.Demo1() != 100 || a2.Demo1() != 100 || a3.Demo1() != 100 || a4.Demo1() != 100 {
		t.Fatal("anonymous struct Demo1 dispatch failed")
	}

	var a5 abiMethodI2 = &struct {
		m int
		abiMethodT
	}{10, abiMethodT{100}}
	var a6 abiMethodI2 = struct {
		m int
		*abiMethodT
	}{10, &abiMethodT{100}}
	if a5.Demo2() != 100 || a6.Demo2() != 100 {
		t.Fatal("anonymous struct Demo2 dispatch failed")
	}

	var a7 interface {
		Demo1() int
		Demo2() int
	} = struct {
		m int
		*abiMethodT
	}{10, &abiMethodT{100}}
	if a7.Demo1() != 100 || a7.Demo2() != 100 {
		t.Fatal("two-method anonymous interface dispatch failed")
	}

	var a8 interface {
		Demo1() int
		Demo2() int
		demo3() int
	} = struct {
		m int
		*abiMethodT
	}{10, &abiMethodT{100}}
	if a8.Demo1() != 100 || a8.Demo2() != 100 || a8.demo3() != 100 {
		t.Fatal("three-method anonymous interface with unexported slot failed")
	}

	var s fmt.Stringer = &struct {
		m int
		*bytes.Buffer
	}{10, bytes.NewBufferString("hello")}
	if s.String() != "hello" {
		t.Fatalf("promoted bytes.Buffer.String() = %q, want hello", s.String())
	}
}

func TestCrossPackageInterfaceUnexportedMethods(t *testing.T) {
	rect := unexportediface.NewRectangle(5.0, 3.0)
	if !unexportediface.RegisterShape(rect, 42) {
		t.Fatal("RegisterShape returned false")
	}
	if got := rect.GetID(); got != 42 {
		t.Fatalf("rect.GetID() = %d, want 42", got)
	}
	if got := rect.Area(); got != 15.0 {
		t.Fatalf("rect.Area() = %v, want 15", got)
	}
}
