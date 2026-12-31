package dag

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestBuildNodeTrimPathAndL2CacheKey(t *testing.T) {
	if got := buildNodeTrimPath(false, &packages.GraphNode{Dir: "/tmp/p", PkgPath: "example.com/p"}, nil); got != "" {
		t.Fatalf("trimPath=false returned %q, want empty", got)
	}

	root := t.TempDir()
	realDir := filepath.Join(root, "real")
	linkDir := filepath.Join(root, "link")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	gorootReal := filepath.Join(root, "goroot_real")
	if err := os.MkdirAll(filepath.Join(gorootReal, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	gorootLink := filepath.Join(root, "goroot_link")
	if err := os.Symlink(gorootReal, gorootLink); err != nil {
		t.Fatal(err)
	}

	got := buildNodeTrimPath(true,
		&packages.GraphNode{Dir: linkDir, PkgPath: "command-line-arguments"},
		&toolchain.GoToolchain{GOROOT: gorootLink},
	)
	if !strings.Contains(got, linkDir+"=>") || !strings.Contains(got, "src=>") {
		t.Fatalf("unexpected trimpath rules: %q", got)
	}
	// Empty/dot prefix must be ignored.
	if gotDot := buildNodeTrimPath(true, &packages.GraphNode{Dir: ".", PkgPath: "p"}, nil); gotDot != "" {
		t.Fatalf("dot dir trimpath = %q, want empty", gotDot)
	}

	// Driver.buildNodeTrimPath must memoize EvalSymlinks per directory (including GOROOT/src).
	var drv Driver
	gotCached1 := drv.buildNodeTrimPath(true,
		&packages.GraphNode{Dir: linkDir, PkgPath: "example.com/p"},
		&toolchain.GoToolchain{GOROOT: gorootLink},
	)
	gotCached2 := drv.buildNodeTrimPath(true,
		&packages.GraphNode{Dir: linkDir, PkgPath: "example.com/p"},
		&toolchain.GoToolchain{GOROOT: gorootLink},
	)
	if gotCached1 != gotCached2 || !strings.Contains(gotCached1, linkDir+"=>example.com/p") {
		t.Fatalf("cached trimpath mismatch: %q vs %q", gotCached1, gotCached2)
	}
	if _, ok := drv.evalCache.Load(filepath.Clean(filepath.Join(gorootLink, "src"))); !ok {
		t.Fatal("expected GOROOT/src symlink resolution to be cached on Driver")
	}
	if _, ok := drv.evalCache.Load(filepath.Clean(linkDir)); !ok {
		t.Fatal("expected node.Dir symlink resolution to be cached on Driver")
	}

	// clangFilePrefixMapFlags must emit -ffile-prefix-map for workDir and cachedDirs.
	if flags := drv.clangFilePrefixMapFlags(false, "example.com/p", realDir, linkDir); len(flags) != 0 {
		t.Fatalf("trimPath=false clang prefix flags = %v, want empty", flags)
	}
	flags := drv.clangFilePrefixMapFlags(true, "example.com/p", realDir, linkDir)
	joined := strings.Join(flags, " ")
	if !strings.Contains(joined, "-ffile-prefix-map="+filepath.Clean(realDir)+"=example.com/p") ||
		!strings.Contains(joined, "-ffile-prefix-map="+filepath.Clean(linkDir)+"=example.com/p") {
		t.Fatalf("unexpected clang prefix flags: %v", flags)
	}

	var srcDigest [32]byte
	srcDigest[0] = 7
	var depHash [32]byte
	depHash[0] = 9
	kTrim := computeL2CacheKey(srcDigest, [][32]byte{depHash}, true, "example.com/p", "/a/p")
	kNoTrim := computeL2CacheKey(srcDigest, [][32]byte{depHash}, false, "example.com/p", "/a/p")
	kOtherDir := computeL2CacheKey(srcDigest, [][32]byte{depHash}, false, "example.com/p", "/b/p")
	kTrimOtherDir := computeL2CacheKey(srcDigest, [][32]byte{depHash}, true, "example.com/p", "/b/p")
	if kTrim == kNoTrim {
		t.Fatal("trimmed and untrimmed L2 cache keys must differ")
	}
	if kNoTrim == kOtherDir {
		t.Fatal("untrimmed L2 cache keys must depend on nodeDir")
	}
	if kTrim == kTrimOtherDir {
		t.Fatal("trimmed L2 cache keys must still depend on nodeDir to avoid cross-checkout cgoMeta.pkgDir and relative //line collisions")
	}

	// computeCodegenConfigDigest must distinguish TrimPath so runtime unit cache invalidates.
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	dNoTrim := computeCodegenConfigDigest(spec, build.Config{TrimPath: false}, "precise", coro.ModeStackless)
	dTrim := computeCodegenConfigDigest(spec, build.Config{TrimPath: true}, "precise", coro.ModeStackless)
	if dNoTrim == dTrim {
		t.Fatal("computeCodegenConfigDigest must distinguish cfg.TrimPath")
	}

	specLarge := *spec
	specLarge.CodeModel = "large"
	dLarge := computeCodegenConfigDigest(&specLarge, build.Config{TrimPath: false}, "precise", coro.ModeStackless)
	if dNoTrim == dLarge {
		t.Fatal("computeCodegenConfigDigest must distinguish spec.CodeModel")
	}
}
