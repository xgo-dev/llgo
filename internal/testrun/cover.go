package testrun

import (
	"bytes"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/cover"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

type testCoverState struct {
	enabled       bool
	mode          cover.Mode
	coverPkgList  []string
	coverPkgSet   map[string]bool
	coverPkgGraph *packages.Graph
}

type coveredImport struct {
	Alias      string
	ImportPath string
}

type coveredFileRef struct {
	FileName string
	PkgAlias string
	VarName  string
}

type testMainCoverInfo struct {
	Mode         cover.Mode
	CoveredDesc  string
	ExtraImports []coveredImport
	Files        []coveredFileRef
}

func isTestCoverageEnabled(cfg build.Config) bool {
	return cfg.Cover ||
		strings.TrimSpace(cfg.CoverMode) != "" ||
		len(cfg.CoverPkg) > 0 ||
		strings.TrimSpace(cfg.Test.CoverProfile) != ""
}

func prepareTestCoverState(
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	effectiveOverlay map[string][]byte,
	effectiveTags []string,
) (*testCoverState, error) {
	if !isTestCoverageEnabled(cfg) {
		return &testCoverState{}, nil
	}
	mode, err := cover.ResolveMode(cfg.CoverMode, cfg.Race)
	if err != nil {
		return nil, err
	}
	st := &testCoverState{
		enabled: true,
		mode:    mode,
	}
	if len(cfg.CoverPkg) == 0 {
		return st, nil
	}

	pkgCfg := packages.Config{
		Dir:         cfg.Dir,
		Target:      spec,
		GoToolchain: goTC,
		BuildTags:   effectiveTags,
		ModMode:     cfg.ModMode,
		ModFile:     cfg.ModFile,
		ModCacheRW:  cfg.ModCacheRW,
		Overlay:     effectiveOverlay,
		CacheDir:    cfg.CacheDir,
	}
	g, err := pkgCfg.LoadGraph(cfg.CoverPkg...)
	if err != nil {
		return nil, fmt.Errorf("dag: load -coverpkg packages: %w", err)
	}
	st.coverPkgGraph = g
	st.coverPkgSet = make(map[string]bool, len(g.Roots))
	for _, root := range g.Roots {
		if root == nil || root.PkgPath == "" || cover.ShouldSkipPackage(root.PkgPath, mode) {
			continue
		}
		if !st.coverPkgSet[root.PkgPath] {
			st.coverPkgSet[root.PkgPath] = true
			st.coverPkgList = append(st.coverPkgList, root.PkgPath)
		}
	}
	slices.Sort(st.coverPkgList)
	return st, nil
}

func resolveCoverProfileOutputPath(coverProfile, outputDir, cfgDir string) string {
	p := strings.TrimSpace(coverProfile)
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	base := resolveTestOutputDir(outputDir, cfgDir)
	if base != "" {
		return filepath.Clean(filepath.Join(base, p))
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

func copyNodeSubgraph(dst map[string]*packages.GraphNode, src *packages.Graph, startIDs ...string) {
	if src == nil {
		return
	}
	queue := slices.Clone(startIDs)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if id == "" || dst[id] != nil {
			continue
		}
		node := src.Node(id)
		if node == nil {
			continue
		}
		dst[id] = cloneGraphNodeCopy(node)
		queue = append(queue, node.Imports...)
	}
}

func instrumentTestGraph(
	testGraph *packages.Graph,
	tgt *testTarget,
	testsGraph *packages.Graph,
	dt *discoveredTests,
	effectiveOverlay map[string][]byte,
	covState *testCoverState,
) (*testMainCoverInfo, error) {
	if covState == nil || !covState.enabled || testGraph == nil || len(testGraph.Roots) == 0 {
		return nil, nil
	}
	mainNode := testGraph.Roots[0]
	info := &testMainCoverInfo{
		Mode: covState.mode,
	}
	if len(covState.coverPkgList) > 0 {
		info.CoveredDesc = " in " + strings.Join(covState.coverPkgList, ", ")
	}

	type coverTargetPkg struct {
		node           *packages.GraphNode
		displayPkgPath string
		alias          string
		isExtraImport  bool
	}
	var toInstrument []coverTargetPkg
	seenNodeID := make(map[string]bool)
	extraAliasIdx := 0

	addTargetPkg := func(pkgPath string) {
		if pkgPath == "" || cover.ShouldSkipPackage(pkgPath, covState.mode) {
			return
		}
		if pkgPath == tgt.pkgPath {
			if tgt.internalNode != nil {
				node := testGraph.Nodes[dt.InternalImportPath]
				if node != nil && !seenNodeID[node.ID] {
					seenNodeID[node.ID] = true
					toInstrument = append(toInstrument, coverTargetPkg{
						node:           node,
						displayPkgPath: tgt.pkgPath,
						alias:          "_test",
					})
				}
				return
			}
			// External-only test package: instrument the base package node.
			node := testGraph.Nodes[tgt.pkgPath]
			if node == nil && tgt.baseNode != nil {
				copyNodeSubgraph(testGraph.Nodes, testsGraph, tgt.baseNode.ID)
				node = testGraph.Nodes[tgt.baseNode.ID]
			}
			if node != nil && node.Name != "main" && !seenNodeID[node.ID] {
				seenNodeID[node.ID] = true
				alias := fmt.Sprintf("_cover%d", extraAliasIdx)
				extraAliasIdx++
				toInstrument = append(toInstrument, coverTargetPkg{
					node:           node,
					displayPkgPath: tgt.pkgPath,
					alias:          alias,
					isExtraImport:  true,
				})
			}
			return
		}

		// Non-target package requested via -coverpkg.
		if !cover.IsInternalImportAllowed(tgt.pkgPath, pkgPath) {
			return
		}
		node := testGraph.Nodes[pkgPath]
		if node == nil && covState.coverPkgGraph != nil {
			srcNode := covState.coverPkgGraph.Node(pkgPath)
			if srcNode == nil || srcNode.Name == "main" {
				return
			}
			copyNodeSubgraph(testGraph.Nodes, covState.coverPkgGraph, pkgPath)
			node = testGraph.Nodes[pkgPath]
		}
		if node == nil || node.Name == "main" || seenNodeID[node.ID] {
			return
		}
		seenNodeID[node.ID] = true
		alias := fmt.Sprintf("_cover%d", extraAliasIdx)
		extraAliasIdx++
		toInstrument = append(toInstrument, coverTargetPkg{
			node:           node,
			displayPkgPath: pkgPath,
			alias:          alias,
			isExtraImport:  true,
		})
	}

	if len(covState.coverPkgList) == 0 {
		addTargetPkg(tgt.pkgPath)
	} else {
		for _, pkgPath := range covState.coverPkgList {
			addTargetPkg(pkgPath)
		}
	}

	for _, item := range toInstrument {
		node := item.node
		files := slices.Clone(node.GoFiles)
		slices.Sort(files)
		pkgChanged := false
		for _, gf := range files {
			if strings.HasSuffix(filepath.Base(gf), "_test.go") {
				continue
			}
			raw, err := readSourceBytes(gf, node, effectiveOverlay)
			if err != nil {
				return nil, fmt.Errorf("dag: read %s for coverage: %w", gf, err)
			}
			displayName := cover.DisplayFileName(item.displayPkgPath, gf)
			res, err := cover.InstrumentFile(item.displayPkgPath, gf, displayName, raw, covState.mode)
			if err != nil {
				return nil, fmt.Errorf("dag: instrument %s: %w", gf, err)
			}
			if !res.Changed {
				continue
			}
			if node.SourceOverlay == nil {
				node.SourceOverlay = make(map[string][]byte, len(files))
			} else {
				node.SourceOverlay = maps.Clone(node.SourceOverlay)
			}
			node.SourceOverlay[gf] = res.Source
			pkgChanged = true
			info.Files = append(info.Files, coveredFileRef{
				FileName: displayName,
				PkgAlias: item.alias,
				VarName:  res.VarName,
			})
		}
		if !pkgChanged {
			continue
		}
		if covState.mode == cover.ModeAtomic && item.displayPkgPath != "sync/atomic" {
			if !slices.Contains(node.Imports, "sync/atomic") {
				node.Imports = append(node.Imports, "sync/atomic")
				slices.Sort(node.Imports)
			}
		}
		if item.alias == "_test" {
			dt.NeedTest = true
		} else if item.isExtraImport {
			info.ExtraImports = append(info.ExtraImports, coveredImport{
				Alias:      item.alias,
				ImportPath: node.ID,
			})
			mainNode.Imports = append(mainNode.Imports, node.ID)
		}
	}

	slices.Sort(mainNode.Imports)
	mainNode.Imports = slices.Compact(mainNode.Imports)
	return info, nil
}

func writeTestMainCoverDecls(sb *strings.Builder, cov *testMainCoverInfo) {
	if cov == nil {
		return
	}
	sb.WriteString("type _llgoCoverFile struct {\n")
	sb.WriteString("\tfile    string\n")
	sb.WriteString("\tcount   []uint32\n")
	sb.WriteString("\tpos     []uint32\n")
	sb.WriteString("\tnumStmt []uint16\n")
	sb.WriteString("}\n\n")

	sb.WriteString("var _llgoCoverFiles = []_llgoCoverFile{\n")
	for _, f := range cov.Files {
		fmt.Fprintf(sb, "\t{\n\t\tfile:    %q,\n\t\tcount:   %s.%s.Count[:],\n\t\tpos:     %s.%s.Pos[:],\n\t\tnumStmt: %s.%s.NumStmt[:],\n\t},\n",
			f.FileName, f.PkgAlias, f.VarName, f.PkgAlias, f.VarName, f.PkgAlias, f.VarName)
	}
	sb.WriteString("}\n\n")

	if cov.Mode == cover.ModeAtomic {
		sb.WriteString("func _llgoCoverRead(p *uint32) uint32 {\n\treturn atomic.LoadUint32(p)\n}\n\n")
	} else {
		sb.WriteString("func _llgoCoverRead(p *uint32) uint32 {\n\treturn *p\n}\n\n")
	}

	sb.WriteString("func _llgoCoverSnapshot() float64 {\n")
	sb.WriteString("\tvar active, total int64\n")
	sb.WriteString("\tfor _, f := range _llgoCoverFiles {\n")
	sb.WriteString("\t\tfor i := range f.count {\n")
	sb.WriteString("\t\t\tn := int64(f.numStmt[i])\n")
	sb.WriteString("\t\t\ttotal += n\n")
	sb.WriteString("\t\t\tif _llgoCoverRead(&f.count[i]) > 0 {\n")
	sb.WriteString("\t\t\t\tactive += n\n")
	sb.WriteString("\t\t\t}\n")
	sb.WriteString("\t\t}\n")
	sb.WriteString("\t}\n")
	sb.WriteString("\tif total == 0 {\n")
	sb.WriteString("\t\treturn 0\n")
	sb.WriteString("\t}\n")
	sb.WriteString("\treturn float64(active) / float64(total)\n")
	sb.WriteString("}\n\n")

	sb.WriteString("func _llgoCoverReport(dir, cfile, cm, cpkg string, w io.Writer, selpkgs []string) error {\n")
	sb.WriteString("\t_ = dir\n\t_ = selpkgs\n")
	sb.WriteString("\tvar active, total int64\n")
	sb.WriteString("\tvar out *os.File\n")
	sb.WriteString("\tvar outClosed bool\n")
	sb.WriteString("\tif cfile != \"\" {\n")
	sb.WriteString("\t\tvar err error\n")
	sb.WriteString("\t\tout, err = os.Create(cfile)\n")
	sb.WriteString("\t\tif err != nil {\n")
	sb.WriteString("\t\t\treturn err\n")
	sb.WriteString("\t\t}\n")
	sb.WriteString("\t\tdefer func() {\n\t\t\tif !outClosed {\n\t\t\t\t_ = out.Close()\n\t\t\t}\n\t\t}()\n")
	sb.WriteString("\t\tif _, err := fmt.Fprintf(out, \"mode: %s\\n\", cm); err != nil {\n")
	sb.WriteString("\t\t\treturn err\n")
	sb.WriteString("\t\t}\n")
	sb.WriteString("\t}\n")
	sb.WriteString("\tfor _, f := range _llgoCoverFiles {\n")
	sb.WriteString("\t\tfor i := range f.count {\n")
	sb.WriteString("\t\t\tn := int64(f.numStmt[i])\n")
	sb.WriteString("\t\t\tc := _llgoCoverRead(&f.count[i])\n")
	sb.WriteString("\t\t\ttotal += n\n")
	sb.WriteString("\t\t\tif c > 0 {\n")
	sb.WriteString("\t\t\t\tactive += n\n")
	sb.WriteString("\t\t\t\tif cm == \"set\" {\n")
	sb.WriteString("\t\t\t\t\tc = 1\n")
	sb.WriteString("\t\t\t\t}\n")
	sb.WriteString("\t\t\t}\n")
	sb.WriteString("\t\t\tif out != nil {\n")
	sb.WriteString("\t\t\t\tl0 := f.pos[4*i]\n")
	sb.WriteString("\t\t\t\tc0 := f.pos[4*i+1]\n")
	sb.WriteString("\t\t\t\tl1 := f.pos[4*i+2]\n")
	sb.WriteString("\t\t\t\tc1 := f.pos[4*i+3]\n")
	sb.WriteString("\t\t\t\tif _, err := fmt.Fprintf(out, \"%s:%d.%d,%d.%d %d %d\\n\", f.file, l0, c0, l1, c1, n, c); err != nil {\n")
	sb.WriteString("\t\t\t\t\treturn err\n")
	sb.WriteString("\t\t\t\t}\n")
	sb.WriteString("\t\t\t}\n")
	sb.WriteString("\t\t}\n")
	sb.WriteString("\t}\n")
	sb.WriteString("\tif out != nil {\n")
	sb.WriteString("\t\toutClosed = true\n")
	sb.WriteString("\t\tif err := out.Close(); err != nil {\n")
	sb.WriteString("\t\t\treturn err\n")
	sb.WriteString("\t\t}\n")
	sb.WriteString("\t}\n")
	sb.WriteString("\tif total == 0 {\n")
	sb.WriteString("\t\t_, err := fmt.Fprintf(w, \"coverage: [no statements]\\n\")\n")
	sb.WriteString("\t\treturn err\n")
	sb.WriteString("\t}\n")
	sb.WriteString("\t_, err := fmt.Fprintf(w, \"coverage: %.1f%% of statements%s\\n\", 100.0*float64(active)/float64(total), cpkg)\n")
	sb.WriteString("\treturn err\n")
	sb.WriteString("}\n\n")
}

func extractCoverageSummaryLine(outBytes []byte) string {
	lines := bytes.Split(outBytes, []byte{'\n'})
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(string(lines[i]))
		if strings.HasPrefix(line, "coverage: ") {
			return line
		}
	}
	return ""
}
