package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

func TestReflectCallAndFinalizerFileSelectionAcrossTargets(t *testing.T) {
	cases := []struct {
		goos, goarch string
		want         []string
		forbid       []string
	}{
		{
			goos: "darwin", goarch: "arm64",
			want:   []string{"reflectcall.go", "reflectcall_arm64.go", "finalizer.go", "finalizer_index.go"},
			forbid: []string{"reflectcall_amd64.go", "reflectcall_windows_amd64.go", "reflectcall_generic.go", "finalizer_stub.go"},
		},
		{
			goos: "linux", goarch: "arm64",
			want:   []string{"reflectcall.go", "reflectcall_arm64.go", "finalizer.go", "finalizer_index.go"},
			forbid: []string{"reflectcall_amd64.go", "reflectcall_windows_amd64.go", "reflectcall_generic.go", "finalizer_stub.go"},
		},
		{
			goos: "linux", goarch: "amd64",
			want:   []string{"reflectcall.go", "reflectcall_amd64.go", "finalizer.go", "finalizer_index.go"},
			forbid: []string{"reflectcall_arm64.go", "reflectcall_windows_amd64.go", "reflectcall_generic.go", "finalizer_stub.go"},
		},
		{
			goos: "windows", goarch: "amd64",
			want:   []string{"reflectcall.go", "reflectcall_windows_amd64.go", "finalizer.go", "finalizer_index.go"},
			forbid: []string{"reflectcall_arm64.go", "reflectcall_amd64.go", "reflectcall_generic.go", "finalizer_stub.go"},
		},
		{
			goos: "linux", goarch: "386",
			want:   []string{"reflectcall.go", "reflectcall_generic.go", "finalizer.go", "finalizer_index.go"},
			forbid: []string{"reflectcall_arm64.go", "reflectcall_amd64.go", "reflectcall_windows_amd64.go", "finalizer_stub.go"},
		},
		{
			goos: "linux", goarch: "arm",
			want:   []string{"reflectcall.go", "reflectcall_generic.go", "finalizer.go", "finalizer_index.go"},
			forbid: []string{"reflectcall_arm64.go", "reflectcall_amd64.go", "reflectcall_windows_amd64.go", "finalizer_stub.go"},
		},
		{
			goos: "wasip1", goarch: "wasm",
			want:   []string{"finalizer.go", "finalizer_index.go"},
			forbid: []string{"reflectcall.go", "reflectcall_arm64.go", "reflectcall_amd64.go", "reflectcall_windows_amd64.go", "reflectcall_generic.go", "finalizer_stub.go"},
		},
		{
			goos: "js", goarch: "wasm",
			want:   []string{"finalizer.go", "finalizer_index.go"},
			forbid: []string{"reflectcall.go", "reflectcall_arm64.go", "reflectcall_amd64.go", "reflectcall_windows_amd64.go", "reflectcall_generic.go", "finalizer_stub.go"},
		},
	}

	for _, tc := range cases {
		ps, err := overlay.Resolve("runtime", overlay.Config{
			Target:  &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch},
			GoMinor: 27,
		})
		if err != nil {
			t.Fatalf("Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
		}
		names := make([]string, 0, len(ps.Sources))
		for _, sf := range ps.Sources {
			names = append(names, sf.Name)
		}
		for _, w := range tc.want {
			if !slices.Contains(names, w) {
				t.Fatalf("%s/%s: missing %q in %v", tc.goos, tc.goarch, w, names)
			}
		}
		for _, f := range tc.forbid {
			if slices.Contains(names, f) {
				t.Fatalf("%s/%s: unexpected %q in %v", tc.goos, tc.goarch, f, names)
			}
		}
	}
}

// TestRuntimeErrorVarsDeclaredAsErrorInterface guards against regression of
// math/bits linkname ABI mismatches where divideError/overflowError must have
// interface type `error`, never concrete `errorString`.
func TestRuntimeErrorVarsDeclaredAsErrorInterface(t *testing.T) {
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:  &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		GoMinor: 27,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	var coreSrc []byte
	for _, sf := range ps.Sources {
		if sf.Name == "core.go" {
			coreSrc = sf.Src
			break
		}
	}
	if len(coreSrc) == 0 {
		t.Fatal("core.go not found in runtime overlay")
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "core.go", coreSrc, 0)
	if err != nil {
		t.Fatalf("parse core.go: %v", err)
	}
	found := map[string]string{}
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			typeName := ""
			if id, ok := vs.Type.(*ast.Ident); ok {
				typeName = id.Name
			}
			for _, name := range vs.Names {
				if name.Name == "divideError" || name.Name == "overflowError" {
					found[name.Name] = typeName
				}
			}
		}
	}
	for _, sym := range []string{"divideError", "overflowError"} {
		if got := found[sym]; got != "error" {
			t.Fatalf("runtime.%s declared type = %q, want %q (must match math/bits linkname)", sym, got, "error")
		}
	}
}

func TestRuntimeStdSymbolsAndPushesAudit(t *testing.T) {
	for _, tc := range []struct{ goos, goarch string }{
		{"darwin", "arm64"},
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"linux", "386"},
		{"windows", "amd64"},
	} {
		rep, err := overlay.AuditLinknames(overlay.Config{
			Target:  &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch},
			GoMinor: 27,
		})
		if err != nil {
			t.Fatalf("AuditLinknames(%s/%s): %v", tc.goos, tc.goarch, err)
		}
		if len(rep.MissingCompilerABI) != 0 {
			t.Fatalf("%s/%s: missing compiler ABI symbols: %v", tc.goos, tc.goarch, rep.MissingCompilerABI)
		}
		if len(rep.MissingCoreStdlibPushes) != 0 {
			t.Fatalf("%s/%s: missing core stdlib pushes: %v", tc.goos, tc.goarch, rep.MissingCoreStdlibPushes)
		}
		for _, decl := range []string{"reflectcall", "SetFinalizer", "AddCleanup", "divideError", "overflowError"} {
			if !rep.OverlayDecls[decl] {
				t.Fatalf("%s/%s: missing expected runtime decl %q", tc.goos, tc.goarch, decl)
			}
		}
		pushed := make(map[string]bool, len(rep.OverlayPushes))
		for _, p := range rep.OverlayPushes {
			pushed[p.Target] = true
		}
		for _, tgt := range []string{
			"internal/godebug.setUpdate",
			"syscall.runtimeSetenv",
			"syscall.runtimeUnsetenv",
			"syscall.runtimeClearenv",
		} {
			if !pushed[tgt] {
				t.Fatalf("%s/%s: missing expected push %q", tc.goos, tc.goarch, tgt)
			}
		}
	}
}

// TestFinalizerIndexAudit verifies that finalizer_index.go and finalizer.go
// remain division-free (zero integer '/' or '%'), keep every package global
// under the unmanaged gcFin prefix, and stay excluded on bare-metal stub
// configurations.
func TestFinalizerIndexAudit(t *testing.T) {
	// Bare-metal targets with gc_nogc select finalizer_stub.go only, while
	// bare-metal compact+cooperative selects finalizer.go + finalizer_index.go.
	bmSpec, err := target.Resolve("", "", "cortex-m4")
	if err != nil {
		t.Fatalf("target.Resolve(cortex-m4): %v", err)
	}
	for _, tc := range []struct {
		gc, sched string
		wantStub  bool
	}{
		{"none", "none", true},
		{"none", "cooperative", true},
		{"compact", "cooperative", false},
	} {
		ps, err := overlay.Resolve("runtime", overlay.Config{
			Target:       bmSpec,
			GoMinor:      27,
			Freestanding: true,
			GCProfile:    tc.gc,
			Scheduler:    tc.sched,
		})
		if err != nil {
			t.Fatalf("Resolve(baremetal gc=%s sched=%s): %v", tc.gc, tc.sched, err)
		}
		var names []string
		for _, sf := range ps.Sources {
			names = append(names, sf.Name)
		}
		if tc.wantStub {
			if !slices.Contains(names, "finalizer_stub.go") {
				t.Fatalf("baremetal gc=%s sched=%s: missing finalizer_stub.go", tc.gc, tc.sched)
			}
			for _, forbidden := range []string{"finalizer.go", "finalizer_index.go", "finalizer_drain.go"} {
				if slices.Contains(names, forbidden) {
					t.Fatalf("baremetal gc=%s sched=%s: unexpected %s", tc.gc, tc.sched, forbidden)
				}
			}
		} else {
			if slices.Contains(names, "finalizer_stub.go") {
				t.Fatalf("baremetal gc=%s sched=%s: unexpected finalizer_stub.go", tc.gc, tc.sched)
			}
			for _, want := range []string{"finalizer.go", "finalizer_index.go", "finalizer_drain.go"} {
				if !slices.Contains(names, want) {
					t.Fatalf("baremetal gc=%s sched=%s: missing %s", tc.gc, tc.sched, want)
				}
			}
		}
	}

	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:  &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		GoMinor: 27,
	})
	if err != nil {
		t.Fatalf("Resolve(darwin/arm64): %v", err)
	}
	fset := token.NewFileSet()
	checked := map[string]bool{}
	for _, sf := range ps.Sources {
		if sf.Name != "finalizer.go" && sf.Name != "finalizer_index.go" {
			continue
		}
		checked[sf.Name] = true
		file, perr := parser.ParseFile(fset, sf.Name, sf.Src, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", sf.Name, perr)
		}
		for _, decl := range file.Decls {
			if gd, ok := decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
				for _, sp := range gd.Specs {
					vs, ok := sp.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, name := range vs.Names {
						if len(name.Name) < 5 || name.Name[:5] != "gcFin" {
							t.Errorf("%s: package global %q must start with gcFin to stay excluded from strong GC root scanning", sf.Name, name.Name)
						}
					}
				}
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.BinaryExpr:
				if x.Op == token.QUO || x.Op == token.REM {
					t.Errorf("%s:%d: forbidden integer division/modulo %s in finalizer runtime", sf.Name, fset.Position(x.Pos()).Line, x.Op)
				}
			case *ast.AssignStmt:
				if x.Tok == token.QUO_ASSIGN || x.Tok == token.REM_ASSIGN {
					t.Errorf("%s:%d: forbidden integer division/modulo assignment %s in finalizer runtime", sf.Name, fset.Position(x.Pos()).Line, x.Tok)
				}
			}
			return true
		})
	}
	if !checked["finalizer.go"] || !checked["finalizer_index.go"] {
		t.Fatalf("missing audited files: %v", checked)
	}
}
