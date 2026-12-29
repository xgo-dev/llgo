package arch_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestModuleTestPackagesGoListHygiene verifies that standard `go list` under
// test/ succeeds both with and without `-tags llgo` under both CGO_ENABLED=1
// and CGO_ENABLED=0. Any unguarded .c source file in a non-cgo package causes
// `go list` (and chore/ci_compat_std.sh package discovery) to fail with
// "C source files not allowed when not using cgo or SWIG".
func TestModuleTestPackagesGoListHygiene(t *testing.T) {
	t.Parallel()
	testDir, err := filepath.Abs(filepath.Join("..", "test"))
	if err != nil {
		t.Fatalf("resolve test dir: %v", err)
	}

	cases := []struct {
		name string
		cgo  string
		args []string
	}{
		{name: "go_default_cgo1", cgo: "1", args: []string{"list", "./go/..."}},
		{name: "go_llgo_cgo1", cgo: "1", args: []string{"list", "-tags", "llgo", "./go/..."}},
		{name: "std_llgo_cgo1", cgo: "1", args: []string{"list", "-tags", "llgo", "./std/..."}},
		{name: "go_default_cgo0", cgo: "0", args: []string{"list", "./go/..."}},
		{name: "go_llgo_cgo0", cgo: "0", args: []string{"list", "-tags", "llgo", "./go/..."}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command("go", tc.args...)
			cmd.Dir = testDir
			env := make([]string, 0, len(os.Environ())+2)
			for _, kv := range os.Environ() {
				if strings.HasPrefix(kv, "CGO_ENABLED=") || strings.HasPrefix(kv, "GOWORK=") {
					continue
				}
				env = append(env, kv)
			}
			env = append(env, "CGO_ENABLED="+tc.cgo, "GOWORK=off")
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("go %s (CGO_ENABLED=%s) in test/ failed: %v\n%s",
					strings.Join(tc.args, " "), tc.cgo, err, string(out))
			}
			if strings.TrimSpace(string(out)) == "" {
				t.Fatalf("go %s (CGO_ENABLED=%s) discovered zero packages",
					strings.Join(tc.args, " "), tc.cgo)
			}
		})
	}
}
