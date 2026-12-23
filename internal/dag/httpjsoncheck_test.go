package dag_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestHTTPJSONCheckFixture verifies the executable Phase 0 warm-edit + recover
// baseline fixture under stock Go: editing `const buildRev = 1` -> `2` must
// produce distinct serialized JSON Rev outputs from the invoked handler AND
// exercise panic/recover end-to-end.
func TestHTTPJSONCheckFixture(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("subprocess go run unavailable under wasm")
	}

	srcBytes, err := os.ReadFile(filepath.Join("testdata", "httpjsoncheck", "main.go"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	src1 := string(srcBytes)
	if !strings.Contains(src1, "const buildRev = 1") {
		t.Fatal("fixture missing expected `const buildRev = 1` anchor")
	}
	src2 := strings.Replace(src1, "const buildRev = 1", "const buildRev = 2", 1)

	runFixture := func(src string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/httpjsoncheck\n\ngo 1.24\n"), 0o644); err != nil {
			t.Fatalf("write go.mod: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o644); err != nil {
			t.Fatalf("write main.go: %v", err)
		}
		cmd := exec.Command("go", "run", ".")
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go run fixture failed: %v\n%s", err, out)
		}
		return strings.TrimSpace(string(out))
	}

	out1 := runFixture(src1)
	want1 := "200 {\"ok\":true,\"path\":\"/health\",\"rev\":1}\n500 {\"ok\":false,\"recovered\":\"boom\",\"rev\":1}"
	if out1 != want1 {
		t.Fatalf("Rev=1 output mismatch:\ngot:\n%s\nwant:\n%s", out1, want1)
	}

	out2 := runFixture(src2)
	want2 := "200 {\"ok\":true,\"path\":\"/health\",\"rev\":2}\n500 {\"ok\":false,\"recovered\":\"boom\",\"rev\":2}"
	if out2 != want2 {
		t.Fatalf("Rev=2 output mismatch:\ngot:\n%s\nwant:\n%s", out2, want2)
	}
}
