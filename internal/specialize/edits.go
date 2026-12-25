package specialize

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"slices"
)

type sourceEdit struct {
	start int
	end   int
	text  string
}

func (c *pkgContext) setEditErr(err error) {
	if c != nil && c.editErr == nil && err != nil {
		c.editErr = err
	}
}

func (c *pkgContext) recordSourceEdit(fileIdx, start, end int, text string) {
	if fileIdx < 0 || fileIdx >= len(c.fileEdits) || start < 0 || end < start {
		c.setEditErr(fmt.Errorf("specialize: invalid source edit span [%d:%d] for file index %d", start, end, fileIdx))
		return
	}
	edits := c.fileEdits[fileIdx]
	kept := edits[:0]
	for _, e := range edits {
		// Drop inner edits subsumed by a wider enclosing rewrite (e.g. nested fmt calls).
		if start <= e.start && e.end <= end {
			continue
		}
		kept = append(kept, e)
	}
	c.fileEdits[fileIdx] = append(kept, sourceEdit{start: start, end: end, text: text})
}

func (c *pkgContext) recordExprEdit(orig ast.Node, repl ast.Expr) {
	if c.fset == nil || orig == nil || repl == nil {
		c.setEditErr(fmt.Errorf("specialize: cannot record expression edit with nil fset/node/replacement"))
		return
	}
	startPos := c.fset.Position(orig.Pos())
	endPos := c.fset.Position(orig.End())
	if !startPos.IsValid() || !endPos.IsValid() || endPos.Offset < startPos.Offset {
		c.setEditErr(fmt.Errorf("specialize: invalid expression span [%v..%v]", startPos, endPos))
		return
	}
	var buf bytes.Buffer
	if err := format.Node(&buf, token.NewFileSet(), repl); err != nil {
		c.setEditErr(fmt.Errorf("specialize: format rewritten expression: %w", err))
		return
	}
	c.recordSourceEdit(c.curFileIdx, startPos.Offset, endPos.Offset, buf.String())
}

// applySourceEdits splices non-overlapping source edits onto src and formats
// the result with go/format. Using original source spans preserves comments
// and compiler directives (e.g. //go:noinline) without go/printer offset drift.
func applySourceEdits(src []byte, edits []sourceEdit) ([]byte, error) {
	if len(edits) == 0 {
		return slices.Clone(src), nil
	}
	sorted := slices.Clone(edits)
	slices.SortFunc(sorted, func(a, b sourceEdit) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return a.end - b.end
	})
	var buf bytes.Buffer
	buf.Grow(len(src) + 64)
	cursor := 0
	for _, e := range sorted {
		if e.start < cursor || e.end > len(src) || e.end < e.start {
			return nil, fmt.Errorf("invalid edit range [%d:%d] (cursor=%d, len=%d)", e.start, e.end, cursor, len(src))
		}
		buf.Write(src[cursor:e.start])
		buf.WriteString(e.text)
		cursor = e.end
	}
	buf.Write(src[cursor:])
	return format.Source(buf.Bytes())
}

// buildPatchedOverlays builds formatted overlays from source edits and reparses
// them into a fresh FileSet so Result.FileSet, Result.Files, and Result.Overlays
// stay byte-for-byte consistent with intact directive and comment positions.
func buildPatchedOverlays(
	workSources [][]byte,
	fileEdits [][]sourceEdit,
	filePaths []string,
	helperPath string,
	helperSrc []byte,
) (*token.FileSet, []*ast.File, map[string][]byte, error) {
	outFset := token.NewFileSet()
	outFiles := make([]*ast.File, 0, len(workSources)+1)
	overlays := make(map[string][]byte, len(workSources)+1)

	for i, src := range workSources {
		var edits []sourceEdit
		if i < len(fileEdits) {
			edits = fileEdits[i]
		}
		formatted, err := applySourceEdits(src, edits)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("specialize: format %s: %w", filePaths[i], err)
		}
		parsed, err := parser.ParseFile(outFset, filePaths[i], formatted, parser.ParseComments)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("specialize: reparse %s: %w", filePaths[i], err)
		}
		overlays[filePaths[i]] = formatted
		outFiles = append(outFiles, parsed)
	}

	if helperPath != "" {
		parsed, err := parser.ParseFile(outFset, helperPath, helperSrc, parser.ParseComments)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("specialize: reparse %s: %w", helperPath, err)
		}
		overlays[helperPath] = slices.Clone(helperSrc)
		outFiles = append(outFiles, parsed)
	}

	return outFset, outFiles, overlays, nil
}
