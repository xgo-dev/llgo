package packages

import (
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestTrimRecursivePatternCrossPlatform(t *testing.T) {
	cases := []struct {
		pat      string
		wantBase string
		wantRec  bool
	}{
		{"...", ".", true},
		{"./...", ".", true},
		{`.\...`, ".", true},
		{"./sub/...", "./sub", true},
		{`.\sub\...`, `.\sub`, true},
		{"/...", "/", true},
		{`\...`, `\`, true},
		{`C:\...`, `C:\`, true},
		{`C:\proj\...`, `C:\proj`, true},
		{"example.com/mod/...", "example.com/mod", true},
		{".", ".", false},
		{"./sub", "./sub", false},
		{`.\sub`, `.\sub`, false},
		{"fmt", "fmt", false},
	}
	for _, tc := range cases {
		gotBase, gotRec := trimRecursivePattern(tc.pat)
		if gotBase != tc.wantBase || gotRec != tc.wantRec {
			t.Errorf("trimRecursivePattern(%q) = (%q, %v), want (%q, %v)",
				tc.pat, gotBase, gotRec, tc.wantBase, tc.wantRec)
		}
	}
}

func TestCrossTargetStdlibLoadGraphPortability(t *testing.T) {
	if runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		t.Skip("host GOROOT unavailable under wasm")
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}
	t.Setenv("GOWORK", "off")
	workDir := t.TempDir()

	targets := []struct {
		goos, goarch string
		wantOSFile   string
		forbidOSFile string
	}{
		{"windows", "amd64", "file_windows.go", "file_unix.go"},
		{"darwin", "arm64", "file_unix.go", "file_windows.go"},
		{"linux", "amd64", "file_unix.go", "file_windows.go"},
	}

	for _, tc := range targets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			g, err := (&Config{
				Dir:         workDir,
				Target:      spec,
				GoToolchain: goTC,
			}).LoadGraph("net/http")
			if err != nil {
				t.Fatalf("LoadGraph(net/http, %s/%s): %v", tc.goos, tc.goarch, err)
			}
			osNode := g.Node("os")
			if osNode == nil {
				t.Fatal("missing os node in net/http graph")
			}
			bases := make([]string, 0, len(osNode.GoFiles))
			for _, f := range osNode.GoFiles {
				bases = append(bases, filepath.Base(f))
			}
			if !slices.Contains(bases, tc.wantOSFile) {
				t.Fatalf("os (%s/%s) missing %s in %v", tc.goos, tc.goarch, tc.wantOSFile, bases)
			}
			if slices.Contains(bases, tc.forbidOSFile) {
				t.Fatalf("os (%s/%s) unexpectedly included %s", tc.goos, tc.goarch, tc.forbidOSFile)
			}
			// Verify all EmbedFiles use canonical forward slashes across platforms.
			for _, node := range g.Nodes {
				for _, ef := range node.EmbedFiles {
					if strings.ContainsRune(ef, '\\') {
						t.Fatalf("node %s has backslash in EmbedFiles entry %q", node.ID, ef)
					}
				}
			}
		})
	}
}
