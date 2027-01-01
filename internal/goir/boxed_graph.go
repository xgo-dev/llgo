package goir

import (
	"cmp"
	gotypes "go/types"
	"slices"
)

type boxedNodeKey struct {
	t           gotypes.Type
	isDirect    bool
	addressable bool
}

// boxedImplGraphBuilder constructs a deduplicated package-level BoxedTypeNodes
// graph so functions boxing composite/recursive types store only tiny uint32
// root indices instead of duplicating thousands of IfaceImpl records per func.
type boxedImplGraphBuilder struct {
	b            *pkgBuilder
	embIfaceSets map[string][]string
	ptrCache     map[gotypes.Type]*gotypes.Pointer
	directCache  map[gotypes.Type][]IfaceImpl
	compCache    map[gotypes.Type][]IfaceImpl
	nodeIndex    map[boxedNodeKey]uint32
	nodes        []BoxedTypeNode
}

func newBoxedImplGraphBuilder(b *pkgBuilder, embIfaceSets map[string][]string) *boxedImplGraphBuilder {
	return &boxedImplGraphBuilder{
		b:            b,
		embIfaceSets: embIfaceSets,
		ptrCache:     make(map[gotypes.Type]*gotypes.Pointer, 64),
		directCache:  make(map[gotypes.Type][]IfaceImpl, 64),
		compCache:    make(map[gotypes.Type][]IfaceImpl, 128),
		nodeIndex:    make(map[boxedNodeKey]uint32, 128),
	}
}

func (g *boxedImplGraphBuilder) ptrOf(elem gotypes.Type) *gotypes.Pointer {
	if p, ok := g.ptrCache[elem]; ok {
		return p
	}
	p := gotypes.NewPointer(elem)
	g.ptrCache[elem] = p
	return p
}

func (g *boxedImplGraphBuilder) canonType(t gotypes.Type) gotypes.Type {
	if t == nil {
		return nil
	}
	u := gotypes.Unalias(t)
	if p, ok := u.(*gotypes.Pointer); ok {
		return g.ptrOf(g.canonType(p.Elem()))
	}
	return u
}

func (g *boxedImplGraphBuilder) implsFor(t gotypes.Type, isDirect bool) []IfaceImpl {
	if t == nil {
		return nil
	}
	cache := g.compCache
	if isDirect {
		cache = g.directCache
	}
	if impls, ok := cache[t]; ok {
		return impls
	}
	impls := g.b.computeTypeBoxedImpls(t, isDirect, g.embIfaceSets)
	if len(impls) > 1 {
		slices.SortFunc(impls, compareIfaceImpl)
		impls = slices.Compact(impls)
	}
	cache[t] = impls
	return impls
}

func compareIfaceImpl(a, b IfaceImpl) int {
	return cmp.Or(
		cmp.Compare(a.SlotKey, b.SlotKey),
		cmp.Compare(a.ConcreteMethod, b.ConcreteMethod),
		cmp.Compare(a.EmbeddedSlot, b.EmbeddedSlot),
		cmp.Compare(a.Receiver, b.Receiver),
	)
}

func (g *boxedImplGraphBuilder) collectPkgBoxedImpls() []IfaceImpl {
	if len(g.b.boxedTargets) == 0 {
		return nil
	}
	var out []IfaceImpl
	seenConcrete := make(map[TypeID]bool, len(g.b.boxedTargets))
	for pair := range g.b.boxedTargets {
		if seenConcrete[pair.concrete] {
			continue
		}
		seenConcrete[pair.concrete] = true
		concreteGoT, ok := g.b.boxedConcrete[pair.concrete]
		if !ok || concreteGoT == nil {
			continue
		}
		out = append(out, g.implsFor(g.canonType(concreteGoT), true)...)
	}
	slices.SortFunc(out, compareIfaceImpl)
	return slices.Compact(out)
}

func (g *boxedImplGraphBuilder) internNode(t gotypes.Type, isDirect, addressable bool) (uint32, bool) {
	if t == nil {
		return 0, false
	}
	u := g.canonType(t)
	if u == nil {
		return 0, false
	}
	key := boxedNodeKey{t: u, isDirect: isDirect, addressable: addressable}
	if id, ok := g.nodeIndex[key]; ok {
		return id, true
	}
	id := uint32(len(g.nodes))
	g.nodeIndex[key] = id
	g.nodes = append(g.nodes, BoxedTypeNode{})

	if _, isIface := u.Underlying().(*gotypes.Interface); !isIface {
		g.nodes[id].Impls = g.implsFor(u, isDirect)
	}

	var children []uint32
	addChild := func(ct gotypes.Type, childAddr bool) {
		if cid, ok := g.internNode(ct, false, childAddr); ok && cid != id {
			children = append(children, cid)
		}
	}
	switch x := u.Underlying().(type) {
	case *gotypes.Pointer:
		addChild(x.Elem(), true)
	case *gotypes.Slice:
		elem := x.Elem()
		addChild(elem, true)
		addChild(g.ptrOf(g.canonType(elem)), false)
	case *gotypes.Array:
		elem := x.Elem()
		addChild(elem, addressable)
		if addressable {
			addChild(g.ptrOf(g.canonType(elem)), false)
		}
	case *gotypes.Map:
		addChild(x.Key(), false)
		addChild(x.Elem(), false)
	case *gotypes.Chan:
		addChild(x.Elem(), false)
	case *gotypes.Struct:
		for i := range x.NumFields() {
			ft := x.Field(i).Type()
			addChild(ft, addressable)
			if addressable {
				addChild(g.ptrOf(g.canonType(ft)), false)
			}
		}
	}
	if len(children) > 1 {
		slices.Sort(children)
		children = slices.Compact(children)
	}
	g.nodes[id].Children = children
	return id, true
}

func (g *boxedImplGraphBuilder) buildForPackage(p *Package) ([]BoxedTypeNode, map[string][]uint32, map[string][]uint32) {
	if p == nil || (len(g.b.funcBoxedConcretes) == 0 && len(g.b.staticIface.globalBoxed) == 0) {
		return nil, nil, nil
	}
	rawFuncRoots := make(map[string][]uint32, len(g.b.funcBoxedConcretes))
	for i := range p.NumFuncs() {
		sym := p.FuncAt(i).Sym()
		roots := g.b.funcBoxedConcretes[sym]
		if len(roots) == 0 {
			continue
		}
		var ids []uint32
		for _, rt := range roots {
			if id, ok := g.internNode(rt, true, false); ok {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			rawFuncRoots[sym] = ids
		}
	}
	rawGlobalRoots := make(map[string][]uint32, len(g.b.staticIface.globalBoxed))
	if len(g.b.staticIface.globalBoxed) > 0 {
		gSyms := make([]string, 0, len(g.b.staticIface.globalBoxed))
		for sym := range g.b.staticIface.globalBoxed {
			gSyms = append(gSyms, sym)
		}
		slices.Sort(gSyms)
		for _, sym := range gSyms {
			var ids []uint32
			for _, item := range g.b.staticIface.globalBoxed[sym] {
				if id, ok := g.internNode(item.concreteGoT, true, false); ok {
					ids = append(ids, id)
				}
			}
			if len(ids) > 0 {
				rawGlobalRoots[sym] = ids
			}
		}
	}
	if len(g.nodes) == 0 {
		return nil, nil, nil
	}

	// Keep only nodes that carry at least one IfaceImpl or can reach one.
	n := len(g.nodes)
	parents := make([][]uint32, n)
	keep := make([]bool, n)
	queue := make([]uint32, 0, n)
	for i := range g.nodes {
		if len(g.nodes[i].Impls) > 0 {
			keep[i] = true
			queue = append(queue, uint32(i))
		}
		for _, cid := range g.nodes[i].Children {
			parents[cid] = append(parents[cid], uint32(i))
		}
	}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for _, pid := range parents[cur] {
			if !keep[pid] {
				keep[pid] = true
				queue = append(queue, pid)
			}
		}
	}

	const dropped = ^uint32(0)
	remap := make([]uint32, n)
	keptCount := 0
	for i := range n {
		if keep[i] {
			remap[i] = uint32(keptCount)
			keptCount++
		} else {
			remap[i] = dropped
		}
	}
	if keptCount == 0 {
		return nil, nil, nil
	}

	outNodes := make([]BoxedTypeNode, keptCount)
	for oldIdx := range n {
		newIdx := remap[oldIdx]
		if newIdx == dropped {
			continue
		}
		src := &g.nodes[oldIdx]
		var keptChildren []uint32
		for _, cid := range src.Children {
			if mapped := remap[cid]; mapped != dropped {
				keptChildren = append(keptChildren, mapped)
			}
		}
		if len(keptChildren) > 1 {
			slices.Sort(keptChildren)
			keptChildren = slices.Compact(keptChildren)
		}
		outNodes[newIdx] = BoxedTypeNode{
			Impls:    slices.Clone(src.Impls),
			Children: keptChildren,
		}
	}

	remapRoots := func(raw map[string][]uint32) map[string][]uint32 {
		if len(raw) == 0 {
			return nil
		}
		out := make(map[string][]uint32, len(raw))
		for sym, ids := range raw {
			var mapped []uint32
			for _, id := range ids {
				if nid := remap[id]; nid != dropped {
					mapped = append(mapped, nid)
				}
			}
			if len(mapped) == 0 {
				continue
			}
			if len(mapped) > 1 {
				slices.Sort(mapped)
				mapped = slices.Compact(mapped)
			}
			out[sym] = mapped
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	return outNodes, remapRoots(rawFuncRoots), remapRoots(rawGlobalRoots)
}
