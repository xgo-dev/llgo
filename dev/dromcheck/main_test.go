package main

import (
	"path/filepath"
	"testing"
)

func TestAllowListParsesSource(t *testing.T) {
	allow, err := allowList(filepath.Join("..", "..", espdromSource))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"internal/strconv.pow10Tab",
		"unicode._CaseRanges$data",
		"crypto/internal/fips140/nistec.p256PrecomputedEmbed",
	} {
		if !allow[name] {
			t.Errorf("allow-list is missing %q", name)
		}
	}
	for _, name := range []string{
		"crypto/tls.cipherSuites$data",
		"time.longMonthNames$data",
		"internal/strconv.leftcheats$data",
		"unicode._C$data",
		"unicode.GraphicRanges$data",
	} {
		if allow[name] {
			t.Errorf("allow-list still contains pointer table %q", name)
		}
	}
}

func TestAllowedName(t *testing.T) {
	allow := map[string]bool{"internal/strconv.pow10Tab": true}
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"internal/strconv.pow10Tab", true},
		{"unicode._C$data$value$0", true},
		{"unicode._C$data", false},
		{"unicode.GraphicRanges$data", false},
		{"crypto/tls.cipherSuites$data", false},
		{"", false},
	} {
		if got := allowedName(tc.name, allow); got != tc.want {
			t.Errorf("allowedName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
