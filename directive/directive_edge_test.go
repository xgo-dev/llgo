package directive

import (
	"go/parser"
	"go/token"
	"slices"
	"testing"
)

func TestEdgeCasePlacementAndNilInputs(t *testing.T) {
	// Nil file and nil fset must never panic.
	if fd := ParseFile(nil, nil, "linux", "amd64", ScopeUser); fd == nil || len(fd.All()) != 0 || fd.HasCgo() {
		t.Fatalf("ParseFile(nil, nil, ...) unexpected result: %+v", fd)
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "edge.go", "package edge\n//llgo:cdecl\ntype F func()\n", parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if fd := ParseFile(nil, file, "linux", "amd64", ScopeUser); len(fd.All()) != 1 || len(fd.Diagnostics()) != 0 {
		t.Fatalf("ParseFile with nil fset failed: all=%+v diags=%+v", fd.All(), fd.Diagnostics())
	}

	negCases := []struct {
		name  string
		scope PackageScope
		src   string
	}{
		{"cdecl_detached", ScopeUser, "package p\n//llgo:cdecl\n\ntype F func()\n"},
		{"cdecl_in_group", ScopeUser, "package p\ntype (\n//llgo:cdecl\nF func()\n)\n"},
		{"cdecl_with_arg", ScopeUser, "package p\n//llgo:cdecl extra\ntype F func()\n"},
		{"link_missing_target", ScopeUser, "package p\n//llgo:link foo\nfunc foo() {}\n"},
		{"link_inside_func", ScopeUser, "package p\nfunc f() {\n//llgo:link f C.f\n}\n"},
		{"linkname_inside_func", ScopeUser, "package p\nfunc f() {\n//go:linkname f C.f\n}\n"},
		{"tls_inside_func", ScopeRuntime, "package p\nfunc f() {\n//llgointernal:tls\nvar x int\n_ = x\n}\n"},
		{"tls_multi_var", ScopeRuntime, "package p\n//llgointernal:tls\nvar a, b int\n"},
		{"tls_on_const", ScopeRuntime, "package p\n//llgointernal:tls\nconst x = 1\n"},
		{"export_on_method", ScopeUser, "package p\ntype T struct{}\n//export M\nfunc (T) M() {}\n"},
		{"wasmexport_on_method", ScopeUser, "package p\ntype T struct{}\n//go:wasmexport M\nfunc (T) M() {}\n"},
		{"wasmimport_on_method", ScopeUser, "package p\ntype T struct{}\n//go:wasmimport mod M\nfunc (T) M()\n"},
		{"cgo_import_dyn_bad_lib", ScopeStdPatch, "package p\n//go:cgo_import_dynamic foo foo \"-Wl,--evil\"\n"},
		{"cgo_rename_dot", ScopeUser, "package p\nimport . \"C\"\n"},
		{"cgo_rename_ident", ScopeUser, "package p\nimport C \"C\"\n"},
		{"cgo_rename_blank", ScopeUser, "package p\nimport _ \"C\"\n"},
		{"wasmimport_missing_arg", ScopeUser, "package p\n//go:wasmimport onlymod\nfunc f()\n"},
		{"wasmexport_missing_arg", ScopeUser, "package p\n//go:wasmexport\nfunc f() {}\n"},
		{"embed_empty", ScopeUser, "package p\n//go:embed\nvar s string\n"},
		{"embed_unterminated_quote", ScopeUser, "package p\n//go:embed \"unterminated\nvar s string\n"},
		{"cgo_noescape_bad_args", ScopeUser, "package p\n// #cgo noescape a b\nimport \"C\"\n"},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			_, fd := parseTestSource(t, tc.src, "linux", "amd64", tc.scope)
			if len(fd.Diagnostics()) == 0 {
				t.Fatalf("%s: expected error diagnostic, got none", tc.name)
			}
		})
	}

	// Verify #cgo FFLAGS are preserved (not silently discarded), dot-import "C" is
	// never misclassified as flag-only, and go1.x release tags track the toolchain.
	t.Run("cgo_fflags_and_release_tags", func(t *testing.T) {
		src := `package p

// #cgo go1.21 FFLAGS: -O2
// #cgo go1.999 FFLAGS: -DFUTURE
import "C"
`
		_, fd := parseTestSource(t, src, "linux", "amd64", ScopeUser)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			t.Fatalf("unexpected diagnostics: %v", ds)
		}
		if got := fd.CgoFlags().FFLAGS; !slices.Equal(got, []string{"-O2"}) {
			t.Fatalf("FFLAGS = %v, want [-O2]", got)
		}
	})

	t.Run("dot_import_c_not_flag_only", func(t *testing.T) {
		_, fd := parseTestSource(t, "package p\nimport . \"C\"\n", "linux", "amd64", ScopeUser)
		if fd.CgoFlags().IsFlagOnly() {
			t.Fatal("import . \"C\" must not be misclassified as IsFlagOnly() == true")
		}
	})

	t.Run("goroot_compat_detached_go_pragma_and_trailing_quote", func(t *testing.T) {
		// //go:noinline separated by a blank line binds to the following func (matching cmd/compile).
		src := `package p

//go:noinline

func detached() {}

//go:cgo_import_dynamic libc_write write "/usr/lib/libSystem.B.dylib""
`
		_, fd := parseTestSource(t, src, "darwin", "arm64", ScopeStdPatch)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			t.Fatalf("expected zero diagnostics for GOROOT-compatible blank-line pragma and trailing quote, got %v", ds)
		}
		var foundNoInline, foundDyn int
		for _, d := range fd.All() {
			if d.Kind == KindGoNoInline {
				foundNoInline++
				if d.LocalName != "detached" || d.Target == nil {
					t.Fatalf("expected blank-line //go:noinline to bind to detached, got %+v", d)
				}
			}
			if d.Kind == KindGoCgoImportDyn {
				foundDyn++
				if d.LocalName != "libc_write" || d.LinkTarget != "write" {
					t.Fatalf("unexpected cgo_import_dynamic directive: %+v", d)
				}
			}
		}
		if foundNoInline != 1 {
			t.Fatalf("expected blank-line //go:noinline to bind to detached, got %d", foundNoInline)
		}
		if foundDyn != 1 {
			t.Fatalf("expected 1 cgo_import_dynamic directive, got %d", foundDyn)
		}

		// Attaching //go:noinline directly to a non-func declaration still emits LLGO0102.
		_, fdErr := parseTestSource(t, "package p\n//go:noinline\nvar x int\n", "darwin", "arm64", ScopeUser)
		if ds := fdErr.Diagnostics(); len(ds) != 1 || ds[0].Code != "LLGO0102" {
			t.Fatalf("expected LLGO0102 for //go:noinline attached to var, got %v", ds)
		}
	})
}
