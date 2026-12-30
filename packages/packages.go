// Package packages provides a pure-Go workspace, module, vendor, overlay, and
// native-file loader exposing both streaming DAG loading (Config.LoadGraph for
// internal/dag) and analysis loading (Config.Load) with zero LLVM probing and
// zero `go` subprocesses when Config.GoToolchain (or GOROOT) is supplied.
package packages

import (
	"cmp"
	"container/heap"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"slices"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

// LoadMode controls which data fields Config.Load populates.
type LoadMode uint32

const (
	NeedName       LoadMode = 1 << iota
	NeedFiles               // GoFiles, AsmFiles, NativeFiles, HeaderFiles, EmbedFiles
	NeedImports             // Import path graph
	NeedDirectives          // Parsed *directive.FileDirectives
	NeedSyntax              // Parsed []*ast.File (stdlib go/ast)
	NeedTypes               // Frozen *types.Package (and optional *gotypes.Info)
	NeedEmbed               // Expanded //go:embed file entries & hashes
)

// Config configures workspace resolution, build tags, overlays, and load granularity.
// It depends ONLY on *toolchain.GoToolchain so IDE/frontend loading succeeds on
// machines without LLVM or any native C/linker toolchain installed.
type Config struct {
	Dir         string
	Target      *target.Spec
	GoToolchain *toolchain.GoToolchain
	BuildTags   []string
	ModMode     string            // "" | "readonly" | "vendor" | "mod"
	ModFile     string            // Optional -modfile override
	ModCacheRW  bool              // Optional -modcacherw flag
	Overlay     map[string][]byte // Virtual files (runtime overlay, IDE/xgo buffers; nil bytes deletes path)
	CacheDir    string            // Optional disk cache directory for settled GOROOT stdlib scan metadata
	Tests       bool              // Include internal & external _test packages
	Mode        LoadMode          // Used by Load(); ignored by LoadGraph()
}

// GraphNode is the lightweight metadata unit returned by Config.LoadGraph
// (retaining zero ASTs or go/types.Info in memory).
type GraphNode struct {
	ID              string // Canonical package ID (distinguishes foo vs foo_test)
	PkgPath         string
	Name            string
	Dir             string
	GoVersion       string            // Module's `go 1.2x` version
	GoFiles         []string          // Build-tag-filtered .go source paths
	SourceOverlay   map[string][]byte // Stage 1.5 replacements keyed by GoFiles path; used for both hashing and reading
	AsmFiles        []string          // Plan 9 .s files
	NativeFiles     []string          // Sibling .c / .cc / .cpp / .cxx / .S / .m / .mm / .asm files
	HeaderFiles     []string          // Sibling .h / .hh / .hpp / .hxx headers (for cache digest)
	EmbedFiles      []string          // Expanded //go:embed relative paths within Dir
	AsmGlobalDefs   []string          // Plan 9 GLOBL symbols discovered in AsmFiles
	DarwinFramework []string          // Auto-extracted from //go:cgo_import_dynamic
	Imports         []string          // Direct dependency GraphNode IDs
	scope           directive.PackageScope
	hasImportC      bool
	isTestPkg       bool
	isStd           bool
}

func (n *GraphNode) Scope() directive.PackageScope { return n.scope }
func (n *GraphNode) HasImportC() bool              { return n.hasImportC }
func (n *GraphNode) IsTest() bool                  { return n.isTestPkg }
func (n *GraphNode) IsStd() bool                   { return n.isStd }
func (n *GraphNode) HasNativeSources() bool        { return len(n.NativeFiles) > 0 }
func (n *GraphNode) HasPlan9Asm() bool             { return len(n.AsmFiles) > 0 }

// Graph is the complete dependency DAG produced in-process (typically 5-20 ms
// with zero `go` subprocesses when Config.GoToolchain or GOROOT is supplied).
type Graph struct {
	Roots []*GraphNode
	Nodes map[string]*GraphNode
}

func (g *Graph) Node(id string) *GraphNode {
	if g == nil {
		return nil
	}
	return g.Nodes[id]
}

// TopologicalOrder returns all nodes in Go's canonical lexical ready-set
// initialization order (Go spec: repeatedly select the lexicographically
// smallest package whose imported packages have all been emitted).
func (g *Graph) TopologicalOrder() []*GraphNode {
	if g == nil || len(g.Nodes) == 0 {
		return nil
	}
	inDeg := make(map[string]int, len(g.Nodes))
	dependents := make(map[string][]string, len(g.Nodes))
	for id, n := range g.Nodes {
		if n == nil {
			continue
		}
		inDeg[id] = 0
	}
	for id, n := range g.Nodes {
		if n == nil {
			continue
		}
		seenDep := make(map[string]bool, len(n.Imports))
		for _, dep := range n.Imports {
			if dep == id || seenDep[dep] || g.Nodes[dep] == nil {
				continue
			}
			seenDep[dep] = true
			inDeg[id]++
			dependents[dep] = append(dependents[dep], id)
		}
	}

	ready := make(topoNodeHeap, 0, len(inDeg))
	for id, deg := range inDeg {
		if deg == 0 {
			ready = append(ready, g.Nodes[id])
		}
	}
	heap.Init(&ready)

	out := make([]*GraphNode, 0, len(inDeg))
	emitted := make(map[string]bool, len(inDeg))
	for len(ready) > 0 {
		n := heap.Pop(&ready).(*GraphNode)
		if emitted[n.ID] {
			continue
		}
		emitted[n.ID] = true
		out = append(out, n)
		for _, depID := range dependents[n.ID] {
			inDeg[depID]--
			if inDeg[depID] == 0 {
				heap.Push(&ready, g.Nodes[depID])
			}
		}
	}

	// Defensive fallback for malformed cyclic graphs: emit remaining nodes
	// deterministically in lexical order so callers still receive every node.
	if len(emitted) < len(inDeg) {
		rest := make([]*GraphNode, 0, len(inDeg)-len(emitted))
		for id := range inDeg {
			if !emitted[id] {
				rest = append(rest, g.Nodes[id])
			}
		}
		slices.SortFunc(rest, compareGraphNodeOrder)
		out = append(out, rest...)
	}
	return out
}

func graphNodeOrderKey(n *GraphNode) string {
	if n.PkgPath != "" {
		return n.PkgPath
	}
	return n.ID
}

func compareGraphNodeOrder(a, b *GraphNode) int {
	return cmp.Or(cmp.Compare(graphNodeOrderKey(a), graphNodeOrderKey(b)), cmp.Compare(a.ID, b.ID))
}

type topoNodeHeap []*GraphNode

func (h topoNodeHeap) Len() int           { return len(h) }
func (h topoNodeHeap) Less(i, j int) bool { return compareGraphNodeOrder(h[i], h[j]) < 0 }
func (h topoNodeHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *topoNodeHeap) Push(x any)        { *h = append(*h, x.(*GraphNode)) }
func (h *topoNodeHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	return item
}

// Package is the full read-only snapshot returned by Config.Load for IDE/LSP/xgo/llcppg tools.
type Package struct {
	GraphNode
	Fset       *token.FileSet
	Syntax     []*ast.File
	Directives []*directive.FileDirectives
	Types      *types.Package
	TypesInfo  *gotypes.Info
}
