// Package packages provides a pure-Go workspace, module, vendor, overlay, and
// native-file loader exposing both streaming DAG loading (Config.LoadGraph for
// internal/dag) and analysis loading (Config.Load) with zero LLVM probing and
// zero `go` subprocesses when Config.GoToolchain (or GOROOT) is supplied.
package packages

import (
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

// TopologicalOrder returns all nodes in deterministic dependency-first order
// (every dependency precedes all packages that import it).
func (g *Graph) TopologicalOrder() []*GraphNode {
	if g == nil || len(g.Nodes) == 0 {
		return nil
	}
	visited := make(map[string]bool, len(g.Nodes))
	active := make(map[string]bool, len(g.Nodes))
	out := make([]*GraphNode, 0, len(g.Nodes))

	var visit func(id string)
	visit = func(id string) {
		if visited[id] || active[id] {
			return
		}
		n := g.Nodes[id]
		if n == nil {
			return
		}
		active[id] = true
		for _, dep := range n.Imports {
			visit(dep)
		}
		delete(active, id)
		visited[id] = true
		out = append(out, n)
	}

	for _, root := range g.Roots {
		if root != nil {
			visit(root.ID)
		}
	}
	if len(visited) < len(g.Nodes) {
		extra := make([]string, 0, len(g.Nodes)-len(visited))
		for id := range g.Nodes {
			if !visited[id] {
				extra = append(extra, id)
			}
		}
		slices.Sort(extra)
		for _, id := range extra {
			visit(id)
		}
	}
	return out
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
