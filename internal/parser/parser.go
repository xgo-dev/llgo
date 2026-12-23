// Package parser wraps standard-library go/parser with authoritative #3337
// directive extraction and content digesting for Stage 1.
package parser

import (
	"go/ast"
	"go/token"

	"github.com/xgo-dev/llgo/directive"
)

// ParsedFile pairs a standard-library *ast.File with its validated directives
// and content digest. Released immediately after Stage 2 emits Canonical goir.
type ParsedFile struct {
	Filename   string
	ContentSHA [32]byte
	AST        *ast.File                 // Standard library go/ast.File
	Directives *directive.FileDirectives // Authoritative #3337 & #cgo parse result
}

func (f *ParsedFile) HasCgo() bool        { return f.Directives != nil && f.Directives.HasCgo() }
func (f *ParsedFile) IsFlagOnlyCgo() bool { return f.HasCgo() && f.Directives.CgoFlags().IsFlagOnly() }

// ParseFile parses src with go/parser and attaches validated LLGo/Go directives.
func ParseFile(
	fset *token.FileSet,
	filename string,
	src []byte,
	goos, goarch string,
	scope directive.PackageScope,
) (*ParsedFile, error) {
	panic("not implemented")
}
