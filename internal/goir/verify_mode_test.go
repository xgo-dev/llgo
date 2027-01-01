package goir_test

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

var goirVerifyEnabledInInit = goir.VerifyEnabled()

func TestGoIRVerifyModeGating(t *testing.T) {
	t.Setenv("LLGO_VERIFY", "")
	base := strings.ToLower(filepath.Base(os.Args[0]))
	if (strings.HasSuffix(base, ".test") || strings.HasSuffix(base, ".test.exe")) && !goirVerifyEnabledInInit {
		t.Fatal("goir.VerifyEnabled() must default to true during package init() in go test")
	}
	if !goir.VerifyEnabled() {
		t.Fatal("goir.VerifyEnabled() must default to true during go test")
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
	if !goir.VerifyEnabled() {
		t.Fatal("goir.VerifyEnabled() must remain true after replacing flag.CommandLine")
	}
	flag.CommandLine = origFlags
	os.Args = origArgs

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
