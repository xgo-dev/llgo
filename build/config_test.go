package build

import (
	"slices"
	"testing"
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
		name string
		cfg  Config
	}{
		{"crt_system", Config{CRTMode: CRTSystem}},
		{"crt_none", Config{CRTMode: CRTNone}},
		{"crt_host_owned", Config{CRTMode: CRTHostOwned}},
		{"windows_crt_static", Config{WindowsCRT: WindowsCRTStatic}},
		{"windows_crt_dynamic", Config{WindowsCRT: "/MD"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := drv.Build(t.Context(), tc.cfg, "."); err == nil {
				t.Fatalf("ExecDriver.Build(%s): expected fail-closed error, got nil", tc.name)
			}
			if _, err := drv.Test(t.Context(), tc.cfg, "."); err == nil {
				t.Fatalf("ExecDriver.Test(%s): expected fail-closed error, got nil", tc.name)
			}
		})
	}
}
