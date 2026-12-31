package b

import "espinitsmoke/o"

// T is the payload every shape below hands across the package boundary.
type T struct {
	A int
	S string
}

// I is the interface *T satisfies; the iface-assert shape exercises the
// itab path in package var-init context.
type I interface {
	Get() int
}

// Get lets *T satisfy I.
func (t *T) Get() int { return t.A }

// MyErr mirrors the historical esperr sentinel target: an error whose
// concrete type is asserted back and then annotated.
type MyErr struct {
	Code int32
	Text string
}

func (e *MyErr) Error() string { return e.Text }

// New returns the concrete pointer cross-package.
func New() *T { return &T{A: 42, S: "b-new"} }

// NewIface returns the interface, not the pointer, cross-package.
func NewIface() I { return &T{A: 43, S: "b-iface"} }

// NewErr returns the stdlib error interface cross-package.
func NewErr() error { return &MyErr{Code: 116, Text: "b-err"} }

func init() {
	o.Record("b")
}
