package crosscompile

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestESPClangHostDownload(t *testing.T) {
	tests := []struct {
		goos, goarch string
		wantPlatform string
	}{
		{"darwin", "arm64", "aarch64-apple-darwin"},
		{"darwin", "amd64", "x86_64-apple-darwin"},
		{"linux", "arm64", "aarch64-linux-gnu"},
		{"linux", "amd64", "x86_64-linux-gnu"},
		{"windows", "386", "i686-w64-mingw32"},
		{"windows", "amd64", "x86_64-w64-mingw32"},
		{"windows", "arm64", "aarch64-w64-mingw32"},
	}
	for _, test := range tests {
		platform := getESPClangPlatform(test.goos, test.goarch)
		if platform != test.wantPlatform {
			t.Errorf("getESPClangPlatform(%q, %q) = %q, want %q", test.goos, test.goarch, platform, test.wantPlatform)
			continue
		}
		if espClangSHA256[platform] == "" {
			t.Errorf("ESP Clang %s %s has no checksum", espClangVersion, platform)
		}
	}
}

func TestMalformedESPPinsFailBeforeUse(t *testing.T) {
	for name, data := range map[string]string{
		"truncated JSON":     "{",
		"wrong release type": `{"release":22}`,
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("malformed embedded pins must fail before download URLs or checksums are used")
				}
			}()
			mustParseESPPins([]byte(data))
		})
	}
}

func TestESPClangPinsMatchDownloads(t *testing.T) {
	for platform, pin := range espPins.Payloads {
		if pin.Asset != "clang-esp-"+espClangVersion+"-"+platform+".tar.xz" {
			t.Errorf("wrong %s download asset: %s", platform, pin.Asset)
		}
		if len(pin.SHA256) != 64 || espClangSHA256[platform] != pin.SHA256 {
			t.Errorf("missing %s payload checksum", platform)
		}
		if !strings.Contains(espClangCacheDir(platform), espPins.Release+"-"+platform) {
			t.Errorf("wrong %s cache key", platform)
		}
	}
	if len(espPins.Payloads) != 7 {
		t.Fatal("ESP payloads must cover four Unix and three Windows hosts")
	}
}

func TestESPClangCacheSeparatesHosts(t *testing.T) {
	legacy := filepath.Join(cacheDir(), "esp-clang-"+espClangVersion)
	x86 := espClangCacheDir(getESPClangPlatform("windows", "386"))
	x64 := espClangCacheDir(getESPClangPlatform("windows", "amd64"))
	arm64 := espClangCacheDir(getESPClangPlatform("windows", "arm64"))
	if x86 == x64 || x86 == arm64 || x64 == arm64 || x64 == legacy || arm64 == legacy {
		t.Fatalf("ESP payload caches overlap: x64=%q arm64=%q legacy=%q", x64, arm64, legacy)
	}
}

func TestESPClangDoesNotReuseLegacyCache(t *testing.T) {
	writeTestLLGORoot(t, "", "")
	originalCacheRoot, originalBaseURL := cacheRoot, espClangBaseUrl
	root := t.TempDir()
	cacheRoot = func() string { return root }
	server := httptest.NewServer(http.NotFoundHandler())
	espClangBaseUrl = server.URL
	t.Cleanup(func() {
		cacheRoot, espClangBaseUrl = originalCacheRoot, originalBaseURL
		server.Close()
	})
	legacy := filepath.Join(cacheDir(), "esp-clang-"+espClangVersion)
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := getESPClangRoot(true)
	if got != "" || err == nil || !strings.Contains(err.Error(), "404 Not Found") {
		t.Fatalf("getESPClangRoot() = %q, %v; want a fresh download instead of legacy cache %q", got, err, legacy)
	}
}

func TestESPClangRejectsMissingChecksum(t *testing.T) {
	writeTestLLGORoot(t, "", "")
	checksums := espClangSHA256
	espClangSHA256 = nil
	t.Cleanup(func() { espClangSHA256 = checksums })

	root, err := getESPClangRoot(true)
	platform := getESPClangPlatform(runtime.GOOS, runtime.GOARCH)
	if platform == "" {
		if err == nil || !strings.Contains(err.Error(), "is not supported for download") {
			t.Fatalf("unsupported host error = %v", err)
		}
		return
	}
	if root != "" || err == nil || err.Error() != "missing ESP Clang checksum for "+platform {
		t.Fatalf("getESPClangRoot() = %q, %v; want missing checksum error", root, err)
	}
}

func TestOptimizationAndLTOHelpers(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want OptLevel
	}{
		{"0", OptO0}, {"-O1", OptO1}, {"o2", OptO2}, {"O3", OptO3}, {"s", OptOs}, {"-Oz", OptOz},
	} {
		got, err := ParseOptLevel(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ParseOptLevel(%q) = %v, %v; want %v", tc.in, got, err, tc.want)
		}
	}
	if _, err := ParseOptLevel("O9"); err == nil {
		t.Error("ParseOptLevel accepted invalid level")
	}
	for _, tc := range []struct {
		in   string
		want LTOMode
	}{
		{"", LTOOff}, {"off", LTOOff}, {"thin", LTOThin}, {"FULL", LTOFull},
	} {
		got, err := ParseLTOMode(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ParseLTOMode(%q) = %v, %v; want %v", tc.in, got, err, tc.want)
		}
	}
	if _, err := ParseLTOMode("invalid"); err == nil {
		t.Error("ParseLTOMode accepted invalid mode")
	}
	envMap := BuildEnvMap("/opt/llgo")
	if envMap["root"] != "/opt/llgo" || envMap["tmpDir"] == "" {
		t.Fatalf("BuildEnvMap = %v", envMap)
	}
	if got := ExpandTemplate("{root}/bin {}", envMap, "out.elf"); got != "/opt/llgo/bin out.elf" {
		t.Fatalf("ExpandTemplate = %q", got)
	}
}
