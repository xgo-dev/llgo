package crosscompile

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func bundledESPFixture(t *testing.T) (bundle, cached string, requests *atomic.Int32) {
	t.Helper()
	root := writeTestLLGORoot(t, "", "")
	platform := getESPClangPlatform(runtime.GOOS, runtime.GOARCH)
	if platform == "" {
		t.Skip("no ESP toolchain for this host")
	}
	if err := os.MkdirAll(filepath.Join(root, "LICENSES"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "LICENSES", espClangLicenseFile), []byte("LLVM license"), 0o644); err != nil {
		t.Fatal(err)
	}
	archive := createTestTarXz(t, map[string]string{"esp-clang/bin/clang": "bundled compiler"})
	content, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	bundle = filepath.Join(root, "crosscompile", espPins.Payloads[platform].Asset)
	if err := os.MkdirAll(filepath.Dir(bundle), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundle, content, 0o644); err != nil {
		t.Fatal(err)
	}
	checksum, err := fileSHA256(bundle)
	if err != nil {
		t.Fatal(err)
	}
	oldCache, oldURL, oldChecksums := cacheRoot, espClangBaseUrl, espClangSHA256
	cache := t.TempDir()
	cacheRoot = func() string { return cache }
	espClangSHA256 = maps.Clone(espClangSHA256)
	espClangSHA256[platform] = checksum
	requests = new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "ESP network downloads forbidden", http.StatusForbidden)
	}))
	espClangBaseUrl = server.URL
	t.Cleanup(func() {
		cacheRoot, espClangBaseUrl, espClangSHA256 = oldCache, oldURL, oldChecksums
		server.Close()
	})
	return bundle, espClangCacheDir(platform), requests
}

func TestShouldUseESPClangPolicy(t *testing.T) {
	nativeLinux, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	xtensaSpec := &target.Spec{Name: "esp32", GOOS: "none", GOARCH: "xtensa", Triple: "xtensa-esp32-elf"}
	xtensaSpec.Finalize()
	cortexSpec, ok := target.BuiltinPreset("thumbv6m-none-eabi")
	if !ok {
		t.Fatal("missing builtin preset thumbv6m-none-eabi")
	}

	tests := []struct {
		name   string
		spec   *target.Spec
		policy ESPClangPolicy
		want   bool
	}{
		{"native default", nativeLinux, ESPClangPolicy{}, false},
		{"native forced", nativeLinux, ESPClangPolicy{ForceEspClang: true}, true},
		{"native named target", nativeLinux, ESPClangPolicy{NamedTarget: true}, true},
		{"wasm default", wasmSpec, ESPClangPolicy{}, false},
		{"wasm forced still false", wasmSpec, ESPClangPolicy{ForceEspClang: true, NamedTarget: true}, false},
		{"xtensa automatic", xtensaSpec, ESPClangPolicy{}, true},
		{"baremetal cortex automatic", cortexSpec, ESPClangPolicy{}, true},
		{"nil spec default", nil, ESPClangPolicy{}, false},
		{"nil spec forced", nil, ESPClangPolicy{ForceEspClang: true}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShouldUseESPClang(tc.spec, tc.policy); got != tc.want {
				t.Fatalf("ShouldUseESPClang() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResolveESPClangWithExplicitEnvConfig(t *testing.T) {
	root := safeTempDir(t)
	fakeClang := writeFakeESPClangFixture(t, root)
	cfg := EnvConfig{LLGORoot: root, CacheDir: t.TempDir()}

	nativeLinux, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ResolveESPClang(cfg, wasmSpec, ESPClangPolicy{ForceEspClang: true}); err != nil || got != "" {
		t.Fatalf("Wasm ResolveESPClang = %q, %v; want empty", got, err)
	}
	if got, err := ResolveESPClang(cfg, nativeLinux, ESPClangPolicy{ForceEspClang: true}); err != nil || got != fakeClang {
		t.Fatalf("forced ResolveESPClang = %q, %v; want %q", got, err, fakeClang)
	}
}

func TestBundledESPClangInstallsWithoutNetwork(t *testing.T) {
	bundle, cached, requests := bundledESPFixture(t)
	if root, err := getESPClangRoot(false); err != nil || root != "" {
		t.Fatalf("native compiler selection = %q, %v", root, err)
	}
	root, err := getESPClangRoot(true)
	if err != nil || root != cached {
		t.Fatalf("bundled toolchain = %q, %v; want %q", root, err, cached)
	}
	for name, expected := range map[string]string{"bin/clang": "bundled compiler", "LICENSE-LLVM.txt": "LLVM license"} {
		content, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(content) != expected {
			t.Fatalf("installed %s = %q, %v", name, content, err)
		}
	}
	if err := os.Remove(bundle); err != nil {
		t.Fatal(err)
	}
	if again, err := getESPClangRoot(true); err != nil || again != cached {
		t.Fatalf("cached toolchain = %q, %v", again, err)
	}
	if requests.Load() != 0 {
		t.Fatal("bundled installation attempted an ESP network download")
	}
}

func TestCorruptBundledESPClangDoesNotFallBackToDownload(t *testing.T) {
	_, cached, requests := bundledESPFixture(t)
	platform := getESPClangPlatform(runtime.GOOS, runtime.GOARCH)
	espClangSHA256[platform] = strings.Repeat("0", 64)
	root, err := getESPClangRoot(true)
	if root != "" || err == nil || !strings.Contains(err.Error(), "bundled ESP Clang checksum mismatch") {
		t.Fatalf("corrupt bundle = %q, %v", root, err)
	}
	for _, p := range []string{cached, cached + ".extract"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("partial installation remains at %s: %v", p, err)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("a corrupt local archive must fail without a network fallback")
	}
}

func TestBundledESPClangInstallFailures(t *testing.T) {
	for _, scenario := range []string{"missing archive", "invalid archive", "missing license"} {
		t.Run(scenario, func(t *testing.T) {
			bundle, cached, requests := bundledESPFixture(t)
			want := "read bundled ESP Clang archive"
			switch scenario {
			case "missing archive":
				if err := os.Remove(bundle); err != nil {
					t.Fatal(err)
				}
			case "invalid archive":
				if err := os.WriteFile(bundle, []byte("invalid archive"), 0o644); err != nil {
					t.Fatal(err)
				}
				want = "extract bundled ESP Clang archive"
			case "missing license":
				if err := os.Remove(filepath.Join(os.Getenv("LLGO_ROOT"), "LICENSES", espClangLicenseFile)); err != nil {
					t.Fatal(err)
				}
				want = "read ESP Clang license"
			}
			checksum, _ := fileSHA256(bundle)
			err := checkInstallESPClangArchive(bundle, checksum, cached)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("installation error = %v; want %q", err, want)
			}
			for _, p := range []string{cached, cached + ".extract"} {
				if _, err := os.Stat(p); !os.IsNotExist(err) {
					t.Fatalf("partial installation remains at %s: %v", p, err)
				}
			}
			if requests.Load() != 0 {
				t.Fatal("local installation used the network")
			}
		})
	}
}

func TestESPClangRejectsMissingAsset(t *testing.T) {
	writeTestLLGORoot(t, "", "")
	platform := getESPClangPlatform(runtime.GOOS, runtime.GOARCH)
	if platform == "" {
		t.Skip("no ESP toolchain for this host")
	}
	original := espPins.Payloads
	espPins.Payloads = maps.Clone(original)
	delete(espPins.Payloads, platform)
	t.Cleanup(func() { espPins.Payloads = original })
	root, err := getESPClangRoot(true)
	if root != "" || err == nil || err.Error() != "missing ESP Clang asset for "+platform {
		t.Fatalf("missing asset = %q, %v", root, err)
	}
}

func TestHollowCachedESPClangReinstalls(t *testing.T) {
	_, cached, requests := bundledESPFixture(t)
	binDir := filepath.Join(cached, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Simulate a cache directory shredded by external file pruning: directory
	// still exists, but bin/clang is a dangling symlink (or missing).
	if runtime.GOOS != "windows" {
		if err := os.Symlink("clang-23", filepath.Join(binDir, "clang")); err != nil {
			t.Fatal(err)
		}
	}
	root, err := getESPClangRoot(true)
	if err != nil || root != cached {
		t.Fatalf("self-healed toolchain = %q, %v; want %q", root, err, cached)
	}
	content, err := os.ReadFile(filepath.Join(root, "bin", "clang"))
	if err != nil || string(content) != "bundled compiler" {
		t.Fatalf("reinstalled bin/clang = %q, %v", content, err)
	}
	if requests.Load() != 0 {
		t.Fatal("self-heal attempted an ESP network download instead of bundled archive")
	}
}
