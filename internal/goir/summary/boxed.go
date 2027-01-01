package summary

import (
	"cmp"
	"slices"
)

// BoxedTypeNode stores one deduplicated concrete type's direct interface
// implementations and direct component-type edges within a package.
type BoxedTypeNode struct {
	Impls    []IfaceImpl
	Children []uint32
}

// Clone returns a deep copy of n.
func (n BoxedTypeNode) Clone() BoxedTypeNode {
	return BoxedTypeNode{
		Impls:    slices.Clone(n.Impls),
		Children: slices.Clone(n.Children),
	}
}

// ForEachBoxedTypeRoots invokes fn for every interface implementation reachable
// from roots in s.BoxedTypeNodes. Callers running whole-program reachability
// may pass a shared per-package visited slice of length >= len(s.BoxedTypeNodes)
// so each graph node is traversed at most once across all functions and globals.
func (s *RawSummary) ForEachBoxedTypeRoots(roots []uint32, visited []bool, fn func(IfaceImpl)) {
	if s == nil || fn == nil || len(roots) == 0 || len(s.BoxedTypeNodes) == 0 {
		return
	}
	nNodes := len(s.BoxedTypeNodes)
	if len(visited) < nNodes {
		visited = make([]bool, nNodes)
	}
	var stack [32]uint32
	work := stack[:0]
	for _, root := range roots {
		idx := int(root)
		if idx < 0 || idx >= nNodes || visited[idx] {
			continue
		}
		visited[idx] = true
		work = append(work, root)
	}
	for len(work) > 0 {
		cur := work[len(work)-1]
		work = work[:len(work)-1]
		node := &s.BoxedTypeNodes[cur]
		for _, bi := range node.Impls {
			fn(bi)
		}
		for _, child := range node.Children {
			cIdx := int(child)
			if cIdx < 0 || cIdx >= nNodes || visited[cIdx] {
				continue
			}
			visited[cIdx] = true
			work = append(work, child)
		}
	}
}

// ForEachFuncBoxedImpl invokes fn for every interface implementation boxed
// inside fs, combining legacy inline fs.BoxedImpls with the deduplicated
// package-level BoxedTypeNodes graph reachable from fs.BoxedTypeRoots.
// Callers running whole-program reachability may pass a shared per-package
// visited slice of length >= len(s.BoxedTypeNodes) so each graph node is
// traversed at most once across all functions in s.
func (s *RawSummary) ForEachFuncBoxedImpl(fs *FuncSummary, visited []bool, fn func(IfaceImpl)) {
	if fs == nil || fn == nil {
		return
	}
	for _, bi := range fs.BoxedImpls {
		fn(bi)
	}
	s.ForEachBoxedTypeRoots(fs.BoxedTypeRoots, visited, fn)
}

// ResolveFuncBoxedImpls returns the canonical sorted, deduplicated slice of
// interface implementations boxed by fs (combining fs.BoxedImpls and the
// transitive closure of fs.BoxedTypeRoots in s.BoxedTypeNodes).
func (s *RawSummary) ResolveFuncBoxedImpls(fs *FuncSummary) []IfaceImpl {
	if fs == nil {
		return nil
	}
	if len(fs.BoxedTypeRoots) == 0 {
		return slices.Clone(fs.BoxedImpls)
	}
	var out []IfaceImpl
	s.ForEachFuncBoxedImpl(fs, nil, func(bi IfaceImpl) {
		out = append(out, bi)
	})
	if len(out) == 0 {
		return nil
	}
	slices.SortFunc(out, func(a, b IfaceImpl) int {
		return cmp.Or(
			cmp.Compare(a.SlotKey, b.SlotKey),
			cmp.Compare(a.ConcreteMethod, b.ConcreteMethod),
			cmp.Compare(a.EmbeddedSlot, b.EmbeddedSlot),
			cmp.Compare(a.Receiver, b.Receiver),
		)
	})
	return slices.Compact(out)
}

// FuncBoxedImpls looks up sym in s.Funcs and returns its resolved boxed
// interface implementations.
func (s *RawSummary) FuncBoxedImpls(sym string) []IfaceImpl {
	if s == nil {
		return nil
	}
	for i := range s.Funcs {
		if s.Funcs[i].Sym == sym {
			return s.ResolveFuncBoxedImpls(&s.Funcs[i])
		}
	}
	return nil
}
