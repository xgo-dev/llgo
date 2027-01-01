package compiler

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
)

// Build the actual command, so these checks also exercise its argument parsing,
// process lifetime and error status.
func subprocess(t *testing.T) *Exec {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "llgo-compile.exe")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/llgo-compile").CombinedOutput(); err != nil {
		t.Fatalf("build llgo-compile: %v\n%s", err, out)
	}
	return &Exec{Path: bin}
}

func TestAnalyzeProgramParity(t *testing.T) {
	ctx := t.Context()
	child := subprocess(t)
	req := &AnalyzeRequest{
		Options: ipa.PlanOptions{EntryID: "main", BuildConfigSalt: [32]byte{42}},
		Summaries: []*goir.RawSummary{
			{PkgPath: "dep", Funcs: []goir.FuncSummary{{Sym: "dep.F", LocalSafepoint: true}}},
			{PkgPath: "main", Funcs: []goir.FuncSummary{{Sym: "main.main", IsRoot: true, DirectCalls: []string{"dep.F"}}}, Reach: &goir.ReachSummary{Imports: []string{"dep"}}},
		},
	}
	a, err := new(Local).AnalyzeProgram(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	b, err := child.AnalyzeProgram(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	aa, err := a.Facts.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	bb, err := b.Facts.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(aa, b.encoded) || !bytes.Equal(aa, bb) || a.Facts.SliceHash("dep") == ([32]byte{}) || a.Facts.SliceHash("dep") != b.Facts.SliceHash("dep") {
		t.Fatal("IPA facts or dependency slice changed across the process boundary")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	for _, c := range []Compiler{new(Local), child} {
		if _, err := c.AnalyzeProgram(canceled, req); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled analysis: %v", err)
		}
	}
	// A failed child must be surfaced, not silently replaced by a local run.
	bad := &Exec{Path: child.Path, Args: []string{"-bad-flag"}}
	if _, err := bad.AnalyzeProgram(ctx, req); err == nil || !strings.Contains(err.Error(), "usage:") {
		t.Fatalf("lost compiler failure: %v", err)
	}
	if _, err := child.AnalyzeProgram(ctx, req); err != nil {
		t.Fatalf("retry: %v", err)
	}
}

func TestServeRejectsInvalidInputs(t *testing.T) {
	for _, tc := range []struct {
		version uint32
		want    string
	}{{protocolVersion + 1, "version"}, {protocolVersion, "checksum"}} {
		var buf bytes.Buffer
		if err := binary.Write(&buf, binary.LittleEndian, frameHeader{Version: tc.version}); err != nil {
			t.Fatal(err)
		}
		if err := Serve(t.Context(), &buf, io.Discard, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("wanted %q, got %v", tc.want, err)
		}
	}
	var buf bytes.Buffer
	if err := send(&buf, "analyze", analysisInput{Summaries: [][]byte{[]byte("truncated")}}); err != nil {
		t.Fatal(err)
	}
	if err := Serve(t.Context(), &buf, io.Discard, nil); err == nil {
		t.Fatal("accepted corrupt package summary")
	}
}

func TestAnalyzeProgramPreservesContractChecks(t *testing.T) {
	t.Setenv("LLGO_VERIFY", "0")
	goir.PushVerify()
	defer goir.PopVerify()
	child := subprocess(t)
	for _, test := range []struct {
		pkg  string
		fn   goir.FuncSummary
		code string
	}{
		{"main", goir.FuncSummary{Sym: "main.main", IsRoot: true, IsNoSplit: true, LocalSuspend: true}, "LLGO0176"},
		{"runtime", goir.FuncSummary{Sym: "runtime.unlistedInternalDecl", IsDecl: true}, "LLGO0177"},
	} {
		req := &AnalyzeRequest{
			Options:   ipa.PlanOptions{EntryID: test.pkg},
			Summaries: []*goir.RawSummary{{PkgPath: test.pkg, Funcs: []goir.FuncSummary{test.fn}}},
		}
		for _, c := range []Compiler{new(Local), child} {
			if _, err := c.AnalyzeProgram(t.Context(), req); err == nil || !strings.Contains(err.Error(), test.code) {
				t.Fatalf("%T: expected %s, got %v", c, test.code, err)
			}
		}
	}
}

func TestExecForwardsLIRVerification(t *testing.T) {
	t.Setenv("LLGO_VERIFY", "0")
	goir.SetVerifyModeForTest(-1)
	defer goir.SetVerifyModeForTest(0)
	lir.SetVerifyModeForTest(-1)
	defer lir.SetVerifyModeForTest(0)
	// The child checks the runtime declaration only when LLGO_VERIFY is set.
	child := subprocess(t)
	req := &AnalyzeRequest{
		Options: ipa.PlanOptions{EntryID: "runtime"},
		Summaries: []*goir.RawSummary{{PkgPath: "runtime", Funcs: []goir.FuncSummary{
			{Sym: "runtime.unlistedInternalDecl", IsDecl: true},
		}}},
	}
	if _, err := child.AnalyzeProgram(t.Context(), req); err != nil {
		t.Fatalf("verification disabled: %v", err)
	}
	lir.PushVerify()
	defer lir.PopVerify()
	if _, err := child.AnalyzeProgram(t.Context(), req); err == nil || !strings.Contains(err.Error(), "LLGO0177") {
		t.Fatalf("LIR-only verification did not reach the worker: %v", err)
	}
}

func TestExecCancelRunningChild(t *testing.T) {
	if marker := os.Getenv("LLGO_TEST_CHILD_READY"); marker != "" {
		if err := os.WriteFile(marker, nil, 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Second)
		return
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ready")
	t.Setenv("LLGO_TEST_CHILD_READY", marker)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	child := &Exec{Path: bin, Args: []string{"-test.run=^TestExecCancelRunningChild$"}}
	done := make(chan error, 1)
	go func() { done <- child.invoke(ctx, "analyze", analysisInput{}, new([]byte)) }()
	for {
		select {
		case err := <-done:
			t.Fatalf("child exited before cancellation: %v", err)
		case <-ctx.Done():
			t.Fatal("child did not start")
		case <-time.After(10 * time.Millisecond):
			if _, err := os.Stat(marker); err == nil {
				cancel()
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("canceled child returned %v", err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("canceled compiler did not exit")
				}
				return
			}
		}
	}
}
