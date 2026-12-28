package main

import (
	"bytes"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

func TestResolveVersionInfoBuildInfoFallback(t *testing.T) {
	origVer, origCommit, origBuilt := llgoVersion, llgoCommit, llgoBuildTime
	origReadBuildInfo := readBuildInfo
	t.Cleanup(func() {
		llgoVersion, llgoCommit, llgoBuildTime = origVer, origCommit, origBuilt
		readBuildInfo = origReadBuildInfo
	})

	plat := runtime.GOOS + "/" + runtime.GOARCH

	t.Run("go_install_module_version", func(t *testing.T) {
		llgoVersion, llgoCommit, llgoBuildTime = "", "", ""
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{
				Main: debug.Module{Version: "v1.2.3"},
			}, true
		}
		if got, want := formatVersion("23.1.0"), "llgo version v1.2.3 ("+plat+", clang=23.1.0)"; got != want {
			t.Fatalf("formatVersion = %q, want %q", got, want)
		}
	})

	t.Run("dirty_and_devel_fallback_to_dev", func(t *testing.T) {
		for _, mv := range []string{"(devel)", "v1.2.3+dirty", ""} {
			llgoVersion, llgoCommit, llgoBuildTime = "", "", ""
			readBuildInfo = func() (*debug.BuildInfo, bool) {
				return &debug.BuildInfo{
					Main: debug.Module{Version: mv},
				}, true
			}
			if got := resolvedLLGoVersion(); got != "dev" {
				t.Fatalf("Main.Version=%q -> resolvedLLGoVersion() = %q, want dev", mv, got)
			}
		}
	})

	t.Run("vcs_revision_modified_and_time_fallback", func(t *testing.T) {
		llgoVersion, llgoCommit, llgoBuildTime = "", "", ""
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "0123456789abcdef9999"},
					{Key: "vcs.time", Value: "2026-12-28T12:34:56Z"},
					{Key: "vcs.modified", Value: "true"},
				},
			}, true
		}
		want := "llgo version dev (" + plat + ", commit=0123456789ab-dirty, built=2026-12-28T12:34:56Z, clang=23.1.0)"
		if got := formatVersion("23.1.0"); got != want {
			t.Fatalf("formatVersion = %q, want %q", got, want)
		}
	})

	t.Run("vcs_clean_short_hash", func(t *testing.T) {
		llgoVersion, llgoCommit, llgoBuildTime = "", "", ""
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "88eeb1e43e112233"},
					{Key: "vcs.modified", Value: "false"},
				},
			}, true
		}
		want := "llgo version dev (" + plat + ", commit=88eeb1e43e11, clang=23.1.0)"
		if got := formatVersion("23.1.0"); got != want {
			t.Fatalf("formatVersion = %q, want %q", got, want)
		}
	})

	t.Run("ldflags_take_precedence_over_buildinfo", func(t *testing.T) {
		llgoVersion, llgoCommit, llgoBuildTime = "v2.0.0", "deadbeef", "2026-12-28T00:00:00Z"
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{
				Main: debug.Module{Version: "v0.0.1"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "1111111111111111"},
					{Key: "vcs.time", Value: "2020-01-01T00:00:00Z"},
					{Key: "vcs.modified", Value: "true"},
				},
			}, true
		}
		want := "llgo version v2.0.0 (" + plat + ", commit=deadbeef, built=2026-12-28T00:00:00Z, clang=23.1.0)"
		if got := formatVersion("23.1.0"); got != want {
			t.Fatalf("formatVersion = %q, want %q", got, want)
		}
	})

	t.Run("release_yml_format_compat", func(t *testing.T) {
		llgoVersion, llgoCommit, llgoBuildTime = "v1.2.3", "abc1234", "2026-12-28T00:00:00Z"
		readBuildInfo = func() (*debug.BuildInfo, bool) { return nil, false }
		var out, errBuf bytes.Buffer
		if code := runCLI([]string{"version"}, nil, &out, &errBuf); code != 0 {
			t.Fatalf("version exited %d: %s", code, errBuf.String())
		}
		got := out.String()
		if !strings.Contains(got, "llgo version v1.2.3 ("+plat) {
			t.Fatalf("release format mismatch: %q", got)
		}
	})
}
