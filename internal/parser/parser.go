// Package parser wraps standard-library go/parser with authoritative #3337
// directive extraction and content digesting for Stage 1.
package parser

import (
	"crypto/sha256"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"os"

	"github.com/xgo-dev/llgo/diag"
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

func (f *ParsedFile) HasCgo() bool {
	return f != nil && f.Directives != nil && f.Directives.HasCgo()
}

func (f *ParsedFile) IsFlagOnlyCgo() bool {
	return f.HasCgo() && f.Directives.CgoFlags().IsFlagOnly()
}

func (f *ParsedFile) Diagnostics() []diag.Diagnostic {
	if f == nil || f.Directives == nil {
		return nil
	}
	return f.Directives.Diagnostics()
}

// ParseFile parses src with go/parser and attaches validated LLGo/Go directives.
// If src is nil, ParseFile reads the source bytes from filename on disk.
func ParseFile(
	fset *token.FileSet,
	filename string,
	src []byte,
	goos, goarch string,
	scope directive.PackageScope,
) (*ParsedFile, error) {
	return ParseFileWithMode(fset, filename, src, goos, goarch, scope, 0)
}

// ParseFileWithMode accepts additional go/parser flags. Directive extraction
// always requires comments, regardless of mode.
func ParseFileWithMode(
	fset *token.FileSet,
	filename string,
	src []byte,
	goos, goarch string,
	scope directive.PackageScope,
	mode goparser.Mode,
) (*ParsedFile, error) {
	if fset == nil {
		fset = token.NewFileSet()
	}
	if src == nil {
		data, err := os.ReadFile(filename)
		if err != nil {
			return nil, err
		}
		src = data
	}

	sha := sha256.Sum256(src)
	file, parseErr := goparser.ParseFile(fset, filename, src, goparser.ParseComments|mode)
	if file == nil {
		return nil, parseErr
	}

	dirs := directive.ParseFile(fset, file, goos, goarch, scope)
	pf := &ParsedFile{
		Filename:   filename,
		ContentSHA: sha,
		AST:        file,
		Directives: dirs,
	}
	return pf, parseErr
}
