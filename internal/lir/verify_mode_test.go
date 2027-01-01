package lir_test

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
)

var lirVerifyEnabledInInit = lir.VerifyEnabled()

func TestLIRVerifyModeDefaultAndExplicit(t *testing.T) {
	t.Setenv("LLGO_VERIFY", "")
	base := strings.ToLower(filepath.Base(os.Args[0]))
	if (strings.HasSuffix(base, ".test") || strings.HasSuffix(base, ".test.exe")) && !lirVerifyEnabledInInit {
		t.Fatal("lir.VerifyEnabled() must default to true during package init() in go test")
	}
	if !lir.VerifyEnabled() {
		t.Fatal("lir.VerifyEnabled() must default to true during go test")
	}
	if lir.ExplicitVerifyEnabled() {
		t.Fatal("lir.ExplicitVerifyEnabled() must be false without PushVerify or LLGO_VERIFY")
	}

	// Replacing flag.CommandLine (and os.Args[0]) must not disable verification.
	origFlags := flag.CommandLine
	origArgs := os.Args
	defer func() {
		flag.CommandLine = origFlags
		os.Args = origArgs
	}()
	flag.CommandLine = flag.NewFlagSet("replaced", flag.ContinueOnError)
	os.Args = []string{"custom-binary"}
	if !lir.VerifyEnabled() {
		t.Fatal("lir.VerifyEnabled() must remain true after replacing flag.CommandLine")
	}
	flag.CommandLine = origFlags
	os.Args = origArgs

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
