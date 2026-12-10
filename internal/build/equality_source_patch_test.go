package build

import (
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/env"
)

func TestEqualitySourcePatchReusedConfig(t *testing.T) {
	const pkg = "internal/bytealg"
	for _, arch := range []string{"386", "amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "src", "internal", "bytealg")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			name := "equal_" + arch + ".s"
			path := filepath.Join(dir, name)
			asm, err := os.ReadFile(filepath.Join(runtime.GOROOT(), "src", "internal", "bytealg", name))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, asm, 0600); err != nil {
				t.Fatal(err)
			}
			ctx := sourcePatchBuildContext{goos: "linux", goarch: arch, goversion: runtime.Version()}
			apply := func(overlay map[string][]byte) (bool, map[string][]byte, []string, error) {
				return applySourcePatchForPkg(overlay, nil, env.LLGoRuntimeDir(), root, pkg, ctx)
			}
			changed, overlay, files, err := apply(nil)
			if err != nil || !changed || len(files) != 1 ||
				string(overlay[path]) != "// replaced by LLGo source patch\n" {
				t.Fatalf("equality source patch = changed %t, files %v, error %v", changed, files, err)
			}
			generated := filepath.Join(dir, "z_llgo_patch_"+filepath.Base(files[0]))
			if len(overlay[generated]) == 0 {
				t.Fatal("missing generated equality source", generated)
			}
			if changed, _, _, err := apply(overlay); err != nil || !changed {
				t.Fatalf("reuse generated view = changed %t, error %v", changed, err)
			}
			missingOwner := maps.Clone(overlay)
			delete(missingOwner, generated)
			if _, _, _, err := apply(missingOwner); err == nil || !strings.Contains(err.Error(), "lacks its generated Go owner") {
				t.Fatalf("missing generated owner = %v", err)
			}
			if err := os.WriteFile(path, append(asm, []byte("\nTEXT runtime·memequal(SB), NOSPLIT, $0-0\nRET\n")...), 0600); err != nil {
				t.Fatal(err)
			}
			if _, _, _, err := apply(overlay); err == nil || !strings.Contains(err.Error(), "duplicate public equality assembly entry") {
				t.Fatalf("reused config accepted changed physical assembly: %v", err)
			}
		})
	}
}
