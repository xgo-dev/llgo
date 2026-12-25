package dag

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/packages"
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
	if kTrim != kTrimOtherDir {
		t.Fatal("trimmed L2 cache keys must be dir-independent for same PkgPath")
	}
}
