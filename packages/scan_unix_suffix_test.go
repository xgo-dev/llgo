package packages

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// TestUnixFilenameSuffixNotTreatedAsGOOS verifies Go's go/build rule that
// "_unix" is never an implicit GOOS filename suffix (only "//go:build unix"
// restricts a file to Unix targets), so stdlib files such as
// net/dnsclient_unix.go and os/signal/signal_unix.go are selected on Windows.
func TestUnixFilenameSuffixNotTreatedAsGOOS(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":               "module example.com/unixsuffix\n\ngo 1.24\n",
		"dnsclient_unix.go":    "package unixsuffix\n\nconst FromDNSUnix = 1\n",
		"signal_unix.go":       "//go:build unix || (js && wasm) || wasip1 || windows\n\npackage unixsuffix\n\nconst FromSignalUnix = 2\n",
		"only_unix.go":         "//go:build unix\n\npackage unixsuffix\n\nconst FromOnlyUnix = 3\n",
		"helper_unix_amd64.go": "package unixsuffix\n\nconst FromUnixAmd64 = 4\n",
		"helper_unix_arm64.go": "package unixsuffix\n\nconst FromUnixArm64 = 5\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	cases := []struct {
		goos, goarch string
		want         []string
		forbid       []string
	}{
		{
			goos:   "windows",
			goarch: "amd64",
			want:   []string{"dnsclient_unix.go", "signal_unix.go", "helper_unix_amd64.go"},
			forbid: []string{"only_unix.go", "helper_unix_arm64.go"},
		},
		{
			goos:   "linux",
			goarch: "amd64",
			want:   []string{"dnsclient_unix.go", "signal_unix.go", "only_unix.go", "helper_unix_amd64.go"},
			forbid: []string{"helper_unix_arm64.go"},
		},
		{
			goos:   "darwin",
			goarch: "arm64",
			want:   []string{"dnsclient_unix.go", "signal_unix.go", "only_unix.go", "helper_unix_arm64.go"},
			forbid: []string{"helper_unix_amd64.go"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			bc := newBuildContext(&Config{Dir: dir, Target: spec}, 27)
			sd, err := bc.scanDir(dir, false)
			if err != nil {
				t.Fatalf("scanDir: %v", err)
			}
			bases := make([]string, 0, len(sd.goFiles))
			for _, f := range sd.goFiles {
				bases = append(bases, filepath.Base(f))
			}
			for _, w := range tc.want {
				if !slices.Contains(bases, w) {
					t.Fatalf("%s/%s missing %s in %v", tc.goos, tc.goarch, w, bases)
				}
			}
			for _, f := range tc.forbid {
				if slices.Contains(bases, f) {
					t.Fatalf("%s/%s unexpectedly included %s in %v", tc.goos, tc.goarch, f, bases)
				}
			}
		})
	}
}

// TestWindowsStdlibNetAndSignalIncludeUnixNamedFiles verifies against the host
// GOROOT that GOOS=windows includes net/dnsclient_unix.go and
// os/signal/signal_unix.go while excluding Unix-only os/file_unix.go.
func TestWindowsStdlibNetAndSignalIncludeUnixNamedFiles(t *testing.T) {
	if runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		t.Skip("host GOROOT unavailable under wasm")
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}
	t.Setenv("GOWORK", "off")
	workDir := t.TempDir()
	spec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(windows/amd64): %v", err)
	}
	g, err := (&Config{
		Dir:         workDir,
		Target:      spec,
		GoToolchain: goTC,
	}).LoadGraph("net/http", "os/signal")
	if err != nil {
		t.Fatalf("LoadGraph(net/http, os/signal, windows/amd64): %v", err)
	}

	checkPkg := func(pkg, want, forbid string) {
		t.Helper()
		node := g.Node(pkg)
		if node == nil {
			t.Fatalf("missing %s node", pkg)
		}
		var bases []string
		for _, f := range node.GoFiles {
			bases = append(bases, filepath.Base(f))
		}
		if want != "" && !slices.Contains(bases, want) {
			t.Fatalf("%s (windows/amd64) missing %s in %v", pkg, want, bases)
		}
		if forbid != "" && slices.Contains(bases, forbid) {
			t.Fatalf("%s (windows/amd64) unexpectedly included %s", pkg, forbid)
		}
	}

	checkPkg("net", "dnsclient_unix.go", "")
	checkPkg("os/signal", "signal_unix.go", "")
	checkPkg("os", "file_windows.go", "file_unix.go")
}
