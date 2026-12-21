package build

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llvm"
)

func TestPGOTrainingLinkUsesClangRuntimeTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell driver")
	}
	driver := filepath.Join(t.TempDir(), "clang")
	if err := os.WriteFile(driver, []byte("#!/bin/sh\necho 'clang version "+llvm.Version+"'\nprintf 'Target: %s\\n' \"$1\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	const generic = "x86_64-unknown-linux-gnu"
	const fedora = "x86_64-redhat-linux-gnu"
	for _, tc := range []struct {
		name, cxx, linker, want string
		generate                bool
	}{
		{"default CC", "", "", fedora, true},
		{"CXX links", "x86_64-alpine-linux-musl", "", "x86_64-alpine-linux-musl", true},
		{"explicit linker", "x86_64-alpine-linux-musl", fedora, fedora, true},
		{"other architecture", "", "aarch64-redhat-linux-gnu", generic, true},
		{"other ABI", "", "x86_64-pc-linux-gnux32", generic, true},
		{"profile use", "", "", generic, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			export := crosscompile.Export{CC: driver, CCArgs: []string{fedora}, LDFLAGS: []string{"-target", generic, "-target", "user-target"}}
			if tc.cxx != "" {
				export.CXX, export.CXXArgs = driver, []string{tc.cxx}
			}
			if tc.linker != "" {
				export.Linker, export.LinkerArgs = driver, []string{tc.linker}
			}
			if err := configurePGOClang(commandEnv{}, &export, tc.generate); err != nil {
				t.Fatal(err)
			}
			if want := []string{"-target", tc.want, "-target", "user-target"}; !slices.Equal(export.LDFLAGS, want) {
				t.Fatalf("link flags = %q, want %q", export.LDFLAGS, want)
			}
		})
	}
}
