// Package packages provides a zero-`go`-subprocess pure-Go workspace, module,
// vendor, overlay, and native-file loader exposing both streaming DAG loading
// (Config.LoadGraph for internal/dag) and full analysis loading (Config.Load).
package packages

import (
	"go/ast"
	"go/token"
	gotypes "go/types"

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
	Overlay     map[string][]byte // Virtual files (runtime overlay, IDE/xgo buffers)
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
	AsmGlobalDefs   []string          // Plan 9 GLOBL symbols discovered in AsmFiles
	DarwinFramework []string          // Auto-extracted from //go:cgo_import_dynamic
	Imports         []string          // Direct dependency GraphNode IDs
	scope           directive.PackageScope
	hasImportC      bool
	isTestPkg       bool
}

func (n *GraphNode) Scope() directive.PackageScope { return n.scope }
func (n *GraphNode) HasImportC() bool              { return n.hasImportC }
func (n *GraphNode) IsTest() bool                  { return n.isTestPkg }
func (n *GraphNode) HasNativeSources() bool        { return len(n.NativeFiles) > 0 }
func (n *GraphNode) HasPlan9Asm() bool             { return len(n.AsmFiles) > 0 }

// Graph is the complete dependency DAG produced in 5-20 ms with zero `go` subprocesses.
type Graph struct {
	Roots []*GraphNode
	Nodes map[string]*GraphNode
}

func (g *Graph) Node(id string) *GraphNode { return g.Nodes[id] }

func (g *Graph) TopologicalOrder() []*GraphNode {
	panic("not implemented")
}

// LoadGraph resolves the workspace/module/file DAG WITHOUT retaining ASTs or types.Info.
// internal/dag consumes LoadGraph to stream Stage 1 -> Stage 2 and free ASTs per package.
func (c *Config) LoadGraph(patterns ...string) (*Graph, error) {
	panic("not implemented")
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

// Load resolves and populates packages according to c.Mode for external tooling.
func (c *Config) Load(patterns ...string) ([]*Package, error) {
	panic("not implemented")
}
