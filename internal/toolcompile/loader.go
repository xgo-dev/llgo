package toolcompile

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/diskcache"
	"github.com/xgo-dev/llgo/types"
)

func computeGorootL1ActionID(
	stdPath string,
	scope directive.PackageScope,
	ptrSize, wordSize, i64Align int64,
	goos, goarch, triple string,
	cgoEnabled bool,
	buildTags, releaseTags []string,
	fileNames []string,
	fileContents [][]byte,
) [32]byte {
	h := sha256.New()
	var nbuf [8]byte
	writeU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(nbuf[:], v)
		h.Write(nbuf[:])
	}
	writeStr := func(s string) {
		writeU64(uint64(len(s)))
		h.Write([]byte(s))
	}
	writeStrList := func(list []string) {
		sorted := slices.Clone(list)
		slices.Sort(sorted)
		writeU64(uint64(len(sorted)))
		for _, item := range sorted {
			writeStr(item)
		}
	}

	h.Write([]byte(l1CacheDomain))
	writeU64(types.ExportVersion())
	writeStr(stdPath)
	writeU64(uint64(scope))
	writeU64(uint64(ptrSize))
	writeU64(uint64(wordSize))
	writeU64(uint64(i64Align))
	writeStr(goos)
	writeStr(goarch)
	writeStr(triple)
	if cgoEnabled {
		writeU64(1)
	} else {
		writeU64(0)
	}
	writeStrList(buildTags)
	writeStrList(releaseTags)
	writeU64(uint64(len(fileNames)))
	for i, name := range fileNames {
		writeStr(name)
		var content []byte
		if i < len(fileContents) {
			content = fileContents[i]
		}
		sum := sha256.Sum256(content)
		h.Write(sum[:])
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func (imp *importer) importGorootPkg(stdPath, stdDir string, scope directive.PackageScope) (*gotypes.Package, error) {
	goFiles, err := imp.matchDirGoFiles(stdDir)
	if err != nil {
		return nil, err
	}
	if len(goFiles) == 0 {
		return nil, fmt.Errorf("no buildable Go source files in %s", stdDir)
	}
	fileNames := make([]string, len(goFiles))
	fileContents := make([][]byte, len(goFiles))
	for i, gf := range goFiles {
		fileNames[i] = filepath.Base(gf)
		data, rerr := os.ReadFile(gf)
		if rerr != nil {
			return nil, rerr
		}
		fileContents[i] = data
	}

	info := imp.spec.Info()
	var effectiveTags []string
	effectiveTags = append(effectiveTags, imp.buildCtx.BuildTags...)
	effectiveTags = append(effectiveTags, imp.buildCtx.ToolTags...)
	if imp.goExperiment != "" {
		effectiveTags = append(effectiveTags, "GOEXPERIMENT="+imp.goExperiment)
	}
	actionID := computeGorootL1ActionID(
		stdPath,
		scope,
		info.PtrSize,
		info.WordSize,
		info.I64Align,
		imp.spec.GOOS,
		imp.spec.GOARCH,
		imp.spec.Triple,
		imp.buildCtx.CgoEnabled,
		effectiveTags,
		imp.buildCtx.ReleaseTags,
		fileNames,
		fileContents,
	)

	if imp.diskCache != nil {
		if ref, hit, gerr := imp.diskCache.Get(actionID); gerr == nil && hit {
			if data, rerr := os.ReadFile(ref.Path); rerr == nil && bytes.HasPrefix(data, llgoExportMagic) {
				if p, ierr := imp.metaImp.ImportExportData(stdPath, data); ierr == nil && p != nil {
					return p, nil
				}
			}
		}
	}

	tpkg, err := imp.checkSourceFiles(stdPath, stdDir, scope, goFiles, fileContents)
	if err != nil {
		return nil, err
	}
	imp.metaImp.RegisterPackage(tpkg)
	if imp.diskCache != nil {
		_, _ = imp.diskCache.PutBytes(actionID, tpkg.ExportData())
	}
	return tpkg.GoPackage(), nil
}

func (imp *importer) importFromSourceDir(
	pkgPath, dir string,
	scope directive.PackageScope,
) (*gotypes.Package, error) {
	goFiles, err := imp.matchDirGoFiles(dir)
	if err != nil {
		return nil, err
	}
	if len(goFiles) == 0 {
		return nil, fmt.Errorf("no buildable Go source files in %s", dir)
	}
	fileContents := make([][]byte, len(goFiles))
	for i, gf := range goFiles {
		data, rerr := os.ReadFile(gf)
		if rerr != nil {
			return nil, rerr
		}
		fileContents[i] = data
	}
	tpkg, err := imp.checkSourceFiles(pkgPath, dir, scope, goFiles, fileContents)
	if err != nil {
		return nil, err
	}
	imp.metaImp.RegisterPackage(tpkg)
	return tpkg.GoPackage(), nil
}

func (imp *importer) checkSourceFiles(
	pkgPath, dir string,
	scope directive.PackageScope,
	goFiles []string,
	fileContents [][]byte,
) (*types.Package, error) {
	cleanDir := filepath.Clean(dir)
	if imp.loadingDirs[cleanDir] {
		return nil, fmt.Errorf("import cycle not allowed (importing %q)", pkgPath)
	}
	imp.loadingDirs[cleanDir] = true
	defer delete(imp.loadingDirs, cleanDir)

	fieldtrack := hasGoExperiment(imp.goExperiment, "fieldtrack")
	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(goFiles))
	fileDirs := make([]*directive.FileDirectives, 0, len(goFiles))
	for i, gf := range goFiles {
		af, perr := goparser.ParseFile(fset, gf, fileContents[i], goparser.ParseComments)
		if perr != nil {
			return nil, perr
		}
		astFiles = append(astFiles, af)
		fd := directive.ParseFile(fset, af, imp.spec.GOOS, imp.spec.GOARCH, scope)
		fileDirs = append(fileDirs, filterIgnoredDirectiveDiagnostics(fd, fieldtrack))
	}

	if preDiags := checkImportPaths(fset, astFiles, false); len(preDiags) > 0 {
		d := preDiags[0]
		if d.File != "" && d.Line > 0 {
			return nil, fmt.Errorf("%s:%d:%d: %s", d.File, d.Line, d.Col, d.Message)
		}
		return nil, fmt.Errorf("%s", d.Message)
	}

	effGoVersion := ""
	if imp.goTC != nil && imp.goTC.Minor > 0 {
		effGoVersion = fmt.Sprintf("go1.%d", imp.goTC.Minor)
	}
	info := newTypesInfo(len(astFiles))
	tcfg := &types.Config{
		Target:    imp.spec,
		GoVersion: effGoVersion,
		Scope:     scope,
		Importer:  imp.metaImp,
	}
	tpkg, err := tcfg.Check(fset, pkgPath, astFiles, fileDirs, info)
	if err != nil {
		return nil, err
	}
	if postDiags := runPackagePostChecks(fset, astFiles, fileContents, fileDirs, "", scope, fieldtrack, tpkg, info, imp.spec, imp.metaImp); len(postDiags) > 0 {
		d := postDiags[0]
		if d.File != "" && d.Line > 0 {
			return nil, fmt.Errorf("%s:%d:%d: %s", d.File, d.Line, d.Col, d.Message)
		}
		return nil, fmt.Errorf("%s", d.Message)
	}
	return tpkg, nil
}

func (imp *importer) matchDirGoFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var matched []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		ok, merr := imp.buildCtx.MatchFile(dir, name)
		if merr != nil {
			continue
		}
		if ok {
			matched = append(matched, filepath.Join(dir, name))
		}
	}
	slices.Sort(matched)
	return matched, nil
}

func dirHasGoFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") && !strings.HasPrefix(name, ".") {
			return true
		}
	}
	return false
}

func writeFileAtomic(dst string, data []byte) error {
	parent := filepath.Dir(dst)
	if parent != "" && parent != "." {
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return err
		}
	}
	return diskcache.PublishFile(dst, data, 0o644)
}
