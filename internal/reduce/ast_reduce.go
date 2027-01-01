package reduce

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/compiler"
)

// SourceMetrics summarizes source size and declaration counts for a compile action.
type SourceMetrics struct {
	Files      int
	Decls      int
	Imports    int
	Lines      int
	Bytes      int64
	DepExports int
}

// ComputeSourceMetrics computes deterministic source metrics for req.
func ComputeSourceMetrics(req *compiler.CompileRequest) SourceMetrics {
	var m SourceMetrics
	if req == nil {
		return m
	}
	m.Files = len(req.Files)
	m.DepExports = len(req.DepExports)
	for _, sf := range req.Files {
		data := sf.Contents()
		m.Bytes += int64(len(data))
		m.Lines += countLines(data)
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, sf.Name, data, 0)
		if err != nil {
			continue
		}
		for _, d := range f.Decls {
			switch decl := d.(type) {
			case *ast.FuncDecl:
				m.Decls++
			case *ast.GenDecl:
				if decl.Tok == token.IMPORT {
					m.Imports += len(decl.Specs)
				} else if len(decl.Specs) > 0 {
					m.Decls += len(decl.Specs)
				} else {
					m.Decls++
				}
			}
		}
	}
	return m
}

func countLines(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	n := bytes.Count(b, []byte{'\n'})
	if b[len(b)-1] != '\n' {
		n++
	}
	return n
}

func cloneCompileRequest(req *compiler.CompileRequest) *compiler.CompileRequest {
	cp := *req
	cp.Files = make([]compiler.SourceFile, len(req.Files))
	for i, sf := range req.Files {
		cp.Files[i] = compiler.SourceFile{
			Name: sf.Name,
			Data: bytes.Clone(sf.Contents()),
		}
	}
	if req.DepExports != nil {
		cp.DepExports = maps.Clone(req.DepExports)
	}
	if req.Embeds != nil {
		cp.Embeds = maps.Clone(req.Embeds)
	}
	if req.AsmGlobalDefs != nil {
		cp.AsmGlobalDefs = slices.Clone(req.AsmGlobalDefs)
	}
	return &cp
}

type compileReducer struct {
	baseManifest Manifest
	stage        *stageDir
	tracker      *evalTracker
	cur          *compiler.CompileRequest
	curReqID     string
	blobByKey    map[[32]byte]string
}

// canonicalCompileRequestHash computes a deterministic SHA-256 digest of req
// independent of Go's randomized map iteration order (DepExports, Embeds).
func canonicalCompileRequestHash(req *compiler.CompileRequest) ([32]byte, error) {
	h := sha256.New()
	writeBytes := func(b []byte) {
		var lenBuf [binary.MaxVarintLen64]byte
		n := binary.PutUvarint(lenBuf[:], uint64(len(b)))
		h.Write(lenBuf[:n])
		h.Write(b)
	}
	writeString := func(s string) {
		var lenBuf [binary.MaxVarintLen64]byte
		n := binary.PutUvarint(lenBuf[:], uint64(len(s)))
		h.Write(lenBuf[:n])
		h.Write([]byte(s))
	}
	writeCount := func(count int) {
		var lenBuf [binary.MaxVarintLen64]byte
		n := binary.PutUvarint(lenBuf[:], uint64(count))
		h.Write(lenBuf[:n])
	}

	meta := *req
	meta.Files = nil
	meta.DepExports = nil
	meta.Embeds = nil
	meta.AsmGlobalDefs = nil
	metaJSON, err := json.Marshal(&meta)
	if err != nil {
		return [32]byte{}, err
	}
	writeBytes(metaJSON)

	writeCount(len(req.Files))
	for _, sf := range req.Files {
		writeString(sf.Name)
		writeBytes(sf.Contents())
	}

	writeCount(len(req.DepExports))
	for _, k := range slices.Sorted(maps.Keys(req.DepExports)) {
		writeString(k)
		writeBytes(req.DepExports[k])
	}

	writeCount(len(req.Embeds))
	for _, k := range slices.Sorted(maps.Keys(req.Embeds)) {
		writeString(k)
		writeBytes(req.Embeds[k])
	}

	writeCount(len(req.AsmGlobalDefs))
	for _, sym := range req.AsmGlobalDefs {
		writeString(sym)
	}

	var sum [32]byte
	h.Sum(sum[:0])
	return sum, nil
}

func (r *compileReducer) testCandidate(cand *compiler.CompileRequest) (bool, string, error) {
	sum, err := canonicalCompileRequestHash(cand)
	if err != nil {
		return false, "", err
	}
	var id string
	ok, err := r.tracker.eval(sum, func() (string, error) {
		encoded, eerr := EncodeCompileRequest(cand)
		if eerr != nil {
			return "", eerr
		}
		var werr error
		id, werr = r.stage.writeBlob(encoded)
		if werr != nil {
			return "", werr
		}
		if r.blobByKey == nil {
			r.blobByKey = make(map[[32]byte]string, 32)
		}
		r.blobByKey[sum] = id
		m := r.baseManifest
		m.Request = id
		return r.stage.stageManifest(m)
	})
	if err != nil {
		return false, "", err
	}
	if ok && id == "" {
		if prev, has := r.blobByKey[sum]; has {
			id = prev
		} else {
			encoded, eerr := EncodeCompileRequest(cand)
			if eerr != nil {
				return false, "", eerr
			}
			id, err = r.stage.writeBlob(encoded)
			if err != nil {
				return false, "", err
			}
			if r.blobByKey == nil {
				r.blobByKey = make(map[[32]byte]string, 32)
			}
			r.blobByKey[sum] = id
		}
	}
	return ok, id, nil
}

func (r *compileReducer) commit(cand *compiler.CompileRequest, reqID string) {
	r.cur = cand
	r.curReqID = reqID
}

func (r *compileReducer) testFileSource(fileIdx int, newSrc []byte) (bool, error) {
	if bytes.Equal(newSrc, r.cur.Files[fileIdx].Contents()) {
		return false, nil
	}
	cand := cloneCompileRequest(r.cur)
	cand.Files[fileIdx].Data = newSrc
	ok, id, err := r.testCandidate(cand)
	if ok {
		r.commit(cand, id)
	}
	return ok, err
}

// reduceFiles runs Pass 1: file-level ddmin over req.Files (minKeep = 1).
func (r *compileReducer) reduceFiles() (bool, error) {
	if len(r.cur.Files) <= 1 {
		return false, nil
	}
	before := len(r.cur.Files)
	indices := make([]int, len(r.cur.Files))
	for i := range indices {
		indices[i] = i
	}
	origFiles := slices.Clone(r.cur.Files)
	kept, err := DDMin(indices, 1, func(subset []int) (bool, error) {
		cand := cloneCompileRequest(r.cur)
		cand.Files = make([]compiler.SourceFile, len(subset))
		for i, idx := range subset {
			cand.Files[i] = origFiles[idx]
		}
		ok, id, terr := r.testCandidate(cand)
		if ok {
			r.commit(cand, id)
		}
		return ok, terr
	})
	changed := len(kept) < before
	if changed {
		r.tracker.logf("reduce: files %d -> %d\n", before, len(kept))
	}
	return changed, err
}

// reduceAllFilesDecls runs Pass 2 across all surviving files: top-level
// declaration ddmin, multi-spec GenDecl ddmin, and unused import pruning.
func (r *compileReducer) reduceAllFilesDecls() (bool, error) {
	anyChanged := false
	for fi := 0; fi < len(r.cur.Files); fi++ {
		sf := r.cur.Files[fi]
		fset := token.NewFileSet()
		baseFile, err := parser.ParseFile(fset, sf.Name, sf.Contents(), parser.ParseComments)
		if err != nil {
			c, lerr := r.reduceUnparseableFileLines(fi)
			if c {
				anyChanged = true
			}
			if lerr != nil {
				return anyChanged, lerr
			}
			continue
		}
		skipAuto := computeSkipAutoPruneImports(baseFile)

		c, err := r.reduceTopLevelDecls(fi, skipAuto)
		if c {
			anyChanged = true
		}
		if err != nil {
			return anyChanged, err
		}

		c, err = r.reduceGenDeclSpecs(fi, skipAuto)
		if c {
			anyChanged = true
		}
		if err != nil {
			return anyChanged, err
		}

		c, err = r.reduceImports(fi)
		if c {
			anyChanged = true
		}
		if err != nil {
			return anyChanged, err
		}
	}
	return anyChanged, nil
}

// reduceAllFilesBodies runs Pass 3 across all surviving files: function body
// hollowing, statement/block ddmin, and follow-up import pruning.
func (r *compileReducer) reduceAllFilesBodies() (bool, error) {
	anyChanged := false
	for fi := 0; fi < len(r.cur.Files); fi++ {
		sf := r.cur.Files[fi]
		fset := token.NewFileSet()
		baseFile, err := parser.ParseFile(fset, sf.Name, sf.Contents(), parser.ParseComments)
		if err != nil {
			continue
		}
		skipAuto := computeSkipAutoPruneImports(baseFile)

		c, err := r.reduceFuncBodies(fi, skipAuto)
		if c {
			anyChanged = true
		}
		if err != nil {
			return anyChanged, err
		}
		if c {
			ic, ierr := r.reduceImports(fi)
			if ic {
				anyChanged = true
			}
			if ierr != nil {
				return anyChanged, ierr
			}
		}
	}
	return anyChanged, nil
}

func (r *compileReducer) reduceTopLevelDecls(fileIdx int, skipAuto map[string]bool) (bool, error) {
	sf := r.cur.Files[fileIdx]
	baseSrc := bytes.Clone(sf.Contents())
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, sf.Name, baseSrc, parser.ParseComments)
	if err != nil {
		return false, nil
	}

	var nonImportIndices []int
	for i, d := range f.Decls {
		if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.IMPORT {
			continue
		}
		nonImportIndices = append(nonImportIndices, i)
	}
	if len(nonImportIndices) == 0 {
		return false, nil
	}

	before := len(nonImportIndices)
	kept, derr := DDMin(nonImportIndices, 0, func(subset []int) (bool, error) {
		keepSet := make(map[int]bool, len(subset))
		for _, idx := range subset {
			keepSet[idx] = true
		}
		pfset := token.NewFileSet()
		pf, perr := parser.ParseFile(pfset, sf.Name, baseSrc, parser.ParseComments)
		if perr != nil {
			return false, nil
		}
		cmap := ast.NewCommentMap(pfset, pf, pf.Comments)
		newDecls := make([]ast.Decl, 0, len(pf.Decls))
		for i, d := range pf.Decls {
			if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.IMPORT {
				newDecls = append(newDecls, d)
				continue
			}
			if keepSet[i] {
				newDecls = append(newDecls, d)
			}
		}
		pf.Decls = newDecls
		pruneUnusedImports(pf, skipAuto)
		out, ferr := formatASTFile(pfset, pf, cmap)
		if ferr != nil {
			return false, nil
		}
		return r.testFileSource(fileIdx, out)
	})
	changed := len(kept) < before
	if changed {
		r.tracker.logf("reduce: %s decls %d -> %d\n", sf.Name, before, len(kept))
	}
	return changed, derr
}

func (r *compileReducer) reduceGenDeclSpecs(fileIdx int, skipAuto map[string]bool) (bool, error) {
	changed := false
	for declOrdinal := 0; ; declOrdinal++ {
		sf := r.cur.Files[fileIdx]
		baseSrc := bytes.Clone(sf.Contents())
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, sf.Name, baseSrc, parser.ParseComments)
		if err != nil {
			return changed, nil
		}
		declIdx := nthNonImportGenDecl(f, declOrdinal)
		if declIdx < 0 {
			break
		}
		gd := f.Decls[declIdx].(*ast.GenDecl)
		if len(gd.Specs) <= 1 {
			continue
		}
		specIndices := make([]int, len(gd.Specs))
		for i := range specIndices {
			specIndices[i] = i
		}
		before := len(specIndices)
		kept, derr := DDMin(specIndices, 1, func(subset []int) (bool, error) {
			keepSet := make(map[int]bool, len(subset))
			for _, idx := range subset {
				keepSet[idx] = true
			}
			pfset := token.NewFileSet()
			pf, perr := parser.ParseFile(pfset, sf.Name, baseSrc, parser.ParseComments)
			if perr != nil {
				return false, nil
			}
			cmap := ast.NewCommentMap(pfset, pf, pf.Comments)
			pgd := pf.Decls[declIdx].(*ast.GenDecl)
			newSpecs := make([]ast.Spec, 0, len(subset))
			for i, sp := range pgd.Specs {
				if keepSet[i] {
					newSpecs = append(newSpecs, sp)
				}
			}
			pgd.Specs = newSpecs
			pruneUnusedImports(pf, skipAuto)
			out, ferr := formatASTFile(pfset, pf, cmap)
			if ferr != nil {
				return false, nil
			}
			return r.testFileSource(fileIdx, out)
		})
		if len(kept) < before {
			changed = true
		}
		if derr != nil {
			return changed, derr
		}
	}
	return changed, nil
}

func (r *compileReducer) reduceImports(fileIdx int) (bool, error) {
	sf := r.cur.Files[fileIdx]
	baseSrc := bytes.Clone(sf.Contents())
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, sf.Name, baseSrc, parser.ParseComments)
	if err != nil {
		return false, nil
	}

	type impRef struct{ declIdx, specIdx int }
	var refs []impRef
	for di, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.IMPORT {
			continue
		}
		for si := range gd.Specs {
			refs = append(refs, impRef{declIdx: di, specIdx: si})
		}
	}
	if len(refs) == 0 {
		return false, nil
	}

	before := len(refs)
	kept, derr := DDMin(refs, 0, func(subset []impRef) (bool, error) {
		keep := make(map[impRef]bool, len(subset))
		for _, ref := range subset {
			keep[ref] = true
		}
		pfset := token.NewFileSet()
		pf, perr := parser.ParseFile(pfset, sf.Name, baseSrc, parser.ParseComments)
		if perr != nil {
			return false, nil
		}
		cmap := ast.NewCommentMap(pfset, pf, pf.Comments)
		newDecls := make([]ast.Decl, 0, len(pf.Decls))
		for di, d := range pf.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.IMPORT {
				newDecls = append(newDecls, d)
				continue
			}
			newSpecs := make([]ast.Spec, 0, len(gd.Specs))
			for si, sp := range gd.Specs {
				if keep[impRef{declIdx: di, specIdx: si}] {
					newSpecs = append(newSpecs, sp)
				}
			}
			if len(newSpecs) > 0 {
				gd.Specs = newSpecs
				newDecls = append(newDecls, gd)
			}
		}
		pf.Decls = newDecls
		out, ferr := formatASTFile(pfset, pf, cmap)
		if ferr != nil {
			return false, nil
		}
		return r.testFileSource(fileIdx, out)
	})
	return len(kept) < before, derr
}

func (r *compileReducer) reduceUnparseableFileLines(fileIdx int) (bool, error) {
	src := r.cur.Files[fileIdx].Contents()
	lines := strings.SplitAfter(string(src), "\n")
	if len(lines) <= 1 {
		return false, nil
	}
	before := len(lines)
	kept, err := DDMin(lines, 1, func(subset []string) (bool, error) {
		joined := []byte(strings.Join(subset, ""))
		return r.testFileSource(fileIdx, joined)
	})
	return len(kept) < before, err
}

// reduceDepExports runs Pass 4: prunes unreferenced DepExports, Embeds, and
// AsmGlobalDefs so the final minimized bundle is compact and self-contained.
func (r *compileReducer) reduceDepExports() (bool, error) {
	changed := false

	if len(r.cur.DepExports) > 0 {
		before := len(r.cur.DepExports)
		// Fast path: try keeping only packages directly imported by surviving files.
		direct := collectDirectImportPaths(r.cur.Files)
		if len(direct) > 0 && len(direct) < len(r.cur.DepExports) {
			cand := cloneCompileRequest(r.cur)
			pruned := make(map[string][]byte, len(direct))
			for p := range direct {
				if data, ok := cand.DepExports[p]; ok {
					pruned[p] = data
				}
			}
			if len(pruned) < len(cand.DepExports) {
				cand.DepExports = pruned
				ok, id, err := r.testCandidate(cand)
				if err != nil {
					return changed, err
				}
				if ok {
					r.commit(cand, id)
					changed = true
				}
			}
		}

		if len(r.cur.DepExports) > 0 {
			keys := slices.Sorted(maps.Keys(r.cur.DepExports))
			origExports := maps.Clone(r.cur.DepExports)
			kept, err := DDMin(keys, 0, func(subset []string) (bool, error) {
				cand := cloneCompileRequest(r.cur)
				if len(subset) == 0 {
					cand.DepExports = nil
				} else {
					m := make(map[string][]byte, len(subset))
					for _, k := range subset {
						m[k] = origExports[k]
					}
					cand.DepExports = m
				}
				ok, id, terr := r.testCandidate(cand)
				if ok {
					r.commit(cand, id)
				}
				return ok, terr
			})
			if len(kept) < before {
				changed = true
				r.tracker.logf("reduce: dep_exports %d -> %d\n", before, len(kept))
			}
			if err != nil {
				return changed, err
			}
		}
	}

	if len(r.cur.Embeds) > 0 {
		before := len(r.cur.Embeds)
		keys := slices.Sorted(maps.Keys(r.cur.Embeds))
		origEmbeds := maps.Clone(r.cur.Embeds)
		kept, err := DDMin(keys, 0, func(subset []string) (bool, error) {
			cand := cloneCompileRequest(r.cur)
			if len(subset) == 0 {
				cand.Embeds = nil
			} else {
				m := make(map[string][]byte, len(subset))
				for _, k := range subset {
					m[k] = origEmbeds[k]
				}
				cand.Embeds = m
			}
			ok, id, terr := r.testCandidate(cand)
			if ok {
				r.commit(cand, id)
			}
			return ok, terr
		})
		if len(kept) < before {
			changed = true
		}
		if err != nil {
			return changed, err
		}
	}

	if len(r.cur.AsmGlobalDefs) > 0 {
		before := len(r.cur.AsmGlobalDefs)
		origDefs := slices.Clone(r.cur.AsmGlobalDefs)
		kept, err := DDMin(origDefs, 0, func(subset []string) (bool, error) {
			cand := cloneCompileRequest(r.cur)
			cand.AsmGlobalDefs = slices.Clone(subset)
			ok, id, terr := r.testCandidate(cand)
			if ok {
				r.commit(cand, id)
			}
			return ok, terr
		})
		if len(kept) < before {
			changed = true
		}
		if err != nil {
			return changed, err
		}
	}

	return changed, nil
}

func collectDirectImportPaths(files []compiler.SourceFile) map[string]bool {
	out := make(map[string]bool)
	for _, sf := range files {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, sf.Name, sf.Contents(), parser.ImportsOnly)
		if err != nil {
			continue
		}
		for _, imp := range f.Imports {
			if p, err := strconv.Unquote(imp.Path.Value); err == nil {
				out[p] = true
			}
		}
	}
	return out
}
