package test

import (
	"testing"

	"github.com/xgo-dev/llgo/test/initorder"
)

// Package-level vars initialized through cross-package calls, one per
// shape: each must hold its constructed value before any init() body
// runs (Go spec order) and stay valid afterwards. The shapes mirror the
// _demo/esp-init-smoke baremetal guard; this test covers the same
// scheduling contract on hosted toolchains.
var (
	initP = initorder.New()
	initI = initorder.NewIface().(*initorder.T)
	initE = initorder.Annotate(initorder.NewErr())
	initQ = initorder.NewErr()
	initL = &initorder.T{A: 7, S: "a-local"}
)

// initSawP records whether initP was already non-nil inside init.
var initSawP bool

func init() {
	initSawP = initP != nil
	initorder.Record("test")
}

func TestPackageInitShapes(t *testing.T) {
	if got := initorder.Log(); len(got) != 2 || got[0] != "initorder" || got[1] != "test" {
		t.Fatalf("init order = %v, want [initorder test]", got)
	}
	if !initSawP {
		t.Fatal("initP was nil inside init: package vars ran after init body")
	}
	if initP == nil || initP.A != 42 || initP.S != "b-new" {
		t.Fatalf("pointer-call shape: got %+v, want A=42 S=b-new", initP)
	}
	if initI == nil || initI.Get() != 43 {
		t.Fatalf("iface-assert shape: Get() = %d, want 43", initI.Get())
	}
	if initE == nil || initE.Code != 117 || initE.Error() != "b-err" {
		t.Fatalf("assert-annotate shape: got %+v, want code=117 text=b-err", initE)
	}
	if initQ == nil || initQ.Error() != "b-err" {
		t.Fatalf("plain-error shape: Error() = %v, want b-err", initQ)
	}
	if initL == nil || initL.A != 7 {
		t.Fatalf("composite-literal shape: got %+v, want A=7", initL)
	}
	nt := initorder.New()
	if nt == nil || nt.A != 42 {
		t.Fatalf("runtime call: got %+v, want A=42", nt)
	}
}
