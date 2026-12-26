package directive

import "testing"

func TestFileLineBuiltinsAndRemovedInternalBuiltins(t *testing.T) {
	src := `package c

type Char int8
type Int int32

//go:linkname SRC_FILE llgo.file
var SRC_FILE *Char

//go:linkname SRC_LINE llgo.line
var SRC_LINE Int

//llgo:link ALT_FILE llgo.file
var ALT_FILE *byte

//llgo:link ALT_LINE llgo.line
var ALT_LINE int
`
	for _, scope := range []PackageScope{ScopeUser, ScopeStdPatch, ScopeRuntime} {
		file, fd := parseTestSource(t, src, "linux", "amd64", scope)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			t.Fatalf("scope %v: unexpected diagnostics: %v", scope, ds)
		}
		check := func(name string, wantKind Kind, wantOp BuiltinOp, wantTarget string) {
			t.Helper()
			dirs := fd.ForNode(findDeclNode(t, file, name))
			if len(dirs) != 1 {
				t.Fatalf("scope %v: %s directives = %+v, want 1", scope, name, dirs)
			}
			d := dirs[0]
			if d.Kind != wantKind || d.LinkOrigin != LinkOriginLLGo || d.Builtin != wantOp || d.LinkTarget != wantTarget {
				t.Fatalf("scope %v: %s directive = %+v", scope, name, d)
			}
			if d.IsInternalOnly() || !d.AllowedIn(ScopeUser) {
				t.Fatalf("scope %v: %s must be public", scope, name)
			}
			if !d.Builtin.IsVarBuiltin() || d.Builtin.Prefix() != PrefixLLGo || d.Builtin.IsInternalOnly() {
				t.Fatalf("scope %v: %s builtin flags invalid: op=%v", scope, name, d.Builtin)
			}
		}
		check("SRC_FILE", KindGoLinkname, BuiltinFile, "llgo.file")
		check("SRC_LINE", KindGoLinkname, BuiltinLine, "llgo.line")
		check("ALT_FILE", KindLLGoLink, BuiltinFile, "llgo.file")
		check("ALT_LINE", KindLLGoLink, BuiltinLine, "llgo.line")
	}

	if BuiltinSyscall.IsVarBuiltin() || BuiltinNone.IsVarBuiltin() {
		t.Fatal("non-var builtins must report IsVarBuiltin() == false")
	}

	t.Run("UnknownLLGoVarTargetRejected", func(t *testing.T) {
		badSrc := `package p
//go:linkname BAD llgo.bogus
var BAD *byte
`
		_, fd := parseTestSource(t, badSrc, "linux", "amd64", ScopeUser)
		ds := fd.Diagnostics()
		if len(ds) != 1 || ds[0].Code != "LLGO0106" {
			t.Fatalf("expected single LLGO0106 error, got %v", ds)
		}
	})

	t.Run("RemovedFuncPCBuiltinsRejected", func(t *testing.T) {
		deadSrc := `package rt
//go:linkname a llgointernal.funcAddr
func a(fn any) uintptr

//go:linkname b llgointernal.funcPCABI0
func b(fn any) uintptr
`
		// Runtime & StdPatch emit LLGO0106 for unknown llgointernal.* targets.
		for _, scope := range []PackageScope{ScopeRuntime, ScopeStdPatch} {
			_, fd := parseTestSource(t, deadSrc, "linux", "amd64", scope)
			ds := fd.Diagnostics()
			if len(ds) != 2 {
				t.Fatalf("scope %v: expected 2 LLGO0106 diagnostics, got %v", scope, ds)
			}
			for _, d := range ds {
				if d.Code != "LLGO0106" {
					t.Errorf("scope %v: expected LLGO0106, got %+v", scope, d)
				}
			}
		}

		// User scope preserves LLGO0103 scope restriction diagnostic.
		_, userFD := parseTestSource(t, deadSrc, "linux", "amd64", ScopeUser)
		var saw103, saw106 int
		for _, d := range userFD.Diagnostics() {
			switch d.Code {
			case "LLGO0103":
				saw103++
			case "LLGO0106":
				saw106++
			}
		}
		if saw103 != 2 || saw106 != 2 {
			t.Fatalf("ScopeUser expected 2 LLGO0103 + 2 LLGO0106 diagnostics, got %v", userFD.Diagnostics())
		}
	})
}
