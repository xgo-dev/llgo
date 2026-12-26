package main

import (
	"espinitsmoke/a"
	"espinitsmoke/b"
	"espinitsmoke/o"
)

func init() {
	o.Record("main")
}

func main() {
	println("esp-init-smoke: package-init + var-init shapes, no esp-idf")

	fail := false
	check := func(name string, ok bool) {
		if ok {
			println(name + ": PASS")
		} else {
			println(name + ": FAIL")
			fail = true
		}
	}

	// Init scheduling: the recorded order must be exactly b, a, main.
	markers := ""
	for i, m := range o.Log() {
		if i > 0 {
			markers += ","
		}
		markers += m
	}
	check("init order markers (b,a,main)", markers == "b,a,main")

	// Spec order: package vars are initialized before any init body.
	check("spec order (vars before init)", a.XPObserved)

	// The four var-init shapes plus the no-call control.
	check("shape pointer-call", func() bool {
		return a.XP != nil && a.XP.A == 42 && a.XP.S == "b-new"
	}())
	check("shape iface-assert", func() bool {
		return a.XI != nil && a.XI.Get() == 43
	}())
	check("shape assert-annotate", func() bool {
		return a.XE != nil && a.XE.Code == 117 && a.XE.Error() == "b-err"
	}())
	check("shape plain-error", func() bool {
		return a.XErr != nil && a.XErr.Error() == "b-err"
	}())
	check("shape composite-literal", func() bool {
		return a.XL != nil && a.XL.A == 7
	}())

	// Control: the same call outside the init phase.
	t := b.New()
	check("runtime-call control", t != nil && t.A == 42)

	if fail {
		println("smoke FAIL")
	} else {
		println("smoke PASS")
	}
	println("smoke done")
}
