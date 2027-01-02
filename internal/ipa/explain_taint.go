package ipa

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// ActiveAttrs returns the canonical positive/taint attributes true on f.
func (f *FuncDiag) ActiveAttrs() []string {
	if f == nil || !f.Reachable {
		return nil
	}
	var out []string
	if f.MaySuspend {
		out = append(out, "MaySuspend")
	}
	if f.MaySafepoint {
		out = append(out, "MaySafepoint")
	}
	if f.MayPanic {
		out = append(out, "MayPanic")
	}
	if f.MayRecover {
		out = append(out, "MayRecover")
	}
	if f.MayBareRecover {
		out = append(out, "MayBareRecover")
	}
	if f.DeferBareRecover {
		out = append(out, "DeferBareRecover")
	}
	if f.MayAlloc {
		out = append(out, "MayAlloc")
	}
	if f.MayAtomic {
		out = append(out, "MayAtomic")
	}
	if f.PureLeaf {
		out = append(out, "PureLeaf")
	}
	if f.NoEscape {
		out = append(out, "NoEscape")
	}
	if f.PkgInternal {
		out = append(out, "PkgInternal")
	}
	return out
}

// NormalizeDiagAttr validates and normalizes an IPA attribute filter name.
// It accepts both taint forms (MaySuspend, MayPanic, ...) and negative forms
// (NoSuspend, NoPanic, PureLeaf, NoEscape, PkgInternal).
func NormalizeDiagAttr(raw string) (canonical string, wantFalse bool, err error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	norm = strings.ReplaceAll(norm, "-", "")
	norm = strings.ReplaceAll(norm, "_", "")
	switch norm {
	case "maysuspend", "suspend":
		return "MaySuspend", false, nil
	case "nosuspend":
		return "MaySuspend", true, nil
	case "maysafepoint", "safepoint":
		return "MaySafepoint", false, nil
	case "nosafepoint":
		return "MaySafepoint", true, nil
	case "maypanic", "panic":
		return "MayPanic", false, nil
	case "nopanic":
		return "MayPanic", true, nil
	case "mayrecover", "recover":
		return "MayRecover", false, nil
	case "norecover":
		return "MayRecover", true, nil
	case "maybarerecover", "barerecover":
		return "MayBareRecover", false, nil
	case "nobarerecover":
		return "MayBareRecover", true, nil
	case "deferbarerecover":
		return "DeferBareRecover", false, nil
	case "nodeferbarerecover":
		return "DeferBareRecover", true, nil
	case "mayalloc", "alloc":
		return "MayAlloc", false, nil
	case "noalloc":
		return "MayAlloc", true, nil
	case "mayatomic", "atomic":
		return "MayAtomic", false, nil
	case "noatomic":
		return "MayAtomic", true, nil
	case "pureleaf":
		return "PureLeaf", false, nil
	case "noescape":
		return "NoEscape", false, nil
	case "mayescape", "escape":
		return "NoEscape", true, nil
	case "pkginternal", "internal":
		return "PkgInternal", false, nil
	default:
		return "", false, fmt.Errorf(
			"unknown IPA attribute %q (supported: MaySuspend, NoSuspend, MaySafepoint, NoSafepoint, MayPanic, NoPanic, MayRecover, NoRecover, MayBareRecover, NoBareRecover, DeferBareRecover, NoDeferBareRecover, MayAlloc, NoAlloc, MayAtomic, NoAtomic, PureLeaf, NoEscape, MayEscape, PkgInternal)",
			raw,
		)
	}
}

// MatchAttr reports whether f matches the attribute filter expression raw.
func (f *FuncDiag) MatchAttr(raw string) (bool, error) {
	canon, wantFalse, err := NormalizeDiagAttr(raw)
	if err != nil {
		return false, err
	}
	if f == nil || !f.Reachable {
		return false, nil
	}
	var v bool
	switch canon {
	case "MaySuspend":
		v = f.MaySuspend
	case "MaySafepoint":
		v = f.MaySafepoint
	case "MayPanic":
		v = f.MayPanic
	case "MayRecover":
		v = f.MayRecover
	case "MayBareRecover":
		v = f.MayBareRecover
	case "DeferBareRecover":
		v = f.DeferBareRecover
	case "MayAlloc":
		v = f.MayAlloc
	case "MayAtomic":
		v = f.MayAtomic
	case "PureLeaf":
		v = f.PureLeaf
	case "NoEscape":
		v = f.NoEscape
	case "PkgInternal":
		v = f.PkgInternal
	}
	if wantFalse {
		return !v, nil
	}
	return v, nil
}

// ChainForAttr returns the provenance chain explaining why canon holds on f.
func (f *FuncDiag) ChainForAttr(canon string) []string {
	if f == nil {
		return nil
	}
	switch canon {
	case "MaySuspend":
		return f.SuspendChain
	case "MaySafepoint":
		return f.SafepointChain
	case "MayPanic":
		return f.PanicChain
	case "MayRecover":
		return f.RecoverChain
	case "MayBareRecover":
		return f.BareRecoverChain
	case "MayAlloc":
		return f.AllocChain
	case "MayAtomic":
		return f.AtomicChain
	default:
		return nil
	}
}

// TaintHubs ranks leaf taint roots and intermediate propagation hubs for attr
// (default "MaySuspend") by number of reachable functions contaminated.
func (d *ProgramDiag) TaintHubs(attr string, topN int) (roots []TaintHub, hubs []TaintHub) {
	if d == nil {
		return nil, nil
	}
	canon := "MaySuspend"
	if strings.TrimSpace(attr) != "" {
		if c, _, err := NormalizeDiagAttr(attr); err == nil {
			canon = c
		}
	}

	type acc struct {
		node    string
		reason  string
		count   int
		samples []string
	}
	rootMap := make(map[string]*acc)
	hubMap := make(map[string]*acc)

	record := func(m map[string]*acc, rawEntry, caller string) {
		node, reason := splitChainEntry(rawEntry)
		key := node + "\x00" + reason
		a, ok := m[key]
		if !ok {
			a = &acc{node: node, reason: reason}
			m[key] = a
		}
		a.count++
		if caller != "" && caller != node && len(a.samples) < 3 && !slices.Contains(a.samples, caller) {
			a.samples = append(a.samples, caller)
		}
	}

	syms := make([]string, 0, len(d.Funcs))
	for sym, fd := range d.Funcs {
		if fd.Reachable {
			syms = append(syms, sym)
		}
	}
	slices.Sort(syms)

	for _, sym := range syms {
		fd := d.Funcs[sym]
		ch := fd.ChainForAttr(canon)
		if len(ch) == 0 {
			continue
		}
		record(rootMap, ch[len(ch)-1], sym)
		for i := 1; i < len(ch)-1; i++ {
			record(hubMap, ch[i], sym)
		}
	}

	toList := func(m map[string]*acc, kind string) []TaintHub {
		out := make([]TaintHub, 0, len(m))
		for _, a := range m {
			out = append(out, TaintHub{
				Node:          a.node,
				Kind:          kind,
				Reason:        a.reason,
				AffectedCount: a.count,
				SampleCallers: a.samples,
			})
		}
		slices.SortFunc(out, func(x, y TaintHub) int {
			return cmp.Or(
				cmp.Compare(y.AffectedCount, x.AffectedCount),
				cmp.Compare(x.Node, y.Node),
				cmp.Compare(x.Reason, y.Reason),
			)
		})
		if topN > 0 && len(out) > topN {
			out = out[:topN]
		}
		return out
	}

	return toList(rootMap, "root"), toList(hubMap, "hub")
}

func splitChainEntry(entry string) (node, reason string) {
	node = entry
	if idx := strings.LastIndex(entry, " ["); idx > 0 && strings.HasSuffix(entry, "]") {
		node = entry[:idx]
		reason = entry[idx+2 : len(entry)-1]
	}
	if strings.HasPrefix(node, "fn:") {
		node = node[3:]
	}
	return node, reason
}

// FormatProvenanceChain formats a shortest witness chain like
// ["fn:main.Handle [call:net/http.Read]", "fn:net/http.Read [local-suspend]"]
// into a concise arrow chain: "main.Handle -> net/http.Read [local-suspend]".
func FormatProvenanceChain(chain []string) string {
	if len(chain) == 0 {
		return ""
	}
	parts := make([]string, 0, len(chain))
	for i, raw := range chain {
		node, reason := splitChainEntry(raw)
		if i == len(chain)-1 && reason != "" {
			parts = append(parts, node+" ["+reason+"]")
			continue
		}
		parts = append(parts, node)
	}
	return strings.Join(parts, " -> ")
}
