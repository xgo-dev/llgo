package dag

import "testing"

func TestFindFallbackLinkerLinuxAndWindows(t *testing.T) {
	isFile := func(files map[string]bool) func(string) bool {
		return func(p string) bool { return files[p] }
	}
	noLook := func(string) (string, error) { return "", nil }

	gotLinux := findFallbackLinkerWith(
		"/usr/lib/llvm-23/bin/clang",
		[]string{"ld.lld"},
		isFile(map[string]bool{"/usr/lib/llvm-23/bin/ld.lld": true}),
		noLook,
	)
	if gotLinux != "/usr/lib/llvm-23/bin/ld.lld" {
		t.Fatalf("linux sibling ld.lld = %q, want /usr/lib/llvm-23/bin/ld.lld", gotLinux)
	}

	gotLinuxPath := findFallbackLinkerWith(
		"/usr/bin/clang",
		[]string{"ld.lld"},
		isFile(nil),
		func(name string) (string, error) {
			if name == "ld.lld" {
				return "/opt/llvm/bin/ld.lld", nil
			}
			return "", nil
		},
	)
	if gotLinuxPath != "/opt/llvm/bin/ld.lld" {
		t.Fatalf("linux PATH ld.lld = %q, want /opt/llvm/bin/ld.lld", gotLinuxPath)
	}

	gotWin := findWindowsFallbackLinkerWith(
		`C:\Program Files\LLVM\bin\clang.exe`,
		isFile(map[string]bool{`C:\Program Files\LLVM\bin\lld-link.exe`: true}),
		noLook,
	)
	if gotWin != `C:\Program Files\LLVM\bin\lld-link.exe` {
		t.Fatalf("windows sibling lld-link = %q, want C:\\Program Files\\LLVM\\bin\\lld-link.exe", gotWin)
	}
}
