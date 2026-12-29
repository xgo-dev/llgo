package closure_test

import "testing"

type closureEnvNilReceiver struct{}

func (p *closureEnvNilReceiver) IsNil() bool {
	return p == nil
}

func zeroSizedCapture() func() int {
	captured := struct{}{}
	return func() int {
		if captured != (struct{}{}) {
			return 0
		}
		return 42
	}
}

func zeroSizedAddressCapture() (func() *struct{}, *struct{}) {
	captured := struct{}{}
	return func() *struct{} { return &captured }, &captured
}

func zeroSizedPointerCapture(pointer *struct{}) func() bool {
	return func() bool { return pointer == nil }
}

func TestZeroSizedCapturesAndNilReceiverMethodValues(t *testing.T) {
	if got := zeroSizedCapture()(); got != 42 {
		t.Fatalf("zeroSizedCapture()() = %d, want 42", got)
	}
	addressClosure, address := zeroSizedAddressCapture()
	if addressClosure() != address {
		t.Fatal("zero-sized capture address mismatch")
	}
	if !zeroSizedPointerCapture(nil)() {
		t.Fatal("zero-sized pointer capture did not preserve nil")
	}

	var receiver *closureEnvNilReceiver
	method := receiver.IsNil
	if !method() {
		t.Fatal("nil receiver method value returned false")
	}

	var typedNil interface{ IsNil() bool } = receiver
	interfaceMethod := typedNil.IsNil
	if !interfaceMethod() {
		t.Fatal("typed-nil interface method value returned false")
	}
}
