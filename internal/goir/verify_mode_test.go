package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func TestGoIRVerifyModeGating(t *testing.T) {
	if !goir.VerifyEnabled() {
		t.Fatal("goir.VerifyEnabled() must default to true during go test")
	}

	goir.SetVerifyModeForTest(-1)
	defer goir.SetVerifyModeForTest(0)

	if goir.VerifyEnabled() {
		t.Fatal("goir.VerifyEnabled() should be false when overridden off")
	}

	p := goir.NewPackage("example.com/fastgoir", 8, 8)
	if err := p.VerifyAndFreeze(); err != nil {
		t.Fatalf("fast VerifyAndFreeze: %v", err)
	}
	if !p.IsFrozen() {
		t.Fatal("fast VerifyAndFreeze must still seal Package")
	}

	goir.PushVerify()
	defer goir.PopVerify()
	if !goir.VerifyEnabled() {
		t.Fatal("PushVerify must force goir.VerifyEnabled() == true")
	}
}
