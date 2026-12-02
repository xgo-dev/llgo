// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/xgo-dev/llgo/cmd/compiler/clang"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	"github.com/xgo-dev/llgo/cmd/compiler/quoted"
)

// cmd/go keys its cgo-generated Go files on the package directory. A header
// outside that directory can change a C constant or layout without changing
// any of the CompiledGoFiles it returns. Certify the preambles before type
// checking, when replacing just the generated Go inputs is still possible.
func (c *context) refreshCgoMetadata(roots []*packages.Package, cfg *packages.Config) error {
	var candidates []*packages.Package
	packages.Visit(roots, nil, func(p *packages.Package) {
		if len(p.Errors) == 0 && len(p.CompiledGoFiles) > 0 && !slices.Equal(p.GoFiles, p.CompiledGoFiles) {
			candidates = append(candidates, p)
		}
	})
	if len(candidates) == 0 {
		return nil
	}
	c.ensureCacheManager()
	overlays, err := cgoGoOverlay(cfg)
	if err != nil {
		return err
	}
	compiler := sync.OnceValues(func() (*cgoMetadataCompiler, error) { return loadCgoMetadataCompiler(cfg) })
	// Every worker owns a separate package. Refresh queries use cmd/go's own
	// build cache, so cgo never needs to regenerate an unrelated package's Go ABI.
	errs := make([]error, len(candidates))
	forEachFrontendPackage(len(candidates), c.buildConf.parallelism(), func(i int) {
		errs[i] = c.refreshCgoPackage(cfg, candidates[i], overlays, compiler)
	})
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *context) refreshCgoPackage(cfg *packages.Config, p *packages.Package, overlays map[string]string, compiler func() (*cgoMetadataCompiler, error)) error {
	// Only inspect original Go files which the driver replaced during cgo.
	fset := token.NewFileSet()
	var preambles []cgoPreamble
	var decls []cgoDecl
	buildCtx := c.cgoBuildContext()
	var firstPath string
	for _, path := range p.GoFiles {
		if slices.Contains(p.CompiledGoFiles, path) {
			continue
		}
		data, ok := cfg.Overlay[path]
		if !ok {
			physical := path
			if override, ok := overlays[path]; ok {
				physical = override
			}
			var err error
			data, err = os.ReadFile(physical)
			if err != nil {
				return err
			}
		}
		f, err := parser.ParseFile(fset, path, data, parser.ImportsOnly|parser.ParseComments)
		if err != nil {
			return err
		}
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.IMPORT {
				continue
			}
			for _, spec := range g.Specs {
				imp := spec.(*ast.ImportSpec)
				if imp.Path.Value != `"C"` {
					continue
				}
				if firstPath == "" {
					firstPath = path
				}
				// Binding pragmas use Go declarations and assembly production.
				if slices.Contains(buildCtx.ToolTags, "goexperiment.cgobindings") && hasCgoBindingPragma(data) {
					return nil
				}
				doc := imp.Doc
				if doc == nil && len(g.Specs) == 1 {
					doc = g.Doc
				}
				pos := imp.Pos()
				if doc != nil {
					pos = doc.Pos()
				}
				pre, flags, err := parseCgoPreambleWithCommandEnv(c.commands, buildCtx, fset.Position(pos), doc.Text())
				if err != nil {
					return err
				}
				preambles = append(preambles, pre)
				decls = append(decls, flags...)
			}
		}
	}
	if firstPath == "" {
		return nil
	}
	key, err := c.cgoTypeInputKey(cfg, p, firstPath, preambles, decls, compiler)
	reusable := err == nil && cacheEnabled()
	if err != nil {
		// A tool wrapper may accept cmd/cgo but reject a separate -E probe.
		// Let the Go driver regenerate this package and report its own errors.
		c.preloadUncacheable.Store(true)
		if c.buildConf.Verbose {
			fmt.Fprintf(os.Stderr, "cgo %s: refreshing uncertified inputs: %v\n", p.ID, err)
		}
		key = rand.Text()
	}
	file := filepath.Join(c.cacheManager.root, "cgo-generated", key+".json")
	if reusable && !c.buildConf.ForceRebuild {
		if files := c.readCgoGeneratedFiles(file, key, cfg.Overlay); len(files) > 0 {
			p.CompiledGoFiles = files
			return nil
		}
	}
	if err := reloadCgoGeneratedFiles(cfg, p, key); err != nil {
		return err
	}
	if reusable {
		record := cgoGeneratedRecord{Input: key}
		for _, name := range p.CompiledGoFiles {
			sum, err := c.sourceDigests.hash(name, cfg.Overlay)
			if err != nil {
				return nil
			}
			record.Files = append(record.Files, fileDigest{Path: name, ContentHash: sum})
		}
		data, _ := json.Marshal(record)
		_ = writeFileAtomicBytes(file, data)
	}
	return nil
}

type cgoGeneratedRecord struct {
	Input string
	Files []fileDigest
}

func (c *context) readCgoGeneratedFiles(path, key string, overlay map[string][]byte) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var record cgoGeneratedRecord
	if json.Unmarshal(raw, &record) != nil || record.Input != key {
		return nil
	}
	var files []string
	for _, file := range record.Files {
		sum, err := c.sourceDigests.hash(file.Path, overlay)
		if err != nil || sum != file.ContentHash {
			return nil
		}
		files = append(files, file.Path)
	}
	return files
}

func (c *context) cgoTypeInputKey(cfg *packages.Config, p *packages.Package, firstPath string, preambles []cgoPreamble, decls []cgoDecl, compiler func() (*cgoMetadataCompiler, error)) (string, error) {
	tool, err := compiler()
	if err != nil {
		return "", err
	}
	commands := commandEnv{dir: p.Dir, environ: tool.env}
	// Depfile lookup is private to this worker.
	probe := &context{conf: cfg, buildConf: c.buildConf, crossCompile: c.crossCompile, commands: commands, cacheManager: c.cacheManager, llvmVersion: tool.id, preloadDeps: c.preloadDeps}
	plan, err := probe.nativeCgoInputs(nil, preambles, decls)
	if err != nil {
		return "", err
	}
	keys := append(slices.Clone(p.CompiledGoFiles), tool.id)
	for _, pre := range plan.preambles {
		input, cleanup, err := probe.cgoSourceInput(pre.src, slices.Concat(plan.cflags, tool.archFlags, []string{"-fno-lto", "-dD"}))
		if err != nil {
			return "", err
		}
		hashes, err := digestNativeInputs(probe, []llgoFileInput{input}, nil, func(input llgoFileInput) (*clang.Cmd, []string) {
			cmd := clang.NewCompiler(tool.config)
			cmd.Env = commands.environ
			cmd.Dir = p.Dir
			return cmd, append([]string{"-x", "c"}, input.compilerArgs...)
		})
		cleanup()
		if probe.preloadUncacheable.Load() {
			c.preloadUncacheable.Store(true)
		}
		if err != nil {
			return "", err
		}
		keys = append(keys, hashes[0].PreprocessedHash)
	}
	keys = append(keys, firstPath, p.ID)
	raw, _ := json.Marshal(keys)
	return digestBytes(raw), nil
}

func reloadCgoGeneratedFiles(cfg *packages.Config, p *packages.Package, key string) error {
	loader := *cfg
	loader.Tests = p.ForTest != ""
	loader.Mode = packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles
	// cmd/go includes CGO_CPPFLAGS in its cgo action ID. Undefining a
	// reserved, digest-specific macro leaves declarations and positions
	// untouched and also works for dependencies in the read-only module cache.
	flags := commandEnvLookup(commandEnv{environ: cfg.Env}, "CGO_CPPFLAGS")
	loader.Env = withEnv(cfg.Env, "CGO_CPPFLAGS="+flags+" -U__LLGO_CGO_INPUT_"+key)
	patterns := []string{p.PkgPath}
	if p.ForTest != "" {
		patterns = []string{p.ForTest}
	}
	if p.PkgPath == "command-line-arguments" {
		patterns = p.GoFiles
	}
	loaded, err := packages.LoadMetadata(&loader, patterns...)
	if err != nil {
		return err
	}
	for _, updated := range loaded {
		if updated.ID != p.ID {
			continue
		}
		if len(updated.Errors) > 0 || len(updated.CompiledGoFiles) == 0 {
			return fmt.Errorf("refresh cgo package %s: %v", p.ID, updated.Errors)
		}
		p.CompiledGoFiles = updated.CompiledGoFiles
		return nil
	}
	return fmt.Errorf("refresh cgo package %s: package missing from go list", p.ID)
}

// Only ask the Go tool to interpret binding pragmas when they occur as real
// line comments. A string literal or a multiline comment may contain the same text.
func hasCgoBindingPragma(data []byte) bool {
	if !bytes.Contains(data, []byte("//cgo:")) {
		return false
	}
	var scan scanner.Scanner
	fs := token.NewFileSet()
	scan.Init(fs.AddFile("", -1, len(data)), data, nil, scanner.ScanComments)
	for {
		_, tok, literal := scan.Scan()
		if tok == token.EOF {
			return false
		}
		if tok == token.COMMENT && strings.HasPrefix(literal, "//cgo:") {
			d, ok := ast.ParseDirective(0, literal)
			if ok && d.Tool == "cgo" {
				switch d.Name {
				case "func", "var", "type", "const", "dynload":
					return true
				}
			}
		}
	}
}

func cgoGoOverlay(cfg *packages.Config) (map[string]string, error) {
	var file string
	for i := 0; i < len(cfg.BuildFlags); i++ {
		arg := cfg.BuildFlags[i]
		if (arg == "-overlay" || arg == "--overlay") && i+1 < len(cfg.BuildFlags) {
			i++
			file = cfg.BuildFlags[i]
		} else if name, ok := strings.CutPrefix(arg, "-overlay="); ok {
			file = name
		} else if name, ok := strings.CutPrefix(arg, "--overlay="); ok {
			file = name
		}
	}
	if file == "" {
		return nil, nil
	}
	resolve := func(path string) string {
		if path != "" && !filepath.IsAbs(path) {
			return filepath.Join(cfg.Dir, path)
		}
		return path
	}
	b, err := os.ReadFile(resolve(file))
	if err != nil {
		return nil, err
	}
	var overlay struct{ Replace map[string]string }
	if err := json.Unmarshal(b, &overlay); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(overlay.Replace))
	for logical := range overlay.Replace {
		keys = append(keys, logical)
	}
	slices.Sort(keys)
	replace := make(map[string]string, len(overlay.Replace))
	seen := make(map[string]string, len(overlay.Replace))
	for _, logical := range keys {
		if logical == "" {
			return nil, fmt.Errorf("empty string key in overlay map")
		}
		norm := filepath.Clean(resolve(logical))
		if prev, dup := seen[norm]; dup {
			return nil, fmt.Errorf("duplicate paths %s and %s in overlay map", prev, logical)
		}
		seen[norm] = logical
		backing := overlay.Replace[logical]
		if backing == "" {
			replace[norm] = ""
		} else {
			replace[norm] = filepath.Clean(resolve(backing))
		}
	}
	normKeys := make([]string, 0, len(replace))
	for norm := range replace {
		normKeys = append(normKeys, norm)
	}
	slices.Sort(normKeys)
	for _, k := range normKeys {
		if replace[k] == "" {
			continue
		}
		for parent := filepath.Dir(k); parent != k; {
			if backing, exists := replace[parent]; exists && backing != "" {
				return nil, fmt.Errorf("inconsistent files %s and %s in overlay map", seen[parent], seen[k])
			}
			next := filepath.Dir(parent)
			if next == parent {
				break
			}
			parent = next
		}
	}
	return replace, nil
}

// Use the selected Go toolchain's C driver and cgo flags for the Go type
// certificate. LLGo's LLVM driver may select different conditional headers.
type cgoMetadataCompiler struct {
	config         clang.Config
	archFlags, env []string
	id             string
}

type cachedCgoMetadataCompiler struct {
	Version   int      `json:"version"`
	CCName    string   `json:"cc_name"`
	CC        string   `json:"cc"`
	CCArgs    []string `json:"cc_args,omitempty"`
	CCSize    int64    `json:"cc_size"`
	CCModTime int64    `json:"cc_mod_time"`
	ArchFlags []string `json:"arch_flags,omitempty"`
	ID        string   `json:"id"`
}

const cgoMetadataCompilerCacheVersion = 2

func cgoMetadataCompilerCachePath(commands commandEnv, goBin string) string {
	if !cacheEnabled() || goBin == "" {
		return ""
	}
	fi, err := os.Stat(goBin)
	if err != nil || fi.IsDir() {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "v=%d\x00gobin=%s:%d:%d\x00", cgoMetadataCompilerCacheVersion, goBin, fi.Size(), fi.ModTime().UnixNano())
	for _, name := range []string{
		"GOROOT", "GOOS", "GOARCH", "CC", "CXX", "CGO_ENABLED", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS",
		"GOFLAGS", "GOENV", "GOTOOLCHAIN", "GO386", "GOAMD64", "GOARM", "GOARM64", "PATH",
	} {
		fmt.Fprintf(&b, "%s=%s\x00", name, commandEnvLookup(commands, name))
	}
	recordEffectiveGoEnv(&b, commands, nil)
	return filepath.Join(newCacheManager().root, "meta", "cgocc-"+digestBytes([]byte(b.String()))+".json")
}

func loadCgoMetadataCompiler(cfg *packages.Config) (*cgoMetadataCompiler, error) {
	commands := commandEnv{dir: cfg.Dir, environ: cfg.Env}
	goBin := filepath.Join(commands.lookup("GOROOT"), "bin", "go")
	cachePath := cgoMetadataCompilerCachePath(commands, goBin)
	if cachePath != "" {
		if raw, err := os.ReadFile(cachePath); err == nil {
			var cached cachedCgoMetadataCompiler
			if json.Unmarshal(raw, &cached) == nil && cached.Version == cgoMetadataCompilerCacheVersion && cached.CCName != "" && cached.CC != "" && cached.ID != "" {
				if resolved, ok := lookPathInCommandEnv(commands, cached.CCName); ok && resolved == cached.CC {
					if fi, err := os.Stat(cached.CC); err == nil && !fi.IsDir() && fi.Size() == cached.CCSize && fi.ModTime().UnixNano() == cached.CCModTime {
						e := withEnv(cfg.Env, "CFLAGS=", "CCFLAGS=")
						return &cgoMetadataCompiler{
							config:    clang.Config{CC: cached.CC, CCArgs: cached.CCArgs},
							archFlags: cached.ArchFlags,
							env:       e,
							id:        cached.ID,
						}, nil
					}
				}
			}
		}
	}
	cmd := commands.configure(exec.Command(goBin, "env", "-json", "CC", "GOGCCFLAGS"))
	out, err := cmd.Output()
	if err != nil {
		return nil, sourceGoConfigError("resolve cgo compiler", err)
	}
	var env map[string]string
	if err = json.Unmarshal(out, &env); err != nil {
		return nil, err
	}
	cc, err := quoted.Split(env["CC"])
	if err != nil || len(cc) == 0 {
		return nil, fmt.Errorf("invalid cgo CC %q", env["CC"])
	}
	path, ok := lookPathInCommandEnv(commands, cc[0])
	if !ok {
		return nil, fmt.Errorf("cgo compiler %q: %w", cc[0], exec.ErrNotFound)
	}
	version, err := commands.configure(exec.Command(path, append(slices.Clone(cc[1:]), "--version")...)).Output()
	if err != nil {
		return nil, sourceGoConfigError("identify cgo compiler", err)
	}
	flags, err := quoted.Split(env["GOGCCFLAGS"])
	if err != nil {
		return nil, err
	}
	// cmd/cgo adds machine options after the package flags. Exclude temporary
	// work-directory maps and debug/link flags used only by cmd/go's C backend.
	var arch []string
	for i := 0; i < len(flags); i++ {
		if flags[i] == "-arch" && i+1 < len(flags) {
			arch = append(arch, flags[i:i+2]...)
			i++
		} else if strings.HasPrefix(flags[i], "-m") {
			arch = append(arch, flags[i])
		}
	}
	e := withEnv(cfg.Env, "CFLAGS=", "CCFLAGS=")
	res := &cgoMetadataCompiler{config: clang.Config{CC: path, CCArgs: cc[1:]}, archFlags: arch, env: e, id: path + "\x00" + string(version)}
	if cachePath != "" {
		if fi, err := os.Stat(path); err == nil && !fi.IsDir() {
			if raw, err := json.Marshal(cachedCgoMetadataCompiler{
				Version:   cgoMetadataCompilerCacheVersion,
				CCName:    cc[0],
				CC:        path,
				CCArgs:    cc[1:],
				CCSize:    fi.Size(),
				CCModTime: fi.ModTime().UnixNano(),
				ArchFlags: arch,
				ID:        res.id,
			}); err == nil {
				_ = writeFileAtomicBytes(cachePath, raw)
			}
		}
	}
	return res, nil
}
