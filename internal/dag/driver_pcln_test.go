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
	"github.com/xgo-dev/llgo/internal/objpcln"
	"github.com/xgo-dev/llgo/internal/wasmpack"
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

func TestWasmLinkFinalizeDebugArtifactAndExternalPCLN(t *testing.T) {
	// Minimal Wasm binary with code section, name section, and dummy DWARF.
	var wasm []byte
	wasm = append(wasm, 0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00)
	wasm = append(wasm, 10, 6, 1, 4, 0, 0x41, 0x01, 0x0b)
	nameSub := []byte{1, 0, byte(len("main.main"))}
	nameSub = append(nameSub, "main.main"...)
	nameSec := []byte{1, byte(len(nameSub))}
	nameSec = append(nameSec, nameSub...)
	wasm = wasmpack.AppendCustomSection(wasm, "name", nameSec)
	wasm = wasmpack.AppendCustomSection(wasm, ".debug_info", []byte{1, 2, 3, 4})
	wasm = wasmpack.AppendCustomSection(wasm, ".debug_line", []byte{5, 6, 7, 8})

	dir := t.TempDir()
	wasmPath := filepath.Join(dir, "app.wasm")
	debugPath := wasmDebugSidecarPath(wasmPath)
	pclnPath := wasmPath + ".pclntab"
	pclnJSPath := pclnPath + ".js"

	// 1. External DWARF + external PCLN together.
	if err := os.WriteFile(wasmPath, wasm, 0o644); err != nil {
		t.Fatal(err)
	}
	pclnData, debugData, err := finalizeWasmBinaryOnDisk(
		wasmPath, debugPath, pclnPath, pclnJSPath,
		build.Config{
			DebugArtifact: build.DebugArtifactExternal,
			PCLNMode:      build.PCLNExternal,
			PCLNLoad:      build.PCLNLoadBackground,
		},
		true, false,
	)
	if err != nil {
		t.Fatalf("finalizeWasmBinaryOnDisk(external+pcln): %v", err)
	}
	deployed, err := os.ReadFile(wasmPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := wasmpack.VerifyExternalDebug(deployed, debugData); err != nil {
		t.Fatalf("VerifyExternalDebug: %v", err)
	}
	if _, _, _, err := objpcln.ParseAndVerifyExternalPCLN(pclnData, deployed); err != nil {
		t.Fatalf("objpcln.ParseAndVerifyExternalPCLN: %v", err)
	}
	jsRaw, err := os.ReadFile(pclnJSPath)
	if err != nil || !strings.Contains(string(jsRaw), `LLGO_PCLNTAB_LOAD = "background"`) {
		t.Fatalf("unexpected pclntab js loader: err=%v content=%q", err, string(jsRaw))
	}

	// 2. DebugArtifactNone strips DWARF and cleans up stale sidecars.
	if err := os.WriteFile(wasmPath, wasm, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := finalizeWasmBinaryOnDisk(
		wasmPath, debugPath, pclnPath, pclnJSPath,
		build.Config{
			DebugArtifact: build.DebugArtifactNone,
			PCLNMode:      build.PCLNNone,
		},
		false, false,
	); err != nil {
		t.Fatalf("finalizeWasmBinaryOnDisk(none): %v", err)
	}
	stripped, err := os.ReadFile(wasmPath)
	if err != nil {
		t.Fatal(err)
	}
	if has, _ := wasmpack.HasDWARF(stripped); has {
		t.Fatal("DebugArtifactNone left DWARF sections in wasm")
	}
	for _, stale := range []string{debugPath, pclnPath, pclnJSPath} {
		if _, err := os.Stat(stale); !os.IsNotExist(err) {
			t.Fatalf("expected stale sidecar %s removed, stat err=%v", stale, err)
		}
	}

	// 3. L4 cache hit restores wasm, external debug sidecar, pclntab, and JS loader.
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wasiSpec := &target.Spec{Name: "wasi", GOOS: "wasip1", GOARCH: "wasm", Triple: "wasm32-unknown-wasip1"}
	wasiSpec.Finalize()
	linkKey := sha256.Sum256([]byte("warm-wasm-link"))
	if _, err := dc.PutBytes(linkKey, deployed); err != nil {
		t.Fatal(err)
	}
	if _, err := dc.PutBytes(wasmDebugSidecarKey(linkKey), debugData); err != nil {
		t.Fatal(err)
	}
	if _, err := dc.PutBytes(pclnLinkSidecarKey(linkKey), pclnData); err != nil {
		t.Fatal(err)
	}
	restoreDir := t.TempDir()
	restoreWasm := filepath.Join(restoreDir, "app.wasm")
	relinked, sz, err := linkAndFinalizeArtifact(
		context.Background(), dc, wasiSpec,
		build.Config{
			DebugArtifact: build.DebugArtifactExternal,
			PCLNMode:      build.PCLNExternal,
			PCLNLoad:      build.PCLNLoadRequired,
		},
		nil,
		linker.Config{Output: restoreWasm},
		nil,
		linkKey,
		true,
		nil,
	)
	if err != nil {
		t.Fatalf("Wasm L4 cache hit failed: %v", err)
	}
	if relinked || sz != int64(len(deployed)) {
		t.Fatalf("relinked=%v sz=%d, want false/%d", relinked, sz, len(deployed))
	}
	if _, err := os.Stat(wasmDebugSidecarPath(restoreWasm)); err != nil {
		t.Fatalf("restored debug sidecar missing: %v", err)
	}
	if _, err := os.Stat(restoreWasm + ".pclntab"); err != nil {
		t.Fatalf("restored pclntab missing: %v", err)
	}
	if rawJS, err := os.ReadFile(restoreWasm + ".pclntab.js"); err != nil || !strings.Contains(string(rawJS), `"required"`) {
		t.Fatalf("restored pclntab js loader invalid: err=%v content=%q", err, string(rawJS))
	}
}
