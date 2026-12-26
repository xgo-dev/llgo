package a

import (
	"espinitsmoke/b"
	"espinitsmoke/o"
)

// The shapes this smoke guards. Go initializes package-level vars
// before any init() body runs, and imported packages before importers,
// so every initializer below must have produced its value by the time
// a.init executes - the smoke asserts that as the spec-order check.
var (
	// XP is the base shape: cross-package call returning a pointer.
	XP = b.New()
	// XI is the iface-assert shape: cross-package call returning an
	// interface, asserted immediately in the initializer.
	XI = b.NewIface().(*b.T)
	// XE is the assert-annotate shape: assert plus a field write, the
	// historical esperr newSentinel helper.
	XE = annotate(b.NewErr())
	// XErr is the plain-error shape: interface var, no assertion.
	XErr = b.NewErr()
	// XL is the control: composite literal, no call in the initializer.
	XL = &b.T{A: 7, S: "a-local"}
)

// XPObserved records whether XP was already non-nil inside init.
var XPObserved bool

func annotate(e error) *b.MyErr {
	me := e.(*b.MyErr)
	if me != nil {
		me.Code = 117
	}
	return me
}

func init() {
	XPObserved = XP != nil
	o.Record("a")
}
