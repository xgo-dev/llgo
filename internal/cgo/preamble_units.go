package cgo

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/diag"
)

// FilePreamble holds one Go source file's import "C" preamble declarations and
// optional preprocessed output so multi-file CGo packages compile each preamble
// in its own C translation unit without cross-file static collisions.
type FilePreamble struct {
	File               string
	UnitIndex          int
	Raw                string
	Decls              *PreambleDecls
	ProbedPreprocessed string
	StaticFuncs        map[string]*CFuncDecl
	OwnObjectMacros    map[string]bool
}

func (pa *PackageAnalysis) scopedStaticKey(file, name string) string {
	if pa == nil || pa.ScopedStaticKey == nil {
		return ""
	}
	if byName := pa.ScopedStaticKey[file]; byName != nil {
		return byName[name]
	}
	return ""
}

func (pa *PackageAnalysis) filePreamble(file string) *FilePreamble {
	if pa == nil {
		return nil
	}
	for _, fp := range pa.FilePreambles {
		if fp.File == file {
			return fp
		}
	}
	return nil
}

// computeStaticScoping identifies static preamble functions whose names appear
// in more than one file (or collide with non-static declarations/references in
// other files) and assigns each owning file a unique symbol key.
func computeStaticScoping(pa *PackageAnalysis) {
	if pa == nil || len(pa.FilePreambles) == 0 {
		return
	}
	if pa.StaticKeyOwner == nil {
		pa.StaticKeyOwner = make(map[string]*FilePreamble)
	}
	if len(pa.FilePreambles) == 1 {
		fp := pa.FilePreambles[0]
		for name := range fp.StaticFuncs {
			pa.StaticKeyOwner[name] = fp
		}
		return
	}

	staticOwners := make(map[string][]*FilePreamble)
	otherDeclFiles := make(map[string]map[string]bool)
	for _, fp := range pa.FilePreambles {
		for name := range fp.StaticFuncs {
			staticOwners[name] = append(staticOwners[name], fp)
		}
		for name, fn := range fp.Decls.Funcs {
			if fn != nil && (!fn.IsStatic || !fn.HasBody) {
				if otherDeclFiles[name] == nil {
					otherDeclFiles[name] = make(map[string]bool)
				}
				otherDeclFiles[name][fp.File] = true
			}
		}
	}

	refFiles := make(map[string]map[string]bool)
	for _, r := range pa.Refs {
		if refFiles[r.Name] == nil {
			refFiles[r.Name] = make(map[string]bool)
		}
		refFiles[r.Name][r.File] = true
	}

	if pa.ScopedStaticKey == nil {
		pa.ScopedStaticKey = make(map[string]map[string]string)
	}
	for _, name := range slices.Sorted(maps.Keys(staticOwners)) {
		owners := staticOwners[name]
		needScope := len(owners) > 1
		if !needScope && len(owners) == 1 {
			ownerFile := owners[0].File
			for f := range otherDeclFiles[name] {
				if f != ownerFile {
					needScope = true
					break
				}
			}
			if !needScope {
				for f := range refFiles[name] {
					if f != ownerFile {
						needScope = true
						break
					}
				}
			}
		}
		if needScope {
			for _, fp := range owners {
				key := fmt.Sprintf("u%d_%s", fp.UnitIndex, name)
				if pa.ScopedStaticKey[fp.File] == nil {
					pa.ScopedStaticKey[fp.File] = make(map[string]string)
				}
				pa.ScopedStaticKey[fp.File][name] = key
				pa.StaticKeyOwner[key] = fp
			}
		} else if len(owners) == 1 {
			pa.StaticKeyOwner[name] = owners[0]
		}
	}
}

func probeMultiFilePreambles(
	ctx context.Context,
	pa *PackageAnalysis,
	opts AnalyzeOptions,
	fileSpans map[string]diag.Span,
	bag *diag.Bag,
) {
	if opts.HeaderProbe == nil || len(pa.FilePreambles) == 0 {
		return
	}
	seenAll := make(map[string]bool)
	var allSyms []string
	refsByFile := make(map[string][]CRef)
	for _, r := range pa.Refs {
		refsByFile[r.File] = append(refsByFile[r.File], r)
		if !seenAll[r.Name] {
			seenAll[r.Name] = true
			allSyms = append(allSyms, r.Name)
		}
	}
	slices.Sort(allSyms)

	for _, fp := range pa.FilePreambles {
		needProbe := len(fp.Decls.Includes) > 0 ||
			hasUnresolvedSymbol(refsByFile[fp.File], fp.Decls, opts.Target) ||
			(len(fp.StaticFuncs) > 0 && preambleNeedsPreprocessing(fp.Raw, fp.Decls.Consts))
		if !needProbe {
			continue
		}
		req := HeaderProbeRequest{
			Target:   opts.Target,
			Includes: slices.Clone(fp.Decls.Includes),
			Preamble: fp.Raw,
			Symbols:  allSyms,
		}
		if opts.Flags != nil {
			req.CFLAGS = slices.Clone(opts.Flags.CFLAGS)
			req.CPPFLAGS = slices.Clone(opts.Flags.CPPFLAGS)
		}
		res, err := opts.HeaderProbe.Probe(ctx, req)
		if err != nil {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0154",
				Severity: diag.SeverityError,
				Span:     fileSpans[fp.File],
				Message:  fmt.Sprintf("header probe failed: %v", err),
			})
			continue
		}
		if res == nil {
			continue
		}
		if res.PreprocessedSource != "" {
			fp.ProbedPreprocessed = res.PreprocessedSource
			probed := parseProbedPreprocessed(res.PreprocessedSource, allSyms)
			fp.Decls.merge(probed)
			pa.Preamble.merge(probed)
		}
		if res.Decls != nil {
			probed := filterProbedDecls(res.Decls, allSyms)
			fp.Decls.merge(probed)
			pa.Preamble.merge(probed)
		}
	}
}

func resolveObjectMacrosMulti(ctx context.Context, pa *PackageAnalysis, opts AnalyzeOptions) {
	if pa == nil || pa.Preamble == nil || len(pa.Preamble.ObjectMacros) == 0 {
		return
	}
	var macroNames []string
	seen := make(map[string]bool)
	for _, r := range pa.Refs {
		name := r.Name
		if seen[name] || isResolvedBeforeMacro(name, pa, opts.Target) {
			continue
		}
		if _, ok := pa.Preamble.ObjectMacros[name]; ok {
			seen[name] = true
			macroNames = append(macroNames, name)
		}
	}
	if len(macroNames) == 0 {
		return
	}
	slices.Sort(macroNames)

	macrosByFP := make(map[*FilePreamble][]string)
	for _, name := range macroNames {
		owner := findMacroOwner(pa, name)
		macrosByFP[owner] = append(macrosByFP[owner], name)
	}

	probedTypes := make(map[string]CType)
	if mp, ok := opts.HeaderProbe.(MacroTypeProber); ok && mp != nil {
		for _, fp := range pa.FilePreambles {
			names := macrosByFP[fp]
			if len(names) == 0 {
				continue
			}
			req := HeaderProbeRequest{
				Target:   opts.Target,
				Includes: slices.Clone(fp.Decls.Includes),
				Preamble: fp.Raw,
				Symbols:  names,
			}
			if opts.Flags != nil {
				req.CFLAGS = slices.Clone(opts.Flags.CFLAGS)
				req.CPPFLAGS = slices.Clone(opts.Flags.CPPFLAGS)
			}
			if types, err := mp.ProbeMacroTypes(ctx, req, names); err == nil {
				for k, v := range types {
					probedTypes[k] = v
				}
			}
		}
	}

	extraByFP := make(map[*FilePreamble][]string)
	for _, name := range macroNames {
		owner := findMacroOwner(pa, name)
		ct, ok := probedTypes[name]
		if !ok {
			decls := pa.Preamble
			if owner != nil {
				decls = owner.Decls
			}
			ct, ok = inferObjectMacroType(pa.Preamble.ObjectMacros[name], decls, 0)
		}
		if !ok {
			continue
		}
		pa.Preamble.ObjectMacroTypes[name] = ct
		if ct.IsStruct && ct.Tag != "" {
			if _, has := pa.Preamble.Structs[ct.Tag]; !has {
				extraByFP[owner] = append(extraByFP[owner], "struct_"+ct.Tag)
			}
		} else if ct.IsUnion && ct.Tag != "" {
			if _, has := pa.Preamble.Unions[ct.Tag]; !has {
				extraByFP[owner] = append(extraByFP[owner], "union_"+ct.Tag)
			}
		} else if ct.Base != "" {
			if _, isPrim := PrimitiveGoType(canonicalizeCBaseType(ct.Base), opts.Target); !isPrim {
				if _, has := pa.Preamble.Typedefs[ct.Base]; !has {
					extraByFP[owner] = append(extraByFP[owner], ct.Base)
				}
			}
		}
	}
	for _, fp := range pa.FilePreambles {
		extra := extraByFP[fp]
		if len(extra) > 0 && fp.ProbedPreprocessed != "" {
			probed := parseProbedPreprocessed(fp.ProbedPreprocessed, extra)
			fp.Decls.merge(probed)
			pa.Preamble.merge(probed)
		}
	}
}

func findMacroOwner(pa *PackageAnalysis, name string) *FilePreamble {
	for _, fp := range pa.FilePreambles {
		if fp.OwnObjectMacros[name] {
			return fp
		}
	}
	for _, fp := range pa.FilePreambles {
		if _, ok := fp.Decls.ObjectMacros[name]; ok {
			return fp
		}
	}
	if len(pa.FilePreambles) > 0 {
		return pa.FilePreambles[0]
	}
	return nil
}

func inferInlineNonBlockingMulti(pa *PackageAnalysis, flags *ResolvedFlags) {
	if pa == nil || hasCxxCompileFlags(flags) {
		return
	}
	exportedSyms := make(map[string]bool, len(pa.Exports))
	for _, ef := range pa.Exports {
		if ef.ExportName != "" {
			exportedSyms[ef.ExportName] = true
		}
	}
	for _, fp := range pa.FilePreambles {
		defined := make(map[string]bool)
		for name, fn := range fp.Decls.Funcs {
			if fn != nil && fn.HasBody {
				defined[name] = true
			}
		}
		if len(defined) == 0 {
			continue
		}
		proven := inferInlineNonBlockingUnit(fp.Raw, fp.Decls, exportedSyms, defined, fp.ProbedPreprocessed)
		for name := range proven {
			if fn := fp.StaticFuncs[name]; fn != nil && fn.HasBody {
				fn.InferredNonBlocking = true
			}
			key := pa.scopedStaticKey(fp.File, name)
			if key == "" {
				key = name
			}
			if fn := pa.Funcs[key]; fn != nil && fn.HasBody {
				fn.InferredNonBlocking = true
			}
		}
	}
}

func emitCompanionCSources(pa *PackageAnalysis, hasExportHeader bool) []GeneratedFile {
	if pa == nil {
		return nil
	}
	if len(pa.FilePreambles) <= 1 {
		cSrc := emitCompanionCSource(pa, hasExportHeader)
		cSrc = appendMacroCompanionC(cSrc, pa, hasExportHeader)
		if len(cSrc) == 0 {
			return nil
		}
		return []GeneratedFile{{Filename: "_llgo_cgo_preamble.c", Content: cSrc}}
	}

	staticKeysByFP := make(map[*FilePreamble][]string)
	for _, key := range slices.Sorted(maps.Keys(pa.Funcs)) {
		fn := pa.Funcs[key]
		if fn == nil || !fn.IsStatic || !fn.HasBody {
			continue
		}
		if owner := pa.StaticKeyOwner[key]; owner != nil {
			staticKeysByFP[owner] = append(staticKeysByFP[owner], key)
		}
	}
	macrosByFP := make(map[*FilePreamble][]string)
	for _, name := range slices.Sorted(maps.Keys(pa.Macros)) {
		owner := findMacroOwner(pa, name)
		if owner != nil {
			macrosByFP[owner] = append(macrosByFP[owner], name)
		}
	}

	var active []*FilePreamble
	for _, fp := range pa.FilePreambles {
		if fp.Decls.HasNonTrivialCode || len(staticKeysByFP[fp]) > 0 || len(macrosByFP[fp]) > 0 {
			active = append(active, fp)
		}
	}
	if len(active) == 0 {
		cSrc := emitCompanionCSource(pa, hasExportHeader)
		cSrc = appendMacroCompanionC(cSrc, pa, hasExportHeader)
		if len(cSrc) == 0 {
			return nil
		}
		return []GeneratedFile{{Filename: "_llgo_cgo_preamble.c", Content: cSrc}}
	}

	units := make([]GeneratedFile, 0, len(active))
	for i, fp := range active {
		src := emitFileCompanionCSource(pa, fp, staticKeysByFP[fp], macrosByFP[fp], hasExportHeader)
		if len(src) == 0 {
			continue
		}
		fname := "_llgo_cgo_preamble.c"
		if len(active) > 1 {
			fname = fmt.Sprintf("_llgo_cgo_preamble_%d.c", i)
		}
		units = append(units, GeneratedFile{Filename: fname, Content: src})
	}
	return units
}

func emitFileCompanionCSource(
	pa *PackageAnalysis,
	fp *FilePreamble,
	staticKeys []string,
	macroNames []string,
	hasExportHeader bool,
) []byte {
	var b strings.Builder
	b.WriteString("/* Code generated by llgo cgo; DO NOT EDIT. */\n\n")
	includeExportHeader := hasExportHeader
	if includeExportHeader && fp.Decls.HasNonTrivialCode {
		for _, ef := range pa.Exports {
			if _, declared := fp.Decls.Funcs[ef.ExportName]; declared {
				includeExportHeader = false
				break
			}
		}
	}
	if includeExportHeader {
		b.WriteString("#include \"_cgo_export.h\"\n\n")
	}
	if fp.Raw != "" {
		b.WriteString(fp.Raw)
		b.WriteString("\n\n")
	}
	for _, key := range staticKeys {
		fn := pa.Funcs[key]
		if fn == nil || !fn.IsStatic || !fn.HasBody {
			continue
		}
		writeStaticWrapper(&b, key, fn)
	}
	for _, name := range macroNames {
		fmt.Fprintf(&b, "__typeof__(0 ? (%s) : (%s)) _llgo_cgo_macro_%s(void) {\n\treturn (%s);\n}\n\n", name, name, name, name)
	}
	return []byte(b.String())
}

func writeStaticWrapper(b *strings.Builder, key string, fn *CFuncDecl) {
	retC := "void"
	if !fn.IsVoid {
		retC = fn.Return.CString()
	}
	var params, args []string
	if len(fn.Params) == 0 {
		params = []string{"void"}
	} else {
		for i, p := range fn.Params {
			pname := fmt.Sprintf("p%d", i)
			params = append(params, p.Type.CString()+" "+pname)
			args = append(args, pname)
		}
	}
	fmt.Fprintf(b, "%s _llgo_cgo_static_%s(%s) {\n", retC, key, strings.Join(params, ", "))
	if fn.IsVoid {
		fmt.Fprintf(b, "\t%s(%s);\n}\n\n", fn.Name, strings.Join(args, ", "))
	} else {
		fmt.Fprintf(b, "\treturn %s(%s);\n}\n\n", fn.Name, strings.Join(args, ", "))
	}
}
