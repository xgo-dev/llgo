package crosscompile

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func writeMacOSSDK(t *testing.T, path, version string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if version != "" {
		if err := os.WriteFile(filepath.Join(path, "SDKSettings.json"), []byte(`{"Version":"`+version+`"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestSelectMacOSSDK(t *testing.T) {
	root := t.TempDir()
	old := writeMacOSSDK(t, filepath.Join(root, "MacOSX26.9.sdk"), "26.9")
	latest := writeMacOSSDK(t, filepath.Join(root, "MacOSX26.10.sdk"), "26.10")
	unsupported := writeMacOSSDK(t, filepath.Join(root, "Invalid.sdk"), "invalid")
	current := writeMacOSSDK(t, filepath.Join(root, "MacOSX27.sdk"), "27.0")
	patch := writeMacOSSDK(t, filepath.Join(root, "MacOSX27.2.sdk"), "27.2")
	future := writeMacOSSDK(t, filepath.Join(root, "MacOSX28.sdk"), "28.0")
	unknown := writeMacOSSDK(t, filepath.Join(root, "MacOSX.sdk"), "")
	pathsWithAlias := []string{old, unsupported, latest}
	if runtime.GOOS != "windows" {
		alias := filepath.Join(root, "alias.sdk")
		if err := os.Symlink(latest, alias); err != nil {
			t.Fatal(err)
		}
		pathsWithAlias = []string{old, unsupported, alias, latest}
	}
	for _, tc := range []struct {
		name, explicit, preferred string
		paths                     []string
		want, wantErr             string
	}{
		{name: "keep active 26 with 27 installed", preferred: old, paths: []string{future, patch, latest}, want: old},
		{name: "active 28 falls back to 27", preferred: future, paths: []string{current, old}, want: current},
		{name: "no 27 falls back to newest 26", preferred: future, paths: []string{old, latest}, want: latest},
		{name: "keep active 27 with newer minor installed", preferred: current, paths: []string{patch}, want: current},
		{name: "skip invalid SDK and sort numerically", preferred: unsupported, paths: pathsWithAlias, want: latest},
		{name: "missing active SDK", preferred: filepath.Join(root, "missing.sdk"), paths: []string{old}, want: old},
		{name: "xcrun unavailable", paths: []string{old}, want: old},
		{name: "explicit older SDK", explicit: old, preferred: current, paths: []string{patch}, want: old},
		{name: "explicit SDK 27", explicit: current, paths: []string{latest}, want: current},
		{name: "active SDK 27", preferred: current, paths: []string{latest}, want: current},
		{name: "explicit SDK 28 fails", explicit: future, paths: []string{patch}, wantErr: "SDKROOT"},
		{name: "only SDK 28", preferred: future, paths: []string{future}, wantErr: "27.x or earlier"},
		{name: "explicit invalid SDK fails", explicit: unsupported, paths: []string{latest}, wantErr: "SDKROOT"},
		{name: "explicit missing SDK fails", explicit: filepath.Join(root, "missing.sdk"), paths: []string{latest}, wantErr: "SDKROOT"},
		{name: "only unsupported SDKs", preferred: unsupported, paths: []string{unsupported, unknown}, wantErr: "install a macOS SDK"},
		{name: "no SDKs", wantErr: "install a macOS SDK"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			discovered := false
			sdk, err := selectMacOSSDK(tc.explicit, tc.preferred, func() []string { discovered = true; return tc.paths })
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				want, _ := filepath.EvalSymlinks(tc.want)
				if sdk.Path != want {
					t.Fatalf("SDK = %q, want %q", sdk.Path, want)
				}
			}
			usedActive := tc.preferred != "" && tc.want == tc.preferred
			if discovered && (tc.explicit != "" || usedActive) {
				t.Fatal("unexpected alternative SDK search")
			}
		})
	}
}

func TestReadMacOSSDKVersion(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		name, version string
		ok            bool
	}{
		{"MacOSX.sdk", "26.5", true},
		{"MacOSX26.5.sdk", "", true},
		{"MacOSX26.5.sdk", "27.0", true}, // Metadata is authoritative.
		{"MacOSX27.sdk", "", true},
		{"MacOSX27.sdk", "28.0", false},
		{"MacOSX.sdk", "", false},
		{"MacOSX.sdk", "garbage", false},
		{"MacOSX.sdk", "26.bad", false},
		{"MacOSX.sdk", "+26", false},
		{"MacOSX.sdk", "0", false},
		{"MacOSX.sdk", "9999999999999999999999999", false},
	} {
		t.Run(tc.name+tc.version, func(t *testing.T) {
			p := writeMacOSSDK(t, filepath.Join(t.TempDir(), tc.name), tc.version)
			_, err := readMacOSSDK(p)
			if (err == nil) != tc.ok {
				t.Fatalf("readMacOSSDK error = %v, want success %v", err, tc.ok)
			}
		})
	}
	bad := writeMacOSSDK(t, filepath.Join(root, "MacOSX26.sdk"), "")
	if err := os.WriteFile(filepath.Join(bad, "SDKSettings.json"), []byte("invalid JSON"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readMacOSSDK(bad); err == nil {
		t.Fatal("accepted malformed metadata")
	}
	if _, err := readMacOSSDK(filepath.Join(bad, "SDKSettings.json")); err == nil {
		t.Fatal("accepted a file as an SDK")
	}
}

func TestInstalledMacOSSDKs(t *testing.T) {
	root := t.TempDir()
	developer := filepath.Join(root, "Custom Xcode.app")
	home := filepath.Join(root, "home")
	paths := []string{
		filepath.Join(root, "active", "MacOSX26.sdk"),
		filepath.Join(developer, "Contents", "Developer", "Platforms", "MacOSX.platform", "Developer", "SDKs", "MacOSX26.sdk"),
		filepath.Join(home, "Applications", "Other.app", "Contents", "Developer", "Platforms", "MacOSX.platform", "Developer", "SDKs", "MacOSX26.sdk"),
	}
	for _, p := range paths {
		writeMacOSSDK(t, p, "26.0")
	}
	found := installedMacOSSDKs(filepath.Join(root, "active", "MacOSX27.sdk"), developer, home)
	for _, p := range paths {
		if !slices.Contains(found, p) {
			t.Errorf("SDK not discovered: %s", p)
		}
	}
	clt := filepath.Join(root, "CommandLineTools")
	p := writeMacOSSDK(t, filepath.Join(clt, "SDKs", "MacOSX26.sdk"), "26.0")
	if !slices.Contains(installedMacOSSDKs("", clt, ""), p) {
		t.Fatal("Command Line Tools SDK not discovered")
	}
}

func TestNativeMacOSSDKFlags(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("native Darwin toolchain")
	}
	writeTestLLGORoot(t, "", "")
	p := writeMacOSSDK(t, filepath.Join(t.TempDir(), "SDK with spaces.sdk"), "26.5")
	t.Setenv("SDKROOT", p)
	for _, mode := range []LTOMode{LTOOff, LTOThin, LTOFull} {
		export, err := use(runtime.GOOS, runtime.GOARCH, false, OptO2, mode, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, flags := range [][]string{export.CCFLAGS, export.LDFLAGS} {
			i := slices.Index(flags, "-isysroot")
			if i < 0 || i+1 == len(flags) {
				t.Fatalf("missing sysroot: %v", flags)
			}
			got, err := filepath.EvalSymlinks(flags[i+1])
			want, _ := filepath.EvalSymlinks(p)
			if err != nil || got != want {
				t.Fatalf("sysroot = %q, want %q: %v", got, want, err)
			}
		}
		if export.Toolchain.SDKVersion != "26.5" {
			t.Fatalf("SDK version = %q", export.Toolchain.SDKVersion)
		}
	}
	t.Setenv("SDKROOT", writeMacOSSDK(t, filepath.Join(t.TempDir(), "MacOSX27.sdk"), "27.0"))
	if export, err := use(runtime.GOOS, runtime.GOARCH, false, OptO2, LTOOff, false); err != nil || export.Toolchain.SDKVersion != "27.0" {
		t.Fatalf("native SDK 27 selection: version=%q, error=%v", export.Toolchain.SDKVersion, err)
	}
}

func TestMacOSSDKVersionOrdering(t *testing.T) {
	root := t.TempDir()
	paths := []string{
		writeMacOSSDK(t, filepath.Join(root, "short.sdk"), "26"),
		writeMacOSSDK(t, filepath.Join(root, "a.sdk"), "26.1"),
		writeMacOSSDK(t, filepath.Join(root, "b.sdk"), "26.1.0"),
		writeMacOSSDK(t, filepath.Join(root, "patch.sdk"), "26.1.1"),
	}
	for _, order := range [][]string{paths, {paths[3], paths[2], paths[1], paths[0]}} {
		sdk, err := selectMacOSSDK("", "", func() []string { return order })
		want, _ := filepath.EvalSymlinks(paths[3])
		if err != nil || sdk.Path != want {
			t.Fatalf("SDK = %q, want %q: %v", sdk.Path, want, err)
		}
	}
	for _, order := range [][]string{{paths[1], paths[2]}, {paths[2], paths[1]}} {
		sdk, err := selectMacOSSDK("", "", func() []string { return order })
		want, _ := filepath.EvalSymlinks(paths[1])
		if err != nil || sdk.Path != want {
			t.Fatalf("SDK = %q, want %q: %v", sdk.Path, want, err)
		}
	}
}

func TestMacOSSDKUnreadableMetadata(t *testing.T) {
	p := writeMacOSSDK(t, filepath.Join(t.TempDir(), "MacOSX26.sdk"), "")
	if err := os.Mkdir(filepath.Join(p, "SDKSettings.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := readMacOSSDK(p); err == nil {
		t.Fatal("accepted unreadable SDK metadata")
	}
}

func TestGetMacOSSDKEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("xcrun and xcode-select are Unix tools")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"xcrun":        "#!/bin/sh\n[ \"$*\" = '--sdk macosx --show-sdk-path' ] || exit 99\n[ -n \"$LLGO_TEST_ACTIVE_SDK\" ] || exit 1\nprintf '%s\\n' \"$LLGO_TEST_ACTIVE_SDK\"\n",
		"xcode-select": "#!/bin/sh\n[ \"$*\" = '-p' ] || exit 99\nprintf '%s\\n' \"$LLGO_TEST_DEVELOPER\"\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := writeMacOSSDK(t, filepath.Join(root, "active-old", "MacOSX26.sdk"), "26.0")
	unsupported := writeMacOSSDK(t, filepath.Join(root, "active-invalid", "Invalid.sdk"), "invalid")
	developer := filepath.Join(root, "Developer with spaces")
	fallback := writeMacOSSDK(t, filepath.Join(developer, "SDKs", "MacOSX27.2.sdk"), "27.2")
	installed := func(_, developer, _ string) []string {
		return []string{filepath.Join(developer, "SDKs", "MacOSX27.2.sdk")}
	}
	for _, tc := range []struct{ name, explicit, active, developer, want string }{
		{"active older SDK", "", old, developer, old},
		{"invalid SDK with DEVELOPER_DIR", "", unsupported, developer, fallback},
		{"invalid SDK with xcode-select", "", unsupported, "", fallback},
		{"xcrun fails", "", "", developer, fallback},
		{"explicit SDK without xcrun", old, "", "", old},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SDKROOT", tc.explicit)
			t.Setenv("DEVELOPER_DIR", tc.developer)
			t.Setenv("LLGO_TEST_ACTIVE_SDK", tc.active)
			t.Setenv("LLGO_TEST_DEVELOPER", developer)
			sdk, err := macOSSDKFromEnvironment(EnvConfig{}, installed)
			want, _ := filepath.EvalSymlinks(tc.want)
			if err != nil || sdk.Path != want {
				t.Fatalf("SDK = %q, want %q: %v", sdk.Path, want, err)
			}
		})
	}
}

func hostToolLLVMVersion(tool string) string {
	out, err := exec.Command(tool, "--version").CombinedOutput()
	if err != nil {
		return ""
	}
	firstLine, _, _ := strings.Cut(string(out), "\n")
	return llvmVersionPattern.FindString(firstLine)
}

func TestNativeMacOSSDKOverridesClangConfig(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("native Darwin toolchain")
	}
	compiler, err := exec.LookPath("clang++")
	if err != nil {
		t.Skip("clang++ is unavailable")
	}
	linker, err := exec.LookPath("ld64.lld")
	if err != nil {
		t.Skip("ld64.lld is unavailable")
	}
	ccVer := hostToolLLVMVersion(compiler)
	ldVer := hostToolLLVMVersion(linker)
	sdk, err := getMacOSSDK()
	if err != nil {
		t.Skipf("macOS SDK unavailable: %v", err)
	}
	writeTestLLGORoot(t, "", "")
	t.Setenv("SDKROOT", sdk.Path)

	root := t.TempDir()
	badSDK := writeMacOSSDK(t, filepath.Join(root, "SDK with spaces", "MacOSX27.sdk"), "27.0")
	for name, contents := range map[string]string{
		"usr/include/stdio.h":   "#error compilation selected the wrong SDK\n",
		"usr/lib/libSystem.tbd": "invalid SDK 27 stub: linking selected the wrong SDK\n",
	} {
		p := filepath.Join(badSDK, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	source := filepath.Join(root, "probe.c")
	if err := os.WriteFile(source, []byte("#include <stdio.h>\nint main(void) { return puts(\"selected SDK\") < 0; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, option := range []string{"--sysroot=", "-isysroot "} {
		for _, mode := range []LTOMode{LTOOff, LTOThin, LTOFull} {
			t.Run(option+mode.String(), func(t *testing.T) {
				export, err := use(runtime.GOOS, runtime.GOARCH, false, OptO2, mode, false)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Contains(export.LDFLAGS, "--sysroot="+sdk.Path) || !hasFlagValue(export.LDFLAGS, "-isysroot", sdk.Path) {
					t.Fatalf("LDFLAGS missing explicit SDK override flags: %v", export.LDFLAGS)
				}
				if mode.Enabled() && (ccVer == "" || ldVer == "" || ccVer != ldVer) {
					t.Skipf("skipping host LTO link: clang++ (%q) and ld64.lld (%q) versions differ", ccVer, ldVer)
				}
				dir := t.TempDir()
				configPath := filepath.Join(dir, "clang.cfg")
				if err := os.WriteFile(configPath, []byte(option+strconv.Quote(badSDK)+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				object, binary := filepath.Join(dir, "probe.o"), filepath.Join(dir, "probe")
				ccArgs := slices.Concat([]string{"--no-default-config", "--config=" + configPath}, export.CCFLAGS, export.CFLAGS, []string{"-x", "c", "-c", source, "-o", object})
				if out, err := exec.Command(compiler, ccArgs...).CombinedOutput(); err != nil {
					t.Fatalf("compile with configured %s: %v\n%s", option, err, out)
				}
				ldArgs := slices.Concat([]string{"--no-default-config", "--config=" + configPath}, export.LDFLAGS, []string{"--ld-path=" + linker, object, "-o", binary})
				if out, err := exec.Command(compiler, ldArgs...).CombinedOutput(); err != nil {
					t.Fatalf("link with configured %s: %v\n%s", option, err, out)
				}
				if out, err := exec.Command(binary).CombinedOutput(); err != nil || string(out) != "selected SDK\n" {
					t.Fatalf("run: %v\n%s", err, out)
				}
			})
		}
	}
}

func TestNativeMacOSSDK27TextStub(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("native Darwin toolchain")
	}
	compiler, err := exec.LookPath("clang++")
	if err != nil {
		t.Skip("clang++ is unavailable")
	}
	linker, err := exec.LookPath("ld64.lld")
	if err != nil {
		t.Skip("ld64.lld is unavailable")
	}
	ccVer := hostToolLLVMVersion(compiler)
	ldVer := hostToolLLVMVersion(linker)
	root := t.TempDir()
	sdk := writeMacOSSDK(t, filepath.Join(root, "SDK with spaces", "MacOSX27.sdk"), "27.0")
	libDir := filepath.Join(sdk, "usr", "lib")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := `--- !tapi-tbd
tbd-version: 4
targets: [ x86_64-macos, arm64-macos, arm64e.x1-macos ]
install-name: '/usr/lib/libSystem.dylib'
current-version: 1.0.0
...
`
	if err := os.WriteFile(filepath.Join(libDir, "libSystem.tbd"), []byte(stub), 0o644); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "probe.c")
	if err := os.WriteFile(source, []byte("int sdk27_probe(void) { return 27; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestLLGORoot(t, "", "")
	t.Setenv("SDKROOT", sdk)
	for _, mode := range []LTOMode{LTOOff, LTOThin, LTOFull} {
		t.Run(mode.String(), func(t *testing.T) {
			export, err := use(runtime.GOOS, runtime.GOARCH, false, OptO2, mode, false)
			if err != nil {
				t.Fatal(err)
			}
			if mode.Enabled() && (ccVer == "" || ldVer == "" || ccVer != ldVer) {
				t.Skipf("skipping host LTO link: clang++ (%q) and ld64.lld (%q) versions differ", ccVer, ldVer)
			}
			dir := t.TempDir()
			object, library := filepath.Join(dir, "probe.o"), filepath.Join(dir, "probe.dylib")
			ccArgs := slices.Concat(export.CCFLAGS, export.CFLAGS, []string{"-x", "c", "-c", source, "-o", object})
			if out, err := exec.Command(compiler, ccArgs...).CombinedOutput(); err != nil {
				t.Fatalf("compile: %v\n%s", err, out)
			}
			ldArgs := slices.Concat(export.LDFLAGS, []string{"--ld-path=" + linker, "-dynamiclib", "-nostdlib", object, "-lSystem", "-o", library})
			if out, err := exec.Command(compiler, ldArgs...).CombinedOutput(); err != nil {
				t.Fatalf("link SDK 27 stub: %v\n%s", err, out)
			}
			if info, err := os.Stat(library); err != nil || info.Size() == 0 {
				t.Fatalf("missing linked library: %v", err)
			}
		})
	}
}
