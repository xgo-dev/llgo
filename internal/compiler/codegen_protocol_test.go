package compiler

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/pgo"
	"github.com/xgo-dev/llgo/target"
)

// Drive both sides of the actual protocol. The optimizer must ask for the
// imported definition before it can return a lowered unit.
func TestServeLowerBodyExchange(t *testing.T) {
	req, lib := codegenFixture(t)
	local, err := new(Local).GenerateCode(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	want, err := lir.EncodeCGU(local.CGU)
	if err != nil {
		t.Fatal(err)
	}
	input, err := lowerPayload(req)
	if err != nil {
		t.Fatal(err)
	}
	partial, err := goir.EncodeExportedBodies(lib, map[string]bool{"dep.Double": true})
	if err != nil {
		t.Fatal(err)
	}
	warm, err := goir.DecodeExportedBodies(partial)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		pkg       *goir.Package
		wrongKind bool
	}{
		{"unexpected reply", nil, true},
		{"full package", lib, false},
		{"selective export", warm, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, worker := net.Pipe()
			defer client.Close()
			if err := client.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				defer worker.Close()
				done <- Serve(t.Context(), worker, worker, nil)
			}()
			enc, dec := client, client
			if err := send(enc, "lower", input); err != nil {
				t.Fatal(err)
			}
			msg, err := receive(dec)
			if err != nil || msg.Kind != "body" {
				t.Fatalf("expected body request, got %v, %v", msg, err)
			}
			var path string
			if err := msg.decode(&path); err != nil || path != "dep" {
				t.Fatalf("requested %q: %v", path, err)
			}
			if tc.wrongKind {
				if err := send(enc, "lower.result", partial); err != nil {
					t.Fatal(err)
				}
				if _, err := receive(dec); !errors.Is(err, io.EOF) {
					t.Fatalf("published output after protocol failure: %v", err)
				}
				if err := <-done; err == nil || !strings.Contains(err.Error(), "missing imported body response") {
					t.Fatalf("wrong reply: %v", err)
				}
				return
			}
			source := &BodySource{Paths: req.Bodies.Paths, Load: func(string) (*goir.Package, error) { return tc.pkg, nil }}
			if err := source.respond(msg, enc); err != nil {
				t.Fatal(err)
			}
			reply, err := receive(dec)
			if err != nil || reply.Kind != "lower.result" {
				t.Fatalf("expected lowered unit: %v, %v", reply, err)
			}
			var result lowerReply
			if err := reply.decode(&result); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(result.CGU, want) {
				t.Fatal("wire lowering changed LIR")
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}

	// Re-encoding a warm dependency must retain signatures needed by
	// devirtualization even if the body was deliberately omitted.
	raw, err := goir.EncodeImport(warm)
	if err != nil {
		t.Fatal(err)
	}
	dep, err := goir.DecodeImport(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !dep.Func("dep.Slow").IsDecl() || !dep.Func("dep.Slow").Sig().Identical(lib.Func("dep.Slow").Sig()) ||
		!dep.Func("dep.Double").IsDefined() || goir.FuncBodyHash(dep.Func("dep.Double")) != goir.FuncBodyHash(lib.Func("dep.Double")) {
		t.Fatal("import lost a signature or inline definition")
	}
}

func TestServeRejectsBrokenCodegenInputs(t *testing.T) {
	req, _ := codegenFixture(t)
	good, err := lowerPayload(req)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, kind string
		input      any
		response   any
	}{
		{"malformed lower", "lower", 42, nil},
		{"damaged package", "lower", lowerInput{Package: []byte("bad"), Facts: good.Facts}, nil},
		{"damaged facts", "lower", lowerInput{Package: good.Package, Facts: []byte("bad")}, nil},
		{"malformed emit", "emit", 42, nil},
		{"damaged LIR", "emit", emitInput{CGU: []byte("bad")}, nil},
		{"no backend", "emit", emitInput{IR: "declare void @f()"}, nil},
		{"missing body", "lower", good, nil},
		{"wrong body type", "lower", good, 42},
		{"damaged body", "lower", good, []byte("bad")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var in, out bytes.Buffer
			enc := &in
			if err := send(enc, tc.kind, tc.input); err != nil {
				t.Fatal(err)
			}
			if tc.response != nil {
				if err := send(enc, "body.result", tc.response); err != nil {
					t.Fatal(err)
				}
			}
			if err := Serve(t.Context(), &in, &out, nil); err == nil {
				t.Fatal("invalid request succeeded")
			}
			dec := &out
			if tc.input == good {
				if msg, err := receive(dec); err != nil || msg.Kind != "body" {
					t.Fatalf("expected body request: %v", err)
				}
			}
			if _, err := receive(dec); !errors.Is(err, io.EOF) {
				t.Fatalf("unexpected result after failure: %v", err)
			}
		})
	}
}

func TestServeEmitBackendLifetime(t *testing.T) {
	req, _ := codegenFixture(t)
	result, err := new(Local).GenerateCode(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	data, err := lir.EncodeCGU(result.CGU)
	if err != nil {
		t.Fatal(err)
	}
	opts := backend.Options{Target: req.Options.Target, EmitIR: true}
	var ir string
	for _, name := range []string{"LIR", "text", "wrong fingerprint"} {
		be, err := llvm.New(llvm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		in := emitInput{Options: opts, BackendID: be.ID(), Fingerprint: be.Fingerprint(), IR: ir}
		if name == "LIR" {
			in.CGU = data
		}
		if name == "wrong fingerprint" {
			in.Fingerprint[0] ^= 1
		}
		var wire, out bytes.Buffer
		if err := send(&wire, "emit", in); err != nil {
			t.Fatal(err)
		}
		err = Serve(t.Context(), &wire, &out, func(backend.ActionConfig) (backend.Backend, error) { return be, nil })
		if _, closeErr := be.CompileIR("", opts); closeErr == nil || !strings.Contains(closeErr.Error(), "closed") {
			t.Fatalf("%s leaked backend: %v", name, closeErr)
		}
		if name == "wrong fingerprint" {
			if err == nil || !strings.Contains(err.Error(), "backend mismatch") || out.Len() != 0 {
				t.Fatalf("mismatch: %v, output=%d", err, out.Len())
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		msg, err := receive(&out)
		if err != nil || msg.Kind != "emit.result" {
			t.Fatalf("%s: %v", name, err)
		}
		var reply backend.CompileOutput
		if err := msg.decode(&reply); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(reply.IR, "main.main") || (ir != "" && reply.IR != ir) {
			t.Fatalf("%s changed emitted IR", name)
		}
		ir = reply.IR
	}
}

func TestCodegenRequestValidation(t *testing.T) {
	req, _ := codegenFixture(t)
	badLoader := *req
	badLoader.Bodies = &BodySource{Paths: []string{"dep"}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, c := range []Compiler{new(Local), new(Exec)} {
		if _, err := c.GenerateCode(ctx, req); !errors.Is(err, context.Canceled) {
			t.Fatalf("%T canceled: %v", c, err)
		}
		for _, bad := range []*CodegenRequest{
			nil, {}, {Package: req.Package, Emit: &EmitRequest{}},
			{Package: req.Package}, {Emit: &EmitRequest{}},
			{Emit: &EmitRequest{CGU: &lir.CGU{}, IR: "invalid"}}, &badLoader,
		} {
			if res, err := c.GenerateCode(t.Context(), bad); res != nil || err == nil || strings.Contains(err.Error(), "start") {
				t.Fatalf("%T did not reject request before dispatch: %v", c, err)
			}
		}
	}
	req.Package = req.Package.Derive()
	req.Package.Freeze()
	if _, err := new(Exec).GenerateCode(t.Context(), req); err == nil || !strings.Contains(err.Error(), "Stage 2") {
		t.Fatalf("submitted noncanonical GoIR: %v", err)
	}
}

func TestCompilerCoroPolicy(t *testing.T) {
	for _, tc := range []struct {
		explicit string
		spec     *target.Spec
		want     coro.Mode
	}{
		{"", nil, coro.ModeStackless},
		{"", &target.Spec{GOOS: "none"}, coro.ModeNone},
		{" single ", &target.Spec{Scheduler: "pthread"}, coro.ModeNone},
	} {
		if got, err := ParseCoroMode(tc.explicit, tc.spec); err != nil || got != tc.want {
			t.Errorf("%q: got %v,%v", tc.explicit, got, err)
		}
	}
	if _, err := ParseCoroMode("", &target.Spec{Scheduler: "pthread"}); err == nil || !strings.Contains(err.Error(), "not yet implemented") {
		t.Fatalf("unsupported pthread scheduler: %v", err)
	}
	if _, err := ParseCoroMode("STACKFUL", nil); err == nil || !strings.Contains(err.Error(), "not yet implemented") {
		t.Fatalf("unsupported stackful mode: %v", err)
	}
	if _, err := ParseCoroMode("unsupported", nil); err == nil {
		t.Fatal("unknown coroutine mode accepted")
	}
}

// A worker can only ask for the packages selected by the driver. A denied
// request must never invoke the loader or write a partial response.
func TestBodySourceLimits(t *testing.T) {
	var calls int
	source := &BodySource{Paths: []string{"dep"}, Load: func(path string) (*goir.Package, error) {
		calls++
		return goir.NewPackage(path, 8, 8), nil // mutable artifacts cannot be sent
	}}
	for _, payload := range []any{"dep/other", 42, "dep"} {
		var request, reply bytes.Buffer
		if err := send(&request, "body", payload); err != nil {
			t.Fatal(err)
		}
		msg, err := receive(&request)
		if err != nil {
			t.Fatal(err)
		}
		if err := source.respond(msg, &reply); err == nil || reply.Len() != 0 {
			t.Fatalf("published invalid body for %v: %v", payload, err)
		}
	}
	if calls != 1 {
		t.Fatalf("loader invoked %d times", calls)
	}
}

func TestBodyLookupRetainsFirstFailure(t *testing.T) {
	missing := errors.New("missing package")
	var paths []string
	lookup := bodyLookup{source: &BodySource{Paths: []string{"dep.v2", "dep"}, Load: func(path string) (*goir.Package, error) {
		paths = append(paths, path)
		if path == "dep.v2" {
			return nil, nil
		}
		return nil, missing
	}}}
	for _, sym := range []string{"unknown.F", "(*dep.v2.T).F", "(dep.v2.T).G", "dep.Bad", "dep.Other"} {
		if _, ok := lookup.read(sym); ok {
			t.Fatalf("found unavailable %q", sym)
		}
	}
	if strings.Join(paths, ",") != "dep.v2,dep" || !errors.Is(lookup.err, missing) || !strings.Contains(lookup.err.Error(), "dep.Bad") {
		t.Fatalf("loads %v, error %v", paths, lookup.err)
	}
}

func TestCancelWhileReadingBody(t *testing.T) {
	req, lib := codegenFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req.Bodies.Load = func(string) (*goir.Package, error) { cancel(); return lib, nil }
	if result, err := new(Local).GenerateCode(ctx, req); result != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled lowering returned %v, %v", result, err)
	}
}

func TestCodegenPerPackageFlags(t *testing.T) {
	req, _ := codegenFixture(t)
	req.Bodies.Load = func(path string) (*goir.Package, error) {
		return nil, errors.New("unexpected body read for " + path)
	}
	for _, disabled := range []bool{false, true} {
		req.Options.DisableOpt = disabled
		req.Options.BlockedInlinePkgs = nil
		if !disabled {
			req.Options.BlockedInlinePkgs = map[string]bool{"dep": true}
		}
		var want [32]byte
		for _, cc := range []Compiler{new(Local), subprocess(t)} {
			out, err := cc.GenerateCode(t.Context(), req)
			if err != nil {
				t.Fatalf("%T: %v", cc, err)
			}
			if !out.CGU.IsFrozen() {
				t.Fatalf("%T: mutable codegen result", cc)
			}
			if want != ([32]byte{}) && out.CGU.Hash != want {
				t.Fatal("cross-mode codegen mismatch")
			}
			want = out.CGU.Hash
			found := false
			for _, f := range out.CGU.Funcs {
				if f.Spec.Sym == "main.main" {
					found = true
					if (f.Spec.Attr&lir.AttrOptNone != 0) != disabled {
						t.Fatalf("%T: DisableOpt=%v, attr=%v", cc, disabled, f.Spec.Attr)
					}
				}
			}
			if !found {
				t.Fatal("missing main.main")
			}
		}
	}
}

func TestPGOActionIndexes(t *testing.T) {
	req, _ := codegenFixture(t)
	prof := (&pgo.Profile{
		TotalWeight: 100,
		Edges:       map[pgo.EdgeKey]uint64{{Caller: "main.main", Callee: "dep.Double"}: 100},
		CallSites:   map[pgo.CallSiteKey]uint64{{Caller: "main.main", Line: 3, Callee: "dep.Double"}: 100},
	}).WithIndexes()
	req.Options.PGO = prof
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(req.Options); err != nil {
		t.Fatal(err)
	}
	var restored LowerOptions
	if err := gob.NewDecoder(&buf).Decode(&restored); err != nil {
		t.Fatal(err)
	}
	indexed := restored.PGO.WithIndexes()
	if indexed.CallSiteWeight("main.main", 4, "dep.Double") != 0 || indexed.CallSiteWeight("main.main", 3, "dep.Double") != 100 {
		t.Fatal("line-specific PGO weights were not restored")
	}
	if PGOInlineCostLimit(indexed, "dep") == 0 {
		t.Fatal("expected non-zero PGOInlineCostLimit for hot package dep")
	}
	if PGOInlineCostLimit(nil, "dep") != 0 {
		t.Fatal("expected 0 PGOInlineCostLimit for nil profile")
	}
	for _, cc := range []Compiler{new(Local), subprocess(t)} {
		if _, err := cc.GenerateCode(t.Context(), req); err != nil {
			t.Fatalf("%T: %v", cc, err)
		}
	}
	// Concurrent GenerateCode calls sharing one *target.Spec with distinct
	// explicit Options.PGO values must execute cleanly with zero shared state.
	var wg sync.WaitGroup
	errs := make([]error, 8)
	local := new(Local)
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := *req
			if idx%2 == 0 {
				r.Options.PGO = indexed
			} else {
				r.Options.PGO = nil
			}
			_, errs[idx] = local.GenerateCode(t.Context(), &r)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent worker %d: %v", i, err)
		}
	}
}

func TestRuntimeBodyLookupLinkname(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	rt, err := new(Local).CompilePackage(t.Context(), &CompileRequest{
		PkgPath: "runtime", Target: spec,
		Files: []SourceFile{{Name: "r.go", Data: []byte("package runtime\n//go:linkname pin sync.runtime_procPin\nfunc pin() int { return 1 }\n")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	loads := 0
	lookup := bodyLookup{source: &BodySource{Paths: []string{"runtime", "sync"}, Load: func(path string) (*goir.Package, error) {
		loads++
		if path != "runtime" {
			t.Fatalf("runtime helper resolved through %q", path)
		}
		return rt.Package, nil
	}}}
	for range 2 {
		if fn, ok := lookup.readRuntime("sync.runtime_procPin"); !ok || !fn.IsDefined() {
			t.Fatalf("missing linknamed runtime definition: %v", lookup.err)
		}
	}
	if loads != 1 {
		t.Fatalf("loaded runtime %d times", loads)
	}
}
