package compiler

import (
	"bytes"
	"encoding/gob"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

// Exercise the worker side of the protocol directly. A valid frame must
// preserve the analysis policy and produce exactly one usable result.
func TestServeAnalysis(t *testing.T) {
	summary, err := goir.EncodeRawSummary(&goir.RawSummary{
		PkgPath: "main",
		Funcs:   []goir.FuncSummary{{Sym: "main.main", IsRoot: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := analysisInput{
		Summaries: [][]byte{summary},
		Options:   ipa.PlanOptions{EntryID: "main", PluginHostOpenWorld: true},
	}
	var in, out bytes.Buffer
	if err := send(gob.NewEncoder(&in), "analyze", req); err != nil {
		t.Fatal(err)
	}
	if err := Serve(t.Context(), &in, &out, nil); err != nil {
		t.Fatal(err)
	}
	dec := gob.NewDecoder(&out)
	reply, err := receive(dec)
	if err != nil {
		t.Fatal(err)
	}
	if reply.Ref.Kind != "analyze.result" {
		t.Fatalf("unexpected response %q", reply.Ref.Kind)
	}
	var data []byte
	if err := reply.decode(&data); err != nil {
		t.Fatal(err)
	}
	facts, err := ipa.UnmarshalProgramFacts(data)
	if err != nil {
		t.Fatal(err)
	}
	if !facts.ProgramCaps().PluginHostOpenWorld || facts.SliceHash("main") == ([32]byte{}) {
		t.Fatal("response lost plugin policy or entry slice")
	}
	if err := dec.Decode(new(frame)); !errors.Is(err, io.EOF) {
		t.Fatalf("unexpected trailing data after analysis: %v", err)
	}
}

func TestServeRejectsIncompleteActions(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		payload    any
	}{
		{"missing frame", "", nil},
		{"unknown operation", "unknown", analysisInput{}},
		{"wrong payload", "analyze", "unrelated"},
		{"empty analysis", "analyze", analysisInput{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var in, out bytes.Buffer
			if tc.payload != nil {
				if err := send(gob.NewEncoder(&in), tc.kind, tc.payload); err != nil {
					t.Fatal(err)
				}
			}
			if err := Serve(t.Context(), &in, &out, nil); err == nil || out.Len() != 0 {
				t.Fatalf("bad action produced %d bytes, error %v", out.Len(), err)
			}
		})
	}
}

func TestAnalyzeValidatesBeforeStartingChild(t *testing.T) {
	child := &Exec{Path: filepath.Join(t.TempDir(), "missing-compiler")}
	local := new(Local)
	for _, req := range []*AnalyzeRequest{nil, {}, {Summaries: []*goir.RawSummary{nil}}} {
		_, localErr := local.AnalyzeProgram(t.Context(), req)
		_, childErr := child.AnalyzeProgram(t.Context(), req)
		if localErr == nil || childErr == nil || localErr.Error() != childErr.Error() {
			t.Fatalf("invalid request %v: local=%v exec=%v", req, localErr, childErr)
		}
	}
	req := &AnalyzeRequest{Summaries: []*goir.RawSummary{{PkgPath: "main"}}, Options: ipa.PlanOptions{EntryID: "main"}}
	// Windows may fail while looking for an executable extension, before
	// the OS attempts to launch the missing file.
	if _, err := child.AnalyzeProgram(t.Context(), req); !errors.Is(err, os.ErrNotExist) && !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("unavailable compiler should return the launch error, got %v", err)
	}
	for _, c := range []Compiler{local, child} {
		if err := c.Close(); err != nil {
			t.Errorf("%T close after failure: %v", c, err)
		}
	}
}
