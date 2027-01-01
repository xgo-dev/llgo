package overlay

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/rtcontract"
)

// LinknameRef describes one //go:linkname directive found during auditing.
type LinknameRef struct {
	PkgPath   string // Source package path declaring the directive
	File      string // Relative file path
	Line      int    // 1-based line number
	LocalName string // Local Go identifier bound by the directive
	Target    string // Fully-qualified target symbol (e.g. "runtime.rand" or "sync.fatal")
	IsPush    bool   // True when the local declaration has a body/definition (pushing into Target)
}

// AuditReport summarizes the contract verification between the resolved runtime
// overlay, LLGo NewGen's Stage 5/6 compiler ABI, and a target GOROOT tree.
type AuditReport struct {
	GoMinor                 int
	Target                  string
	Freestanding            bool
	CompilerABITotal        int
	MissingCompilerABI      []string
	OverlayDecls            map[string]bool
	OverlayPushes           []LinknameRef
	MissingCoreStdlibPushes []string
	GOROOTRuntimePulls      []LinknameRef
	GOROOTRuntimePushes     []LinknameRef
	MissingRuntimePulls     []LinknameRef
	OptionalRuntimePulls    []LinknameRef
}

// AuditLinknames resolves the runtime overlay for cfg, parses every resolved
// Go source file, verifies 100% coverage of CompilerABISymbols and
// CoreStdlibPushes (on native targets), and - when cfg.GOROOT is set - scans
// unmodified GOROOT stdlib packages for cross-package //go:linkname ... runtime.*
// pulls to detect missing runtime symbols across Go version upgrades.
func AuditLinknames(cfg Config) (*AuditReport, error) {
	ps, err := Resolve("runtime", cfg)
	if err != nil {
		return nil, err
	}

	decls, pushes, err := inspectOverlaySources(ps)
	if err != nil {
		return nil, err
	}

	report := &AuditReport{
		GoMinor:       ps.GoMinor,
		Target:        cfg.Target.GOOS + "/" + cfg.Target.GOARCH,
		Freestanding:  ps.Freestanding,
		OverlayDecls:  decls,
		OverlayPushes: pushes,
	}

	abiSyms := CompilerABISymbols()
	report.CompilerABITotal = len(abiSyms)
	for _, s := range abiSyms {
		if !decls[s.Name] {
			report.MissingCompilerABI = append(report.MissingCompilerABI, "runtime."+s.Name)
		}
	}
	slices.Sort(report.MissingCompilerABI)

	pushedSet := make(map[string]bool, len(pushes))
	for _, p := range pushes {
		pushedSet[p.Target] = true
	}
	if !ps.Freestanding {
		for _, want := range CoreStdlibPushes() {
			if !pushedSet[want] {
				report.MissingCoreStdlibPushes = append(report.MissingCoreStdlibPushes, want)
			}
		}
		slices.Sort(report.MissingCoreStdlibPushes)
	}

	if cfg.GOROOT != "" {
		pulls, stdPushes, err := scanGOROOTRuntimeLinknames(cfg, ps.GoMinor)
		if err != nil {
			return nil, err
		}
		report.GOROOTRuntimePulls = pulls
		report.GOROOTRuntimePushes = stdPushes

		// Symbols pushed into runtime by unmodified stdlib packages (e.g.
		// internal/runtime/maps.mapaccess1, internal/bytealg.memequal) also
		// become available in package runtime at link time.
		stdProvided := make(map[string]bool, len(stdPushes))
		for _, sp := range stdPushes {
			if name, ok := strings.CutPrefix(sp.Target, "runtime."); ok {
				stdProvided[name] = true
			}
		}

		for _, ref := range pulls {
			sym, ok := strings.CutPrefix(ref.Target, "runtime.")
			if !ok {
				continue
			}
			if isOptionalRuntimePullPkg(ref.PkgPath) {
				report.OptionalRuntimePulls = append(report.OptionalRuntimePulls, ref)
				continue
			}
			if !decls[sym] && !stdProvided[sym] {
				report.MissingRuntimePulls = append(report.MissingRuntimePulls, ref)
			}
		}
	}

	return report, nil
}

func isOptionalRuntimePullPkg(pkgPath string) bool {
	switch pkgPath {
	case "internal/asan", "internal/msan", "internal/fuzz", "internal/race":
		return true
	}
	return false
}

func inspectOverlaySources(ps *PackageSet) (decls map[string]bool, pushes []LinknameRef, err error) {
	decls = make(map[string]bool, 256)
	fset := token.NewFileSet()
	for _, sf := range ps.Sources {
		file, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
		if perr != nil {
			return nil, nil, fmt.Errorf("overlay: parse %s: %w", sf.Name, perr)
		}
		definedLocal := collectTopLevelDecls(file, decls)
		refs := parseFileLinknames(fset, file, "runtime", sf.Name, definedLocal)
		for _, ref := range refs {
			if tgt, ok := strings.CutPrefix(ref.Target, "runtime."); ok {
				decls[tgt] = true
			} else if strings.Contains(ref.Target, ".") {
				pushes = append(pushes, ref)
			}
		}
	}
	slices.SortFunc(pushes, func(a, b LinknameRef) int {
		if a.Target != b.Target {
			return strings.Compare(a.Target, b.Target)
		}
		return strings.Compare(a.File, b.File)
	})
	return decls, pushes, nil
}

func collectTopLevelDecls(file *ast.File, decls map[string]bool) map[string]bool {
	defined := make(map[string]bool, len(file.Decls))
	for _, d := range file.Decls {
		switch x := d.(type) {
		case *ast.FuncDecl:
			if x.Recv != nil {
				continue
			}
			name := x.Name.Name
			if name == "_" || name == "init" {
				continue
			}
			if decls != nil {
				decls[name] = true
			}
			if x.Body != nil {
				defined[name] = true
			}
		case *ast.GenDecl:
			if x.Tok != token.VAR && x.Tok != token.CONST {
				continue
			}
			for _, spec := range x.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, id := range vs.Names {
					if id.Name == "_" {
						continue
					}
					if decls != nil {
						decls[id.Name] = true
					}
					if len(vs.Values) > 0 || x.Tok == token.CONST {
						defined[id.Name] = true
					}
				}
			}
		}
	}
	return defined
}

func parseFileLinknames(fset *token.FileSet, file *ast.File, pkgPath, relFile string, definedLocal map[string]bool) []LinknameRef {
	var refs []LinknameRef
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			text := strings.TrimSpace(c.Text)
			if !strings.HasPrefix(text, "//go:linkname ") {
				continue
			}
			fields := strings.Fields(text)
			if len(fields) < 3 {
				continue
			}
			local := fields[1]
			targetSym := fields[2]
			pos := fset.Position(c.Pos())
			refs = append(refs, LinknameRef{
				PkgPath:   pkgPath,
				File:      relFile,
				Line:      pos.Line,
				LocalName: local,
				Target:    targetSym,
				IsPush:    definedLocal[local],
			})
		}
	}
	return refs
}

func scanGOROOTRuntimeLinknames(cfg Config, goMinor int) (pulls, pushes []LinknameRef, err error) {
	srcRoot := filepath.Join(cfg.GOROOT, "src")
	if _, serr := os.Stat(srcRoot); serr != nil {
		return nil, nil, fmt.Errorf("overlay: stat GOROOT src %s: %w", srcRoot, serr)
	}

	rtCap, err := rtcontract.ResolveRuntimeCapability(cfg.Target, cfg.GCProfile, cfg.Scheduler)
	if err != nil {
		return nil, nil, fmt.Errorf("overlay: %w", err)
	}
	eval := makeTagEvaluator(cfg.Target, goMinor, isFreestandingConfig(cfg), rtCap, cfg.Sanitizer, cfg.DisableMemProfile, NormalizeBuildTags(cfg.BuildTags))
	fset := token.NewFileSet()
	asmRuntimeDefs := make(map[string]map[string]bool)

	getAsmRuntimeDefs := func(dir string) map[string]bool {
		if m, ok := asmRuntimeDefs[dir]; ok {
			return m
		}
		m := scanDirAsmRuntimeDefs(dir, cfg.Target.GOOS, cfg.Target.GOARCH, eval)
		asmRuntimeDefs[dir] = m
		return m
	}

	err = filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, rerr := filepath.Rel(srcRoot, path)
		if rerr != nil {
			return rerr
		}
		slashRel := filepath.ToSlash(rel)
		if d.IsDir() {
			if slashRel == "." {
				return nil
			}
			if slashRel == "cmd" || slashRel == "runtime" || slashRel == "plugin" ||
				slashRel == "runtime/cgo" || slashRel == "vendor" ||
				strings.HasPrefix(slashRel, "cmd/") ||
				d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".") || strings.HasPrefix(d.Name(), "_") {
				return filepath.SkipDir
			}
			return nil
		}

		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		if !matchFilenameOSArch(name, cfg.Target.GOOS, cfg.Target.GOARCH) {
			return nil
		}

		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if !strings.Contains(string(data), "//go:linkname") || !strings.Contains(string(data), "runtime.") {
			return nil
		}
		ok, berr := matchBuildTags(data, eval)
		if berr != nil || !ok {
			return nil
		}

		file, perr := parser.ParseFile(fset, path, data, parser.ParseComments)
		if perr != nil {
			return nil
		}
		pkgPath := filepath.ToSlash(filepath.Dir(rel))
		defined := collectTopLevelDecls(file, nil)
		asmDefs := getAsmRuntimeDefs(filepath.Dir(path))
		for _, ref := range parseFileLinknames(fset, file, pkgPath, slashRel, defined) {
			if !strings.HasPrefix(ref.Target, "runtime.") {
				continue
			}
			if ref.IsPush || asmDefs[ref.Target] {
				ref.IsPush = true
				pushes = append(pushes, ref)
			} else {
				pulls = append(pulls, ref)
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	sortRefs := func(s []LinknameRef) {
		slices.SortFunc(s, func(a, b LinknameRef) int {
			if a.Target != b.Target {
				return strings.Compare(a.Target, b.Target)
			}
			if a.PkgPath != b.PkgPath {
				return strings.Compare(a.PkgPath, b.PkgPath)
			}
			return strings.Compare(a.File, b.File)
		})
	}
	sortRefs(pulls)
	sortRefs(pushes)
	return pulls, pushes, nil
}

var knownGOOS = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true,
	"freebsd": true, "hurd": true, "illumos": true, "ios": true,
	"js": true, "linux": true, "netbsd": true, "openbsd": true,
	"plan9": true, "solaris": true, "wasip1": true, "windows": true,
}

var knownGOARCH = map[string]bool{
	"386": true, "amd64": true, "arm": true, "arm64": true,
	"loong64": true, "mips": true, "mips64": true, "mips64le": true,
	"mipsle": true, "ppc64": true, "ppc64le": true, "riscv64": true,
	"s390x": true, "wasm": true,
}

func matchFilenameOSArch(filename, goos, goarch string) bool {
	base := filename
	if b, ok := strings.CutSuffix(base, ".go"); ok {
		base = b
	} else if b, ok := strings.CutSuffix(base, ".s"); ok {
		base = b
	}
	parts := strings.Split(base, "_")
	if len(parts) < 2 {
		return true
	}
	last := parts[len(parts)-1]
	if len(parts) >= 3 && knownGOOS[parts[len(parts)-2]] && knownGOARCH[last] {
		return parts[len(parts)-2] == goos && last == goarch
	}
	if knownGOOS[last] {
		return last == goos
	}
	if knownGOARCH[last] {
		return last == goarch
	}
	return true
}

// scanDirAsmRuntimeDefs discovers Plan 9 TEXT definitions targeting runtime.*
// inside build-matching .s files of dir (for example internal/bytealg's
// TEXT runtime.<middot>memequal(SB) and TEXT runtime.<middot>cmpstring(SB)).
func scanDirAsmRuntimeDefs(dir, goos, goarch string, eval func(string) bool) map[string]bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var defs map[string]bool
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".s") {
			continue
		}
		if !matchFilenameOSArch(ent.Name(), goos, goarch) {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(dir, ent.Name()))
		if rerr != nil {
			continue
		}
		if ok, berr := matchBuildTags(data, eval); berr != nil || !ok {
			continue
		}
		for _, rawLine := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(rawLine)
			if !strings.HasPrefix(line, "TEXT ") && !strings.HasPrefix(line, "TEXT\t") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			sym, _, _ := strings.Cut(fields[1], ",")
			sym = strings.TrimSuffix(sym, "(SB)")
			sym = strings.TrimSuffix(sym, "<ABIInternal>")
			sym = strings.TrimSuffix(sym, "<ABI0>")
			sym = strings.ReplaceAll(sym, "\u00b7", ".")
			if strings.HasPrefix(sym, "runtime.") {
				if defs == nil {
					defs = make(map[string]bool)
				}
				defs[sym] = true
			}
		}
	}
	return defs
}
