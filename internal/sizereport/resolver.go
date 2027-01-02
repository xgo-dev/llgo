// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

package sizereport

import "strings"

// SymbolResolver maps raw symbol names to package and module names using the
// exact same attribution rules as Analyze.
type SymbolResolver struct {
	res *nameResolver
}

// NewSymbolResolver constructs a reusable symbol-to-package/module resolver.
func NewSymbolResolver(pkgs []Package) *SymbolResolver {
	return &SymbolResolver{res: newNameResolver(LevelPackage, pkgs)}
}

// ResolvePackage returns the owning Go package path (or synthetic bucket) for sym.
func (s *SymbolResolver) ResolvePackage(sym string) string {
	if s == nil || s.res == nil {
		return moduleNameFromSymbol(sym)
	}
	return s.res.resolvePackage(sym)
}

// ResolveModule returns the owning Go module path (or synthetic bucket) for sym.
func (s *SymbolResolver) ResolveModule(sym string) string {
	if s == nil || s.res == nil {
		return moduleNameFromSymbol(sym)
	}
	return s.res.resolveModule(sym)
}

// nameResolver maps symbol names to aggregation buckets based on the requested level.
type nameResolver struct {
	level       string
	pkgs        []Package
	pkgPrefixes []string // Pre-computed id+"." for each package
	moduleMap   map[string]string
	packageMap  map[string]string
}

func newNameResolver(level string, pkgs []Package) *nameResolver {
	lvl := strings.ToLower(strings.TrimSpace(level))
	if lvl == "" {
		lvl = LevelModule
	}
	pkgPrefixes := make([]string, len(pkgs))
	for i, pkg := range pkgs {
		if pkg.Path != "" {
			pkgPrefixes[i] = pkg.Path + "."
		}
	}
	return &nameResolver{
		level:       lvl,
		pkgs:        pkgs,
		pkgPrefixes: pkgPrefixes,
		moduleMap:   make(map[string]string),
		packageMap:  make(map[string]string),
	}
}

func (r *nameResolver) resolve(sym string) string {
	base := moduleNameFromSymbol(sym)
	symbol := trimSymbolForMatch(sym)
	switch r.level {
	case LevelFull:
		if sym != "" {
			return sym
		}
		return base
	case LevelPackage:
		if pkg := r.matchPackage(symbol); pkg != "" {
			return pkg
		}
	case LevelModule:
		if mod := r.matchModule(symbol); mod != "" {
			return mod
		}
	}
	return base
}

func (r *nameResolver) resolvePackage(sym string) string {
	symbol := trimSymbolForMatch(sym)
	if pkg := r.matchPackage(symbol); pkg != "" {
		return pkg
	}
	return moduleNameFromSymbol(sym)
}

func (r *nameResolver) resolveModule(sym string) string {
	symbol := trimSymbolForMatch(sym)
	if mod := r.matchModule(symbol); mod != "" {
		return mod
	}
	return moduleNameFromSymbol(sym)
}

func (r *nameResolver) matchPackage(symbol string) string {
	if symbol == "" {
		return ""
	}
	if cached, ok := r.packageMap[symbol]; ok {
		return cached
	}
	best := ""
	for i, pkg := range r.pkgs {
		id := pkg.Path
		if id == "" || len(id) <= len(best) {
			continue
		}
		if strings.HasPrefix(symbol, r.pkgPrefixes[i]) {
			best = id
		}
	}
	r.packageMap[symbol] = best
	return best
}

func (r *nameResolver) matchModule(symbol string) string {
	if symbol == "" {
		return ""
	}
	if cached, ok := r.moduleMap[symbol]; ok {
		return cached
	}
	bestPath := ""
	bestMod := ""
	for i, pkg := range r.pkgs {
		path := pkg.Path
		if path == "" || len(path) <= len(bestPath) {
			continue
		}
		if strings.HasPrefix(symbol, r.pkgPrefixes[i]) {
			bestPath = path
			bestMod = path
			if pkg.Module != "" {
				bestMod = pkg.Module
			}
		}
	}
	r.moduleMap[symbol] = bestMod
	return bestMod
}

// moduleNameFromSymbol extracts the Go package/module bucket from a raw symbol name.
func moduleNameFromSymbol(raw string) string {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "(anonymous)"
	}
	// Strip C / assembler prefixes when deriving pkgPath buckets.
	trimmed := strings.TrimPrefix(name, "_")
	trimmed = strings.TrimPrefix(trimmed, ".")
	if idx := strings.Index(trimmed, " "); idx > 0 {
		trimmed = trimmed[:idx]
	}
	if idx := strings.Index(trimmed, "@"); idx > 0 {
		trimmed = trimmed[:idx]
	}
	if trimmed == "" {
		return name
	}
	switch {
	case strings.HasPrefix(trimmed, "$lp$"), strings.HasPrefix(trimmed, "$ls$"):
		return "(pcln)"
	case strings.HasPrefix(trimmed, "$lc$"), strings.HasPrefix(trimmed, "$lcp$"):
		return "(rodata)"
	case strings.HasPrefix(trimmed, "rtti."), strings.HasPrefix(trimmed, "itab."):
		return "(rtti)"
	case strings.HasPrefix(trimmed, "GCC_except_table"):
		return "(unwind)"
	case strings.HasPrefix(trimmed, "l_.str"), strings.HasPrefix(trimmed, "L_.str"):
		return "(strings)"
	}
	trimmed = unwrapMethodReceiver(trimmed)
	pkgPath := trimmed
	firstDot := strings.Index(pkgPath, ".")
	if firstDot < 0 {
		firstDot = len(pkgPath)
	}
	if closeIdx := strings.LastIndex(pkgPath[:firstDot], "]"); closeIdx >= 0 {
		pkgPath = pkgPath[closeIdx+1:]
	}
	if bracket := strings.Index(pkgPath, "["); bracket >= 0 {
		pkgPath = pkgPath[:bracket]
	}
	lastDot := strings.LastIndex(pkgPath, ".")
	if lastDot > 0 {
		pkgPath = pkgPath[:lastDot]
	}
	if paren := strings.Index(pkgPath, "("); paren > 0 {
		pkgPath = pkgPath[:paren]
	}
	pkgPath = strings.TrimSpace(pkgPath)
	pkgPath = strings.TrimLeft(pkgPath, "._")
	if pkgPath != "" {
		return pkgPath
	}
	return trimmed
}

func trimSymbolForMatch(sym string) string {
	name := strings.TrimSpace(sym)
	for len(name) > 0 && (name[0] == '_' || name[0] == '.') {
		name = name[1:]
	}
	if idx := strings.Index(name, " "); idx >= 0 {
		name = name[:idx]
	}
	if idx := strings.Index(name, "@"); idx >= 0 {
		name = name[:idx]
	}
	if inner, ok := unwrapMetadataOwner(name); ok {
		return inner
	}
	return unwrapMethodReceiver(name)
}

func unwrapMetadataOwner(sym string) (string, bool) {
	var rest string
	switch {
	case strings.HasPrefix(sym, "rtti.type."):
		rest = sym[len("rtti.type."):]
	case strings.HasPrefix(sym, "rtti.thunk."):
		rest = sym[len("rtti.thunk."):]
	case strings.HasPrefix(sym, "rtti.promoted."):
		rest = sym[len("rtti.promoted."):]
	case strings.HasPrefix(sym, "rtti.eq."):
		rest = sym[len("rtti.eq."):]
	case strings.HasPrefix(sym, "itab."):
		rest = sym[len("itab."):]
		if comma := strings.IndexByte(rest, ','); comma > 0 {
			rest = rest[:comma]
		}
	default:
		return "", false
	}
	rest = unwrapMethodReceiver(rest)
	for len(rest) > 0 {
		if rest[0] == '*' {
			rest = rest[1:]
			continue
		}
		if rest[0] == '[' {
			if closeIdx := strings.IndexByte(rest, ']'); closeIdx > 0 {
				rest = rest[closeIdx+1:]
				continue
			}
		}
		break
	}
	if rest == "" {
		return "", false
	}
	return rest, true
}

func unwrapMethodReceiver(sym string) string {
	if strings.HasPrefix(sym, "(") {
		if end := strings.Index(sym, ")."); end > 1 {
			recv := strings.TrimPrefix(sym[1:end], "*")
			if recv != "" {
				return recv
			}
		}
	}
	return sym
}
