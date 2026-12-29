package directive

import "testing"

func TestCgoImportDynamicUserScopeParity(t *testing.T) {
	// Match Go's cmd/compile (noder.go): 3-argument //go:cgo_import_dynamic with
	// a validated library is permitted in ScopeUser (as used by golang.org/x/sys/unix
	// and golang.org/x/sys/cpu on Darwin/BSD/Solaris), while 1-/2-argument forms,
	// //go:cgo_import_static, and //go:cgo_ldflag remain restricted with LLGO0103.
	src := `package unix

var libc_fdopendir_trampoline_addr uintptr

//go:cgo_import_dynamic libc_fdopendir fdopendir "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic only_local
//go:cgo_import_dynamic local_and_remote remote
//go:cgo_import_static _cgo_static_sym
//go:cgo_ldflag "-lm"
`
	_, fd := parseTestSource(t, src, "darwin", "arm64", ScopeUser)
	if len(fd.Diagnostics()) != 4 {
		t.Fatalf("ScopeUser expected 4 LLGO0103 diagnostics, got %v", fd.Diagnostics())
	}
	for _, d := range fd.Diagnostics() {
		if d.Code != "LLGO0103" {
			t.Fatalf("expected LLGO0103 for restricted //go:cgo_*, got %+v", d)
		}
	}
	if len(fd.All()) != 1 || fd.All()[0].Kind != KindGoCgoImportDyn ||
		fd.All()[0].LocalName != "libc_fdopendir" || fd.All()[0].LinkTarget != "fdopendir" {
		t.Fatalf("expected 3-arg //go:cgo_import_dynamic to parse in ScopeUser, got %+v", fd.All())
	}

	// Unsafe library names and comma-bearing symbol names remain rejected with LLGO0101.
	badSrc := `package unix

//go:cgo_import_dynamic libc_evil evil "-Wl,--evil"
//go:cgo_import_dynamic libc_trav trav "../evil.dylib"
//go:cgo_import_dynamic libc_bad bad,--plugin=x "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_space fn "lib foo.dylib"
`
	_, badFD := parseTestSource(t, badSrc, "darwin", "arm64", ScopeUser)
	if len(badFD.Diagnostics()) != 4 {
		t.Fatalf("expected 4 LLGO0101 diagnostics for unsafe //go:cgo_import_dynamic, got %v", badFD.Diagnostics())
	}
	for _, d := range badFD.Diagnostics() {
		if d.Code != "LLGO0101" {
			t.Fatalf("expected LLGO0101 for unsafe //go:cgo_import_dynamic, got %+v", d)
		}
	}
}
