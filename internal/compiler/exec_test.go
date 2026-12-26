package compiler

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

// Build the actual command, so these checks also exercise its argument parsing,
// process lifetime and error status.
func subprocess(t *testing.T) *Exec {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "compile.exe")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/compile").CombinedOutput(); err != nil {
		t.Fatalf("build compile: %v\n%s", err, out)
	}
	return &Exec{Path: bin, Args: []string{"-action"}}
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
	if !bytes.Equal(aa, bb) || a.Facts.SliceHash("dep") == ([32]byte{}) || a.Facts.SliceHash("dep") != b.Facts.SliceHash("dep") {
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
		if err := gob.NewEncoder(&buf).Encode(frame{Ref: artifactRef{Version: tc.version}, Data: []byte("bad")}); err != nil {
			t.Fatal(err)
		}
		if err := Serve(t.Context(), &buf, io.Discard, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("wanted %q, got %v", tc.want, err)
		}
	}
	var buf bytes.Buffer
	if err := send(gob.NewEncoder(&buf), "analyze", analysisInput{Summaries: [][]byte{[]byte("truncated")}}); err != nil {
		t.Fatal(err)
	}
	if err := Serve(t.Context(), &buf, io.Discard, nil); err == nil {
		t.Fatal("accepted corrupt package summary")
	}
}
