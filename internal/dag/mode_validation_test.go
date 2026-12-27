package dag

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

func TestParseGCProfileAndCoroModeValidation(t *testing.T) {
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		raw      string
		wantProf gc.Profile
		wantName string
	}{
		{"", gc.ProfilePrecise, "precise"},
		{"precise", gc.ProfilePrecise, "precise"},
		{"linear", gc.ProfileLinear, "linear"},
		{"tiny", gc.ProfileTiny, "tiny"},
		{"nogc", gc.ProfileNoGC, "nogc"},
	} {
		prof, name, err := parseGCProfile(tc.raw, linuxSpec)
		if err != nil || prof != tc.wantProf || name != tc.wantName {
			t.Errorf("parseGCProfile(%q) = (%v, %q, %v), want (%v, %q, nil)",
				tc.raw, prof, name, err, tc.wantProf, tc.wantName)
		}
	}

	for _, bad := range []string{"bdwgc", "arena"} {
		if _, _, err := parseGCProfile(bad, linuxSpec); err == nil || !strings.Contains(err.Error(), "not yet implemented") {
			t.Errorf("parseGCProfile(%q) err = %v, want not-yet-implemented diagnostic", bad, err)
		}
	}

	for _, tc := range []struct {
		raw  string
		want coro.Mode
	}{
		{"", coro.ModeStackless},
		{"stackless", coro.ModeStackless},
		{"none", coro.ModeNone},
	} {
		mode, err := parseCoroMode(tc.raw, linuxSpec)
		if err != nil || mode != tc.want {
			t.Errorf("parseCoroMode(%q) = (%v, %v), want (%v, nil)", tc.raw, mode, err, tc.want)
		}
	}

	for _, bad := range []string{"stackful", "pthread"} {
		if _, err := parseCoroMode(bad, linuxSpec); err == nil || !strings.Contains(err.Error(), "not yet implemented") {
			t.Errorf("parseCoroMode(%q) err = %v, want not-yet-implemented diagnostic", bad, err)
		}
	}
}
