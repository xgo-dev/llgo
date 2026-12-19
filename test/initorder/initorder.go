// Package initorder provides the cross-package constructors and the init
// marker recorder for TestPackageInitShapes (pkginit_test.go): a companion
// package is required so package-level vars can be initialized through
// cross-package calls, which is the scheduling path the test guards.
package initorder

// recorded collects the init markers in execution order: this package's
// init runs first, then the test package's.
var recorded []string

// Record appends one init marker.
func Record(marker string) { recorded = append(recorded, marker) }

// Log returns the markers recorded so far, in call order.
func Log() []string { return recorded }

// T is the payload the shapes below hand across the package boundary.
type T struct {
	A int
	S string
}

// Iface is the interface *T satisfies; the iface-assert shape exercises
// the itab path in package var-init context.
type Iface interface {
	Get() int
}

// Get lets *T satisfy Iface.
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
func NewIface() Iface { return &T{A: 43, S: "b-iface"} }

// NewErr returns the stdlib error interface cross-package.
func NewErr() error { return &MyErr{Code: 116, Text: "b-err"} }

// Annotate is the assert-annotate shape: assert NewErr's result back to
// the concrete type and write a field on it.
func Annotate(e error) *MyErr {
	me := e.(*MyErr)
	if me != nil {
		me.Code = 117
	}
	return me
}

func init() {
	Record("initorder")
}
