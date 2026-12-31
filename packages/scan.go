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
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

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
		if spec.IsBareMetal() {
			// Legacy TinyGo board JSONs may carry a host "goos" (e.g. "linux")
			// alongside bare-metal/freestanding metadata (baremetal tag, none/elf
			// triple, or embedded libc like picolibc/newlib); normalize effective
			// GOOS so host *_<os>.go files and host OS/unix tags are never selected.
			goos = "none"
		}
	}
	isBareMetal := goos == "none"

	tags := make(map[string]bool, 48)
	tags[goos] = true
	tags[goarch] = true
	tags["gc"] = true
	tags["llgo"] = true
	if isUnixOS(goos) {
		tags["unix"] = true
	}
	if isBareMetal {
		tags["baremetal"] = true
		tags["embedded"] = true
		tags["freestanding"] = true
	}

	cgoEnv := strings.TrimSpace(os.Getenv("CGO_ENABLED"))
	switch cgoEnv {
	case "0":
	case "bindings":
		tags["cgobindings"] = true
	default:
		isWasm := spec.IsWasm() || goarch == "wasm"
		if !isWasm && !isBareMetal {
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
			if bt == "" || (isBareMetal && isMaskedBareMetalTag(bt, goarch)) {
				continue
			}
			tags[bt] = true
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

			wantFwk := isDarwinTarget && bytes.Contains(src, []byte("//go:cgo_import_dynamic"))
			wantEmbed := hasEmbedImport && bytes.Contains(src, []byte("//go:embed"))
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
		return true
	}
	if knownOS[last] {
		return last == bc.goos
	}
	return true
}

// matchBuildConstraints evaluates leading //go:build (preferred) or // +build
// directives before the package clause / first non-comment statement.
func (bc *buildContext) matchBuildConstraints(src []byte) bool {
	var goBuild constraint.Expr
	var plusBuilds []constraint.Expr
	inBlockComment := false

	for rem := src; len(rem) > 0; {
		var rawLine []byte
		if idx := bytes.IndexByte(rem, '\n'); idx >= 0 {
			rawLine = rem[:idx]
			rem = rem[idx+1:]
		} else {
			rawLine = rem
			rem = nil
		}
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
		sym = strings.TrimPrefix(sym, "\u00b7")
		sym = strings.TrimPrefix(sym, `"".`)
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
		if wantFwk {
			if _, ok := cutDirectivePrefix(lit, "//go:cgo_import_dynamic"); ok {
				if fwk := extractDarwinFramework(lit); fwk != "" {
					fwks = append(fwks, fwk)
				}
				continue
			}
		}
		if wantEmbed {
			if rest, ok := cutDirectivePrefix(lit, "//go:embed"); ok {
				pats, perr := parseEmbedLine(rest)
				if perr != nil {
					return nil, nil, perr
				}
				embedPats = append(embedPats, pats...)
			}
		}
	}
	return fwks, embedPats, nil
}

func cutDirectivePrefix(lit, prefix string) (string, bool) {
	rest, ok := strings.CutPrefix(lit, prefix)
	if !ok || len(rest) == 0 || (rest[0] != ' ' && rest[0] != '\t') {
		return "", false
	}
	return rest[1:], true
}

func classifyPackageScope(pkgPath string, isStd bool) directive.PackageScope {
	if pkgPath == "runtime" ||
		strings.HasPrefix(pkgPath, "runtime/internal/") ||
		strings.HasPrefix(pkgPath, "internal/runtime/") ||
		strings.HasPrefix(pkgPath, "github.com/xgo-dev/llgo/internal/runtime/") {
		return directive.ScopeRuntime
	}
	if isStd {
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

// isMaskedBareMetalTag reports whether tag is a known GOOS, the derived
// "unix" tag, or an architecture tag other than goarch. Legacy TinyGo board
// JSONs carry stale host tags (e.g. "linux" and "arm" on every MCU board),
// and a leaked architecture tag would select GOROOT files naming a foreign
// instruction set (internal/runtime/atomic/atomic_arm.s on riscv32).
func isMaskedBareMetalTag(tag, goarch string) bool {
	if knownOS[tag] || tag == "unix" {
		return true
	}
	return knownArch[tag] && tag != goarch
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
	"arm64": true, "arm64be": true, "avr": true, "loong64": true, "mips": true,
	"mipsle": true, "mips64": true, "mips64le": true, "mips64p32": true,
	"mips64p32le": true, "ppc": true, "ppc64": true, "ppc64le": true,
	"riscv": true, "riscv32": true, "riscv64": true, "s390": true, "s390x": true,
	"sparc": true, "sparc64": true, "wasm": true, "xtensa": true,
}
