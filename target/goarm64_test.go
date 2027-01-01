package target_test

import (
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestParseGOARM64Features(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "", false},
		{"v8.0", "-lse", false},
		{"v8.0,lse", "+lse", false},
		{"v8.0,crypto", "-lse,+aes,+sha2", false},
		{"v8.0,lse,crypto", "+lse,+aes,+sha2", false},
		{"v8.0,crypto,lse", "+lse,+aes,+sha2", false},
		{"v8.1", "+v8.1a,+lse", false},
		{"v8.4,crypto", "+v8.4a,+lse,+aes,+sha2", false},
		{"v8.9", "+v8.9a,+lse", false},
		{"v9.0", "+v9.0a,+lse", false},
		{"v9.5,crypto", "+v9.5a,+lse,+aes,+sha2", false},
		{"v7.0", "", true},
		{"v9.6", "", true},
		{"v8.0,unknown", "", true},
		{"v8.0,lse,lse", "", true},
		{"v8.0,", "", true},
		{"bogus", "", true},
	}
	for _, tc := range cases {
		got, err := target.ParseGOARM64Features(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseGOARM64Features(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseGOARM64Features(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseGOARM64Features(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestApplyGOARM64(t *testing.T) {
	armSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := target.ApplyGOARM64(armSpec, "v8.0"); err != nil {
		t.Fatalf("ApplyGOARM64(v8.0): %v", err)
	}
	if armSpec.Features != "-lse" {
		t.Fatalf("darwin/arm64 Features = %q, want -lse", armSpec.Features)
	}

	amdSpec, err := target.Resolve("darwin", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := target.ApplyGOARM64(amdSpec, "v8.0"); err != nil {
		t.Fatalf("ApplyGOARM64 on amd64: %v", err)
	}
	if amdSpec.Features != "" {
		t.Fatalf("darwin/amd64 Features = %q, want empty", amdSpec.Features)
	}
}
