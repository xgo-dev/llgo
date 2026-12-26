package dag

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/target"
)

func TestPCLNCopyCachedObjectAliasAbortsOnMissingUnit(t *testing.T) {
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	cguKey := sha256.Sum256([]byte("cgu-obj"))
	preKey := sha256.Sum256([]byte("pre-obj"))
	ref, err := putCachedObjectRef(dc, cguKey, []byte("obj-bytes"), []byte("unit-bytes"), true)
	if err != nil {
		t.Fatalf("putCachedObjectRef: %v", err)
	}

	// Remove the companion PCLN unit file to simulate eviction/read error.
	if err := os.Remove(ref.PCLNPath); err != nil {
		t.Fatalf("remove unit: %v", err)
	}
	if ok := copyCachedObjectAlias(dc, preKey, ref, true); ok {
		t.Fatal("copyCachedObjectAlias succeeded despite unreadable PCLN unit")
	}
	if _, hit := getCachedObjectRef(dc, preKey, true); hit {
		t.Fatal("preKey must not be populated after PCLN unit read failure")
	}
	if dc.Has(pclnUnitKey(preKey)) {
		t.Fatal("empty PCLN unit must not be cached under preKey on read error")
	}
}

func TestPCLNCodegenDigestIgnoresPCLNLoadPolicy(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	baseCfg := build.Config{Mode: build.ModeExe, OptLevel: build.OptO2, PCLNMode: build.PCLNExternal}
	dLazy := computeCodegenConfigDigest(spec, baseCfg, "precise", coro.ModeStackless)

	reqCfg := baseCfg
	reqCfg.PCLNLoad = build.PCLNLoadRequired
	dReq := computeCodegenConfigDigest(spec, reqCfg, "precise", coro.ModeStackless)

	if dLazy != dReq {
		t.Fatal("computeCodegenConfigDigest must not depend on PCLNLoad")
	}
	linkBase := sha256.Sum256([]byte("link-plan"))
	if derivePCLNLinkConfig(linkBase, build.PCLNExternal, build.PCLNLoadLazy) ==
		derivePCLNLinkConfig(linkBase, build.PCLNExternal, build.PCLNLoadRequired) {
		t.Fatal("derivePCLNLinkConfig must distinguish PCLNLoad policies")
	}
}

func TestPCLNLinkCacheHitSkipsReadingUnitFiles(t *testing.T) {
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	linkKey := sha256.Sum256([]byte("warm-external-link"))
	wantBin := []byte("cached-binary-payload")
	wantSidecar := []byte("cached-sidecar-payload")
	if _, err := dc.PutBytes(linkKey, wantBin); err != nil {
		t.Fatal(err)
	}
	if _, err := dc.PutBytes(pclnLinkSidecarKey(linkKey), wantSidecar); err != nil {
		t.Fatal(err)
	}

	outDir := t.TempDir()
	outPath := filepath.Join(outDir, "app")
	// Deliberately pass a non-existent PCLNPath: an L4 cache hit must restore
	// both artifacts without touching any unit file on disk.
	missingRef := ArtifactRef{
		PCLNPath:   filepath.Join(outDir, "does-not-exist.pcln"),
		PCLNDigest: sha256.Sum256([]byte("unit-digest")),
	}
	if got := collectExternalPCLNDigests([]ArtifactRef{missingRef}); len(got) != 1 || got[0] != missingRef.PCLNDigest {
		t.Fatalf("collectExternalPCLNDigests = %x, want %x", got, missingRef.PCLNDigest)
	}

	relinked, sz, err := linkAndFinalizeArtifact(
		context.Background(), dc, spec,
		build.Config{PCLNMode: build.PCLNExternal},
		nil,
		linker.Config{Output: outPath},
		nil,
		linkKey,
		true,
		[]ArtifactRef{missingRef},
	)
	if err != nil {
		t.Fatalf("linkAndFinalizeArtifact L4 hit failed: %v", err)
	}
	if relinked || sz != int64(len(wantBin)) {
		t.Fatalf("relinked=%v sz=%d, want false/%d", relinked, sz, len(wantBin))
	}
	gotBin, err := os.ReadFile(outPath)
	if err != nil || string(gotBin) != string(wantBin) {
		t.Fatalf("restored binary = (%q, %v)", gotBin, err)
	}
	gotSide, err := os.ReadFile(outPath + ".pclntab")
	if err != nil || string(gotSide) != string(wantSidecar) {
		t.Fatalf("restored sidecar = (%q, %v)", gotSide, err)
	}
}

func TestPCLNLinkRejectsLTOAndEnsureLinuxBuildID(t *testing.T) {
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	_, _, err = linkAndFinalizeArtifact(
		context.Background(), dc, linuxSpec,
		build.Config{PCLNMode: build.PCLNExternal},
		nil,
		linker.Config{Output: filepath.Join(t.TempDir(), "app"), LTOMode: linker.LTOThin},
		nil,
		[32]byte{},
		false,
		nil,
	)
	if err == nil || !strings.Contains(err.Error(), "-lto=thin") {
		t.Fatalf("expected LTO rejection error, got %v", err)
	}

	flags := ensureLinuxExternalBuildIDFlag(linuxSpec, build.PCLNExternal, nil)
	if !slices.Contains(flags, "-Wl,--build-id=sha1") {
		t.Fatalf("expected -Wl,--build-id=sha1 in %v", flags)
	}
	preserved := ensureLinuxExternalBuildIDFlag(linuxSpec, build.PCLNExternal, []string{"-Wl,--build-id=none"})
	if slices.Contains(preserved, "-Wl,--build-id=sha1") {
		t.Fatalf("must preserve explicit --build-id flag, got %v", preserved)
	}
}
