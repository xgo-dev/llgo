// Package cover implements pure-Go AST source coverage instrumentation
// (matching Go's set/count/atomic basic-block counter semantics) and Go
// coverage profile parsing and merging.
package cover

import (
	"fmt"
	"strings"
)

// Mode identifies a Go coverage counter instrumentation mode.
type Mode string

const (
	ModeSet    Mode = "set"
	ModeCount  Mode = "count"
	ModeAtomic Mode = "atomic"
)

// ParseMode parses a non-empty coverage mode ("set", "count", or "atomic").
func ParseMode(raw string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "set":
		return ModeSet, nil
	case "count":
		return ModeCount, nil
	case "atomic":
		return ModeAtomic, nil
	default:
		return "", fmt.Errorf("cover: invalid -covermode %q (expected set, count, or atomic)", raw)
	}
}

// ResolveMode resolves the effective coverage mode for a build/test config.
// When raw is empty, it defaults to atomic if race is enabled and set
// otherwise. Enabling race with a non-atomic covermode returns an error.
func ResolveMode(raw string, race bool) (Mode, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		if race {
			return ModeAtomic, nil
		}
		return ModeSet, nil
	}
	m, err := ParseMode(s)
	if err != nil {
		return "", err
	}
	if race && m != ModeAtomic {
		return "", fmt.Errorf("cover: -covermode must be \"atomic\", not %q, when -race is enabled", m)
	}
	return m, nil
}

// ParsePkgPatterns splits a comma-separated -coverpkg flag value into cleaned
// package patterns.
func ParsePkgPatterns(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ShouldSkipPackage reports whether pkgPath must not be instrumented to avoid
// bootstrap recursion or compiler-internal incompatibilities.
func ShouldSkipPackage(pkgPath string, mode Mode) bool {
	switch pkgPath {
	case "", "unsafe", "runtime", "internal/abi", "internal/cpu", "internal/bytealg",
		"runtime/coverage", "internal/coverage":
		return true
	}
	if strings.HasPrefix(pkgPath, "internal/runtime/") ||
		strings.HasPrefix(pkgPath, "runtime/internal/") ||
		strings.HasPrefix(pkgPath, "internal/coverage/") {
		return true
	}
	_ = mode
	return false
}

// IsInternalImportAllowed reports whether a package at importerPkgPath is
// permitted by Go's internal package visibility rules to import targetPkgPath.
func IsInternalImportAllowed(importerPkgPath, targetPkgPath string) bool {
	if targetPkgPath == "" {
		return false
	}
	// Check for top-level "internal" or "internal/..." (standard library internal).
	if targetPkgPath == "internal" || strings.HasPrefix(targetPkgPath, "internal/") {
		return false
	}
	idx := strings.LastIndex(targetPkgPath, "/internal/")
	var parent string
	switch {
	case idx >= 0:
		parent = targetPkgPath[:idx]
	case strings.HasSuffix(targetPkgPath, "/internal"):
		parent = strings.TrimSuffix(targetPkgPath, "/internal")
	default:
		return true
	}
	return importerPkgPath == parent || strings.HasPrefix(importerPkgPath, parent+"/")
}
