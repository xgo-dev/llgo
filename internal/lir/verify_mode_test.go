package lir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
)

func TestLIRVerifyModeDefaultAndExplicit(t *testing.T) {
	t.Setenv("LLGO_VERIFY", "")
	if !lir.VerifyEnabled() {
		t.Fatal("lir.VerifyEnabled() must default to true during go test")
	}
	if lir.ExplicitVerifyEnabled() {
		t.Fatal("lir.ExplicitVerifyEnabled() must be false without PushVerify or LLGO_VERIFY")
	}

	t.Setenv("LLGO_VERIFY", "1")
	if !lir.ExplicitVerifyEnabled() {
		t.Fatal("lir.ExplicitVerifyEnabled() must be true when LLGO_VERIFY=1")
	}
	t.Setenv("LLGO_VERIFY", "false")
	if lir.ExplicitVerifyEnabled() {
		t.Fatal("lir.ExplicitVerifyEnabled() must be false when LLGO_VERIFY=false")
	}

	lir.SetVerifyModeForTest(-1)
	defer lir.SetVerifyModeForTest(0)
	if lir.VerifyEnabled() {
		t.Fatal("lir.VerifyEnabled() should be false when overridden off")
	}

	lir.PushVerify()
	defer lir.PopVerify()
	if !lir.VerifyEnabled() || !lir.ExplicitVerifyEnabled() {
		t.Fatal("PushVerify must force both VerifyEnabled() and ExplicitVerifyEnabled() == true")
	}
}
