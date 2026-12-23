package packages

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/scanner"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

type buildContext struct {
	goos       string
	goarch     string
	tags       map[string]bool
	overlay    map[string][]byte // Cleaned abs path -> content (nil means deleted)
	overlayDir map[string][]string
}

func newBuildContext(cfg *Config, goMinor int) *buildContext {
	goos := runtime.GOOS
	goarch := runtime.GOARCH
	var spec *target.Spec
	if cfg != nil && cfg.Target != nil {
		spec = cfg.Target
		if spec.GOOS != "" {
			goos = spec.GOOS
		}
		if spec.GOARCH != "" {
			goarch = spec.GOARCH
		}
	}

	tags := make(map[string]bool, 48)
	tags[goos] = true
	tags[goarch] = true
	tags["gc"] = true
	tags["llgo"] = true
	if isUnixOS(goos) {
		tags["unix"] = true
	}

	cgoEnv := strings.TrimSpace(os.Getenv("CGO_ENABLED"))
	switch cgoEnv {
	case "0":
	case "bindings":
		tags["cgobindings"] = true
	default:
		isWasm := (spec != nil && spec.IsWasm()) || goarch == "wasm"
		isEmb := spec != nil && spec.IsEmbedded()
		if !isWasm && !isEmb {
			tags["cgo"] = true
		}
	}

	// Match official Go default buildcfg GOEXPERIMENT tags so unmodified GOROOT
	// standard library packages select identical source files.
	switch goarch {
	case "amd64", "arm64", "loong64", "ppc64", "ppc64le", "riscv64":
		tags["goexperiment.regabiwrappers"] = true
		tags["goexperiment.regabiargs"] = true
	}
	if goMinor > 0 && goMinor <= 24 {
		tags["goexperiment.coverageredesign"] = true
	}
	if goMinor == 24 || goMinor == 25 {
		tags["goexperiment.aliastypeparams"] = true
		tags["goexperiment.swissmap"] = true
		tags["goexperiment.synchashtriemap"] = true
	}
	if goMinor >= 27 {
		tags["goexperiment.jsonv2"] = true
	}
	if goexp := strings.TrimSpace(os.Getenv("GOEXPERIMENT")); goexp != "" {
		for _, tok := range strings.Split(goexp, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "" {
				continue
			}
			if strings.HasPrefix(tok, "no") {
				delete(tags, "goexperiment."+strings.TrimPrefix(tok, "no"))
			} else {
				tags["goexperiment."+tok] = true
			}
		}
	}

	maxMinor := goMinor
	if maxMinor < 24 {
		maxMinor = 24
	}
	for m := 1; m <= maxMinor; m++ {
		tags["go1."+strconv.Itoa(m)] = true
	}

	if spec != nil {
		for _, bt := range spec.BuildTags {
			if bt != "" {
				tags[bt] = true
			}
		}
	}
	if cfg != nil {
		for _, bt := range cfg.BuildTags {
			if bt != "" {
				tags[bt] = true
			}
		}
	}

	// Normalize overlay keys to cleaned absolute paths and index by parent dir.
	baseDir := ""
	if cfg != nil && cfg.Dir != "" {
		if abs, err := filepath.Abs(cfg.Dir); err == nil {
			baseDir = abs
		}
	}
	if baseDir == "" {
		baseDir, _ = os.Getwd()
	}
	overlay := make(map[string][]byte)
	overlayDir := make(map[string][]string)
	if cfg != nil {
		for k, v := range cfg.Overlay {
			p := k
			if !filepath.IsAbs(p) {
				p = filepath.Join(baseDir, p)
			}
			p = filepath.Clean(p)
			overlay[p] = v
			d := filepath.Dir(p)
			overlayDir[d] = append(overlayDir[d], filepath.Base(p))
		}
		for d := range overlayDir {
			slices.Sort(overlayDir[d])
			overlayDir[d] = slices.Compact(overlayDir[d])
		}
	}

	return &buildContext{
		goos:       goos,
		goarch:     goarch,
		tags:       tags,
		overlay:    overlay,
		overlayDir: overlayDir,
	}
}

func (bc *buildContext) readFile(path string) ([]byte, error) {
	clean := filepath.Clean(path)
	if data, ok := bc.overlay[clean]; ok {
		if data == nil {
			return nil, os.ErrNotExist
		}
		return data, nil
	}
	return os.ReadFile(clean)
}

func (bc *buildContext) readFilePrefix(path string, scratch []byte) (prefix []byte, full bool, err error) {
	clean := filepath.Clean(path)
	if data, ok := bc.overlay[clean]; ok {
		if data == nil {
			return nil, true, os.ErrNotExist
		}
		return data, true, nil
	}
	f, err := os.Open(clean)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	n, rerr := io.ReadFull(f, scratch)
	if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
		return scratch[:n], true, nil
	}
	if rerr != nil {
		return nil, false, rerr
	}
	return scratch[:n], false, nil
}
func (bc *buildContext) hasOverlayInDir(dir string) bool {
	return len(bc.overlayDir[filepath.Clean(dir)]) > 0
}

// listDirFiles returns sorted non-directory filenames in dir, merging virtual
// overlay additions and hiding nil-deleted overlay paths.
func (bc *buildContext) listDirFiles(dir string) ([]string, error) {
	cleanDir := filepath.Clean(dir)
	seen := make(map[string]bool)
	entries, err := os.ReadDir(cleanDir)
	if err != nil && len(bc.overlayDir[cleanDir]) == 0 {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		full := filepath.Join(cleanDir, name)
		if data, ok := bc.overlay[full]; ok && data == nil {
			continue
		}
		seen[name] = true
	}
	for _, name := range bc.overlayDir[cleanDir] {
		full := filepath.Join(cleanDir, name)
		if bc.overlay[full] != nil {
			seen[name] = true
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	slices.Sort(out)
	return out, nil
}

type scannedDir struct {
	pkgName         string
	goFiles         []string
	testGoFiles     []string // Internal *_test.go (package foo)
	xTestName       string   // External test package name (foo_test)
	xTestGoFiles    []string // External *_test.go (package foo_test)
	asmFiles        []string
	nativeFiles     []string
	headerFiles     []string
	embedFiles      []string
	testEmbedFiles  []string
	xTestEmbedFiles []string
	asmGlobalDefs   []string
	darwinFwks      []string
	imports         []string
	testImports     []string
	xTestImports    []string
	hasImportC      bool
	testHasImportC  bool
	xHasImportC     bool
}

func (bc *buildContext) scanDir(dir string, includeTests bool) (*scannedDir, error) {
	names, err := bc.listDirFiles(dir)
	if err != nil {
		return nil, err
	}
	sd := &scannedDir{}
	impSet := make(map[string]bool)
	testImpSet := make(map[string]bool)
	xTestImpSet := make(map[string]bool)
	fwkSet := make(map[string]bool)
	embedSet := make(map[string]bool)
	testEmbedSet := make(map[string]bool)
	xTestEmbedSet := make(map[string]bool)
	globlSet := make(map[string]bool)

	fset := token.NewFileSet()
	var scratch [8192]byte
	isDarwinTarget := bc.goos == "darwin" || bc.goos == "ios"
	for _, name := range names {
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		full := filepath.Join(dir, name)
		ext := filepath.Ext(name)

		switch {
		case ext == ".go":
			isTest := strings.HasSuffix(name, "_test.go")
			if isTest && !includeTests {
				continue
			}
			if !bc.matchFilenameSuffix(name) {
				continue
			}
			src, isFull, err := bc.readFilePrefix(full, scratch[:])
			if err != nil {
				return nil, fmt.Errorf("packages: read %s: %w", full, err)
			}
			if !bc.matchBuildConstraints(src) {
				continue
			}
			af, err := parser.ParseFile(fset, full, src, parser.ImportsOnly)
			if !isFull && (err != nil || !importsCompleteInPrefix(fset, af, src)) {
				// Header / import block was truncated or reached EOF before the first
				// non-import top-level declaration; read the full file so no trailing
				// import declaration can ever be missed.
				src, err = bc.readFile(full)
				if err != nil {
					return nil, fmt.Errorf("packages: read %s: %w", full, err)
				}
				isFull = true
				af, err = parser.ParseFile(fset, full, src, parser.ImportsOnly)
			}
			if err != nil {
				return nil, fmt.Errorf("packages: parse header %s: %w", full, err)
			}
			pkgName := ""
			if af.Name != nil {
				pkgName = af.Name.Name
			}
			if pkgName == "" || pkgName == "documentation" {
				continue
			}

			var targetImp map[string]bool
			var targetEmbed map[string]bool
			var targetC *bool
			if isTest && strings.HasSuffix(pkgName, "_test") {
				if sd.xTestName == "" {
					sd.xTestName = pkgName
				} else if sd.xTestName != pkgName {
					return nil, fmt.Errorf("packages: found conflicting test packages %s and %s in %s", sd.xTestName, pkgName, dir)
				}
				sd.xTestGoFiles = append(sd.xTestGoFiles, full)
				targetImp = xTestImpSet
				targetEmbed = xTestEmbedSet
				targetC = &sd.xHasImportC
			} else if isTest {
				if sd.pkgName == "" {
					sd.pkgName = pkgName
				} else if sd.pkgName != pkgName {
					return nil, fmt.Errorf("packages: found conflicting packages %s and %s in %s", sd.pkgName, pkgName, dir)
				}
				sd.testGoFiles = append(sd.testGoFiles, full)
				targetImp = testImpSet
				targetEmbed = testEmbedSet
				targetC = &sd.testHasImportC
			} else {
				if sd.pkgName == "" {
					sd.pkgName = pkgName
				} else if sd.pkgName != pkgName {
					return nil, fmt.Errorf("packages: found conflicting packages %s and %s in %s", sd.pkgName, pkgName, dir)
				}
				sd.goFiles = append(sd.goFiles, full)
				targetImp = impSet
				targetEmbed = embedSet
				targetC = &sd.hasImportC
			}

			hasEmbedImport := false
			hasUnsafeOrC := false
			for _, ispec := range af.Imports {
				ip, uerr := strconv.Unquote(ispec.Path.Value)
				if uerr != nil || ip == "" {
					continue
				}
				if ip == "C" {
					*targetC = true
					hasUnsafeOrC = true
					continue
				}
				if ip == "embed" {
					hasEmbedImport = true
				} else if ip == "unsafe" {
					hasUnsafeOrC = true
				}
				targetImp[ip] = true
			}

			// Read remainder of large files ONLY when full-file directive scanning
			// is actually needed (//go:embed requires importing "embed"; Darwin
			// //go:cgo_import_dynamic requires unsafe/C on Darwin targets).
			if !isFull && (hasEmbedImport || (isDarwinTarget && hasUnsafeOrC)) {
				fullSrc, rerr := bc.readFile(full)
				if rerr != nil {
					return nil, fmt.Errorf("packages: read %s: %w", full, rerr)
				}
				src = fullSrc
			}

			wantFwk := isDarwinTarget && bytes.Contains(src, []byte("//go:cgo_import_dynamic "))
			wantEmbed := hasEmbedImport && bytes.Contains(src, []byte("//go:embed "))
			if wantFwk || wantEmbed {
				fwks, embedPats, serr := scanFileDirectiveComments(full, src, wantFwk, wantEmbed)
				if serr != nil {
					return nil, fmt.Errorf("packages: %s: %w", full, serr)
				}
				for _, fwk := range fwks {
					fwkSet[fwk] = true
				}
				for _, pat := range embedPats {
					matched, merr := bc.expandEmbedPattern(dir, pat)
					if merr != nil {
						return nil, fmt.Errorf("packages: %s: %w", full, merr)
					}
					for _, mf := range matched {
						targetEmbed[mf] = true
					}
				}
			}

		case ext == ".s":
			if !bc.matchFilenameSuffix(name) {
				continue
			}
			src, err := bc.readFile(full)
			if err != nil {
				return nil, fmt.Errorf("packages: read %s: %w", full, err)
			}
			if !bc.matchBuildConstraints(src) {
				continue
			}
			sd.asmFiles = append(sd.asmFiles, full)
			for _, sym := range extractAsmGlobalDefs(src) {
				globlSet[sym] = true
			}

		case isNativeSourceExt(ext):
			base := strings.TrimSuffix(name, ext)
			if strings.HasSuffix(base, "_test") {
				continue
			}
			if !bc.matchFilenameSuffix(name) {
				continue
			}
			src, err := bc.readFile(full)
			if err != nil {
				return nil, fmt.Errorf("packages: read %s: %w", full, err)
			}
			if !bc.matchBuildConstraints(src) {
				continue
			}
			sd.nativeFiles = append(sd.nativeFiles, full)

		case isNativeHeaderExt(ext):
			sd.headerFiles = append(sd.headerFiles, full)
		}
	}

	sd.imports = sortedKeys(impSet)
	sd.testImports = sortedKeys(testImpSet)
	sd.xTestImports = sortedKeys(xTestImpSet)
	sd.darwinFwks = sortedKeys(fwkSet)
	sd.embedFiles = sortedKeys(embedSet)
	sd.testEmbedFiles = sortedKeys(testEmbedSet)
	sd.xTestEmbedFiles = sortedKeys(xTestEmbedSet)
	sd.asmGlobalDefs = sortedKeys(globlSet)
	return sd, nil
}

func (bc *buildContext) matchFilenameSuffix(name string) bool {
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	base = strings.TrimSuffix(base, "_test")
	parts := strings.Split(base, "_")
	if len(parts) < 2 {
		return true
	}
	last := parts[len(parts)-1]
	prev := ""
	if len(parts) >= 3 {
		prev = parts[len(parts)-2]
	}

	if knownArch[last] {
		if last != bc.goarch {
			return false
		}
		if prev != "" && knownOS[prev] && prev != bc.goos {
			return false
		}
		if prev == "unix" && !bc.tags["unix"] {
			return false
		}
		return true
	}
	if knownOS[last] {
		return last == bc.goos
	}
	if last == "unix" {
		return bc.tags["unix"]
	}
	return true
}

// matchBuildConstraints evaluates leading //go:build (preferred) or // +build
// directives before the package clause / first non-comment statement.
func (bc *buildContext) matchBuildConstraints(src []byte) bool {
	var goBuild constraint.Expr
	var plusBuilds []constraint.Expr
	inBlockComment := false

	for _, rawLine := range bytes.Split(src, []byte("\n")) {
		line := strings.TrimSpace(string(rawLine))
		if inBlockComment {
			if idx := strings.Index(line, "*/"); idx >= 0 {
				inBlockComment = false
			}
			continue
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "/*") {
			if !strings.Contains(line[2:], "*/") {
				inBlockComment = true
			}
			continue
		}
		if strings.HasPrefix(line, "//") {
			if constraint.IsGoBuild(line) {
				if ex, err := constraint.Parse(line); err == nil {
					goBuild = ex
				}
			} else if constraint.IsPlusBuild(line) {
				if ex, err := constraint.Parse(line); err == nil {
					plusBuilds = append(plusBuilds, ex)
				}
			}
			continue
		}
		// Reached first code token (e.g. `package ...` or C preprocessor/declaration).
		break
	}

	eval := func(tag string) bool { return bc.tags[tag] }
	if goBuild != nil {
		return goBuild.Eval(eval)
	}
	for _, ex := range plusBuilds {
		if !ex.Eval(eval) {
			return false
		}
	}
	return true
}

func isNativeSourceExt(ext string) bool {
	if ext == ".S" {
		return true
	}
	switch strings.ToLower(ext) {
	case ".c", ".cc", ".cpp", ".cxx", ".m", ".mm", ".asm":
		return true
	}
	return false
}

func isNativeHeaderExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".h", ".hh", ".hpp", ".hxx":
		return true
	}
	return false
}

var (
	globlRe     = regexp.MustCompile(`(?m)^\s*GLOBL\s+([^\s,(]+)\s*\(SB\)`)
	frameworkRe = regexp.MustCompile(`/System/Library/Frameworks/([A-Za-z0-9_]+)\.framework/`)
)

func extractAsmGlobalDefs(src []byte) []string {
	matches := globlRe.FindAllSubmatch(src, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(matches))
	for _, m := range matches {
		sym := strings.TrimSpace(string(m[1]))
		sym = strings.TrimPrefix(sym, "·")
		if sym != "" {
			seen[sym] = true
		}
	}
	return sortedKeys(seen)
}

func extractDarwinFramework(comment string) string {
	m := frameworkRe.FindStringSubmatch(comment)
	if len(m) >= 2 {
		return m[1]
	}
	return ""
}

// importsCompleteInPrefix reports whether the truncated prefix definitely
// reached a non-import top-level token (func/type/var/const) after the package
// clause and all parsed imports. Per Go grammar, no import declarations can
// appear after the first top-level declaration.
func importsCompleteInPrefix(fset *token.FileSet, af *ast.File, src []byte) bool {
	if af == nil || !af.Package.IsValid() {
		return false
	}
	tf := fset.File(af.Package)
	if tf == nil {
		return false
	}
	endPos := af.Name.End()
	if n := len(af.Decls); n > 0 {
		endPos = af.Decls[n-1].End()
	}
	off := tf.Offset(endPos)
	if off < 0 || off >= len(src) {
		return false
	}
	tail := src[off:]
	tmpFset := token.NewFileSet()
	tmpFile := tmpFset.AddFile("", tmpFset.Base(), len(tail))
	var s scanner.Scanner
	s.Init(tmpFile, tail, nil, 0)
	for {
		_, tok, _ := s.Scan()
		switch tok {
		case token.SEMICOLON:
			continue
		case token.EOF, token.IMPORT, token.ILLEGAL:
			return false
		default:
			return true
		}
	}
}

// scanFileDirectiveComments lexes a Go file without constructing an AST so
// //go:embed and //go:cgo_import_dynamic directives anywhere in the file are
// discovered accurately while string literals and block comments are skipped.
func scanFileDirectiveComments(filename string, src []byte, wantFwk, wantEmbed bool) (fwks, embedPats []string, err error) {
	fset := token.NewFileSet()
	file := fset.AddFile(filename, fset.Base(), len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, scanner.ScanComments)
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok != token.COMMENT {
			continue
		}
		if wantFwk && strings.HasPrefix(lit, "//go:cgo_import_dynamic ") {
			if fwk := extractDarwinFramework(lit); fwk != "" {
				fwks = append(fwks, fwk)
			}
		} else if wantEmbed && strings.HasPrefix(lit, "//go:embed ") {
			pats, perr := parseEmbedLine(strings.TrimPrefix(lit, "//go:embed "))
			if perr != nil {
				return nil, nil, perr
			}
			embedPats = append(embedPats, pats...)
		}
	}
	return fwks, embedPats, nil
}

// parseEmbedLine parses space-separated (optionally double-quoted or backtick-quoted)
// patterns after `//go:embed `.
func parseEmbedLine(s string) ([]string, error) {
	var patterns []string
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r') {
			i++
		}
		if i >= len(s) {
			break
		}
		switch s[i] {
		case '"':
			end := i + 1
			for end < len(s) {
				if s[end] == '\\' && end+1 < len(s) {
					end += 2
					continue
				}
				if s[end] == '"' {
					break
				}
				end++
			}
			if end >= len(s) {
				return nil, fmt.Errorf("invalid //go:embed pattern: unterminated quote")
			}
			u, err := strconv.Unquote(s[i : end+1])
			if err != nil {
				return nil, fmt.Errorf("invalid //go:embed pattern: %w", err)
			}
			patterns = append(patterns, u)
			i = end + 1
		case '`':
			end := strings.IndexByte(s[i+1:], '`')
			if end < 0 {
				return nil, fmt.Errorf("invalid //go:embed pattern: unterminated raw quote")
			}
			patterns = append(patterns, s[i+1:i+1+end])
			i = i + 2 + end
		default:
			start := i
			for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' {
				i++
			}
			patterns = append(patterns, s[start:i])
		}
	}
	return patterns, nil
}

// expandEmbedPattern expands one //go:embed pattern relative to pkgDir following
// Go embed rules (supporting `all:` prefix, globs, directories, Config.Overlay
// virtual additions/deletions, and rejecting `..`).
func (bc *buildContext) expandEmbedPattern(pkgDir, pat string) ([]string, error) {
	all := false
	if strings.HasPrefix(pat, "all:") {
		all = true
		pat = strings.TrimPrefix(pat, "all:")
	}
	if pat == "" || strings.HasPrefix(pat, "/") || strings.Contains(pat, "\\") {
		return nil, fmt.Errorf("invalid //go:embed pattern %q", pat)
	}
	cleaned := path.Clean(pat)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return nil, fmt.Errorf("invalid //go:embed pattern %q", pat)
	}
	if _, err := path.Match(cleaned, ""); err != nil {
		return nil, fmt.Errorf("invalid //go:embed glob %q: %w", pat, err)
	}

	rootFS := bc.embedFS(pkgDir)
	matches, err := fs.Glob(rootFS, cleaned)
	if err != nil {
		return nil, fmt.Errorf("expand //go:embed %q: %w", pat, err)
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("pattern %s: no matching files found", pat)
	}

	var files []string
	for _, m := range matches {
		info, err := fs.Stat(rootFS, m)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			files = append(files, m)
			continue
		}
		err = fs.WalkDir(rootFS, m, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			if p == m {
				return nil
			}
			base := path.Base(p)
			if !all && (strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_")) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				// Skip nested modules inside embedded directories per Go embed spec.
				if _, merr := fs.Stat(rootFS, path.Join(p, "go.mod")); merr == nil {
					return fs.SkipDir
				}
				return nil
			}
			files = append(files, p)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("pattern %s: no matching files found", pat)
	}
	slices.Sort(files)
	return slices.Compact(files), nil
}

func (bc *buildContext) embedFS(pkgDir string) fs.FS {
	disk := os.DirFS(pkgDir)
	if bc == nil || len(bc.overlay) == 0 {
		return disk
	}
	return &overlayDirFS{
		root:    filepath.Clean(pkgDir),
		disk:    disk,
		overlay: bc.overlay,
	}
}

type overlayDirFS struct {
	root    string
	disk    fs.FS
	overlay map[string][]byte
}

func (o *overlayDirFS) absPath(name string) (string, error) {
	if !fs.ValidPath(name) {
		return "", &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if name == "." {
		return o.root, nil
	}
	return filepath.Join(o.root, filepath.FromSlash(name)), nil
}

func (o *overlayDirFS) hasVirtualDir(absDir string) bool {
	for k, data := range o.overlay {
		if data != nil && isSubpath(absDir, k) {
			return true
		}
	}
	return false
}

func (o *overlayDirFS) Stat(name string) (fs.FileInfo, error) {
	abs, err := o.absPath(name)
	if err != nil {
		return nil, err
	}
	if data, ok := o.overlay[abs]; ok {
		if data == nil {
			return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
		}
		return overlayFileInfo{name: path.Base(name), size: int64(len(data))}, nil
	}
	if o.hasVirtualDir(abs) {
		return overlayFileInfo{name: path.Base(name), dir: true}, nil
	}
	return fs.Stat(o.disk, name)
}

func (o *overlayDirFS) ReadDir(name string) ([]fs.DirEntry, error) {
	abs, err := o.absPath(name)
	if err != nil {
		return nil, err
	}
	if data, ok := o.overlay[abs]; ok {
		if data == nil {
			return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
		}
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}

	entries := make(map[string]fs.DirEntry)
	diskEntries, derr := fs.ReadDir(o.disk, name)
	if derr != nil && !o.hasVirtualDir(abs) {
		return nil, derr
	}
	for _, e := range diskEntries {
		childAbs := filepath.Join(abs, e.Name())
		if data, ok := o.overlay[childAbs]; ok && data == nil {
			continue
		}
		entries[e.Name()] = e
	}
	for k, data := range o.overlay {
		if data == nil || !isSubpath(abs, k) {
			continue
		}
		if filepath.Dir(k) == abs {
			base := filepath.Base(k)
			entries[base] = fs.FileInfoToDirEntry(overlayFileInfo{name: base, size: int64(len(data))})
			continue
		}
		rel, rerr := filepath.Rel(abs, k)
		if rerr != nil || rel == "." {
			continue
		}
		seg := strings.Split(filepath.ToSlash(rel), "/")[0]
		if seg != "" && seg != "." && seg != ".." {
			if _, exists := entries[seg]; !exists {
				entries[seg] = fs.FileInfoToDirEntry(overlayFileInfo{name: seg, dir: true})
			}
		}
	}
	out := make([]fs.DirEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b fs.DirEntry) int {
		return strings.Compare(a.Name(), b.Name())
	})
	return out, nil
}

func (o *overlayDirFS) Open(name string) (fs.File, error) {
	abs, err := o.absPath(name)
	if err != nil {
		return nil, err
	}
	if data, ok := o.overlay[abs]; ok {
		if data == nil {
			return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
		}
		return &overlayMemFile{
			r:    bytes.NewReader(data),
			info: overlayFileInfo{name: path.Base(name), size: int64(len(data))},
		}, nil
	}
	if info, serr := o.Stat(name); serr == nil && info.IsDir() {
		return &overlayMemDir{ofs: o, name: name, info: info}, nil
	}
	return o.disk.Open(name)
}

type overlayFileInfo struct {
	name string
	size int64
	dir  bool
}

func (fi overlayFileInfo) Name() string { return fi.name }
func (fi overlayFileInfo) Size() int64  { return fi.size }
func (fi overlayFileInfo) Mode() fs.FileMode {
	if fi.dir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}
func (fi overlayFileInfo) ModTime() time.Time { return time.Time{} }
func (fi overlayFileInfo) IsDir() bool        { return fi.dir }
func (fi overlayFileInfo) Sys() any           { return nil }

type overlayMemFile struct {
	r    *bytes.Reader
	info overlayFileInfo
}

func (f *overlayMemFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *overlayMemFile) Read(p []byte) (int, error) { return f.r.Read(p) }
func (f *overlayMemFile) Close() error               { return nil }

type overlayMemDir struct {
	ofs     *overlayDirFS
	name    string
	info    fs.FileInfo
	entries []fs.DirEntry
	offset  int
	loaded  bool
}

func (d *overlayMemDir) Stat() (fs.FileInfo, error) { return d.info, nil }
func (d *overlayMemDir) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.name, Err: fs.ErrInvalid}
}
func (d *overlayMemDir) Close() error { return nil }
func (d *overlayMemDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if !d.loaded {
		var err error
		d.entries, err = d.ofs.ReadDir(d.name)
		if err != nil {
			return nil, err
		}
		d.loaded = true
	}
	if n <= 0 {
		out := d.entries[d.offset:]
		d.offset = len(d.entries)
		return out, nil
	}
	if d.offset >= len(d.entries) {
		return nil, io.EOF
	}
	end := min(d.offset+n, len(d.entries))
	out := d.entries[d.offset:end]
	d.offset = end
	return out, nil
}

// nodeSourceOverlay extracts cloned overlay contents for any file paths in a
// GraphNode that are backed by Config.Overlay so downstream consumers can read
// virtual/overridden files directly from GraphNode.SourceOverlay.
func (bc *buildContext) nodeSourceOverlay(pkgDir string, fileSlices [][]string, embedRel []string) map[string][]byte {
	if bc == nil || len(bc.overlay) == 0 {
		return nil
	}
	var out map[string][]byte
	add := func(p string) {
		clean := filepath.Clean(p)
		if data, ok := bc.overlay[clean]; ok && data != nil {
			if out == nil {
				out = make(map[string][]byte)
			}
			out[p] = slices.Clone(data)
		}
	}
	for _, files := range fileSlices {
		for _, f := range files {
			add(f)
		}
	}
	for _, rel := range embedRel {
		add(filepath.Join(pkgDir, filepath.FromSlash(rel)))
	}
	return out
}

func classifyPackageScope(pkgPath string, isStd, hasOverlay bool) directive.PackageScope {
	if pkgPath == "runtime" ||
		strings.HasPrefix(pkgPath, "runtime/internal/") ||
		strings.HasPrefix(pkgPath, "internal/runtime/") ||
		strings.HasPrefix(pkgPath, "github.com/xgo-dev/llgo/internal/runtime/") {
		return directive.ScopeRuntime
	}
	if isStd && hasOverlay {
		return directive.ScopeStdPatch
	}
	return directive.ScopeUser
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func isUnixOS(goos string) bool {
	switch goos {
	case "aix", "android", "darwin", "dragonfly", "freebsd", "hurd",
		"illumos", "ios", "linux", "netbsd", "openbsd", "solaris":
		return true
	}
	return false
}

var knownOS = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true,
	"freebsd": true, "hurd": true, "illumos": true, "ios": true,
	"js": true, "linux": true, "nacl": true, "netbsd": true,
	"openbsd": true, "plan9": true, "solaris": true, "tamago": true,
	"wasip1": true, "windows": true, "zos": true,
}

var knownArch = map[string]bool{
	"386": true, "amd64": true, "amd64p32": true, "arm": true, "armbe": true,
	"arm64": true, "arm64be": true, "loong64": true, "mips": true,
	"mipsle": true, "mips64": true, "mips64le": true, "mips64p32": true,
	"mips64p32le": true, "ppc": true, "ppc64": true, "ppc64le": true,
	"riscv": true, "riscv64": true, "s390": true, "s390x": true,
	"sparc": true, "sparc64": true, "wasm": true,
}
