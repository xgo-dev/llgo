package build

import (
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestCRTModeParsingAndStrings(t *testing.T) {
	got := []string{
		CRTAuto.String(),
		CRTSystem.String(),
		CRTNone.String(),
		CRTHostOwned.String(),
		CRTMode(99).String(),
	}
	want := []string{"auto", "system", "none", "host-owned", "CRTMode(99)"}
	if !slices.Equal(got, want) {
		t.Fatalf("CRTMode.String() = %v, want %v", got, want)
	}

	if !CRTAuto.Valid() || !CRTSystem.Valid() || !CRTNone.Valid() || !CRTHostOwned.Valid() {
		t.Fatal("expected all defined CRTMode constants to be Valid")
	}
	if CRTMode(99).Valid() {
		t.Fatal("expected out-of-range CRTMode(99) to be invalid")
	}

	for _, tc := range []struct {
		in   string
		want CRTMode
	}{
		{"", CRTAuto},
		{"  auto ", CRTAuto},
		{"AUTO", CRTAuto},
		{"system", CRTSystem},
		{"System", CRTSystem},
		{"none", CRTNone},
		{"host-owned", CRTHostOwned},
		{"host_owned", CRTHostOwned},
		{"host", CRTHostOwned},
	} {
		gotMode, err := ParseCRTMode(tc.in)
		if err != nil {
			t.Errorf("ParseCRTMode(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if gotMode != tc.want {
			t.Errorf("ParseCRTMode(%q) = %v, want %v", tc.in, gotMode, tc.want)
		}
	}

	for _, bad := range []string{"libc", "freestanding", "static", "unknown"} {
		if _, err := ParseCRTMode(bad); err == nil {
			t.Errorf("ParseCRTMode(%q): expected error, got nil", bad)
		}
	}
}

func TestParseWindowsCRT(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"", WindowsCRTAuto},
		{"auto", WindowsCRTAuto},
		{"static", WindowsCRTStatic},
		{"/MT", WindowsCRTStatic},
		{"-mt", WindowsCRTStatic},
		{"MT", WindowsCRTStatic},
		{"dynamic", WindowsCRTDynamic},
		{"/MD", WindowsCRTDynamic},
		{"-md", WindowsCRTDynamic},
		{"MD", WindowsCRTDynamic},
	} {
		got, err := ParseWindowsCRT(tc.in)
		if err != nil {
			t.Errorf("ParseWindowsCRT(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseWindowsCRT(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	for _, bad := range []string{"/MTd", "mixed", "glibc", "msvcrt"} {
		if _, err := ParseWindowsCRT(bad); err == nil {
			t.Errorf("ParseWindowsCRT(%q): expected error, got nil", bad)
		}
	}
}

func TestExecDriverRejectsUnsupportedCRTOptions(t *testing.T) {
	drv := ExecDriver("llgo")
	for _, tc := range []struct {
		name       string
		cfg        Config
		wantSubstr string
	}{
		{"crt_system", Config{CRTMode: CRTSystem}, "Config.CRTMode"},
		{"crt_none", Config{CRTMode: CRTNone}, "Config.CRTMode"},
		{"crt_host_owned", Config{CRTMode: CRTHostOwned}, "Config.CRTMode"},
		{"windows_crt_static", Config{WindowsCRT: WindowsCRTStatic}, "Config.WindowsCRT"},
		{"windows_crt_dynamic", Config{WindowsCRT: "/MD"}, "Config.WindowsCRT"},
		{"target_crt_mode", Config{Target: &target.Spec{CRTMode: "none"}}, "Target.CRTMode"},
		{"target_windows_crt", Config{Target: &target.Spec{WindowsCRT: "dynamic"}}, "Target.WindowsCRT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := drv.Build(t.Context(), tc.cfg, "."); err == nil {
				t.Fatalf("ExecDriver.Build(%s): expected fail-closed error, got nil", tc.name)
			} else if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("ExecDriver.Build(%s) error = %q, want substring %q", tc.name, err.Error(), tc.wantSubstr)
			}
			if _, err := drv.Test(t.Context(), tc.cfg, "."); err == nil {
				t.Fatalf("ExecDriver.Test(%s): expected fail-closed error, got nil", tc.name)
			} else if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("ExecDriver.Test(%s) error = %q, want substring %q", tc.name, err.Error(), tc.wantSubstr)
			}
		})
	}
}

func TestCoverModeAndPkgParsing(t *testing.T) {
	if got, err := ResolveCoverMode("", false); err != nil || got != "set" {
		t.Fatalf("ResolveCoverMode(\"\", false) = (%q, %v), want (set, nil)", got, err)
	}
	if got, err := ResolveCoverMode("", true); err != nil || got != "atomic" {
		t.Fatalf("ResolveCoverMode(\"\", true) = (%q, %v), want (atomic, nil)", got, err)
	}
	if got, err := ResolveCoverMode("count", false); err != nil || got != "count" {
		t.Fatalf("ResolveCoverMode(\"count\", false) = (%q, %v), want (count, nil)", got, err)
	}
	if _, err := ResolveCoverMode("set", true); err == nil {
		t.Fatal("expected error for set mode with -race")
	}
	if _, err := ResolveCoverMode("bogus", false); err == nil {
		t.Fatal("expected error for invalid covermode")
	}
	if got := ParseCoverPkg(" ./a , ./b ,, ./... "); !slices.Equal(got, []string{"./a", "./b", "./..."}) {
		t.Fatalf("ParseCoverPkg = %q", got)
	}
}

func TestConfigSanitizerEnabled(t *testing.T) {
	for _, asan := range []bool{false, true} {
		for _, race := range []bool{false, true} {
			for _, msan := range []bool{false, true} {
				cfg := Config{ASan: asan, Race: race, MSan: msan}
				want := asan || race || msan
				if got := cfg.SanitizerEnabled(); got != want {
					t.Errorf("Config{ASan:%v, Race:%v, MSan:%v}.SanitizerEnabled() = %v, want %v",
						asan, race, msan, got, want)
				}
				if got := (&cfg).SanitizerEnabled(); got != want {
					t.Errorf("(&Config{ASan:%v, Race:%v, MSan:%v}).SanitizerEnabled() = %v, want %v",
						asan, race, msan, got, want)
				}
			}
		}
	}
}
