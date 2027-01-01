package dag

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

const (
	driverConfigRevision     = "llgo-driver-v57"
	diskFrontendCacheVersion = 29
)

func writeLenStr(w io.Writer, s string) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(len(s)))
	_, _ = w.Write(buf[:])
	_, _ = io.WriteString(w, s)
}

func writeU64(w io.Writer, v uint64) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], v)
	_, _ = w.Write(buf[:])
}

func boolByte(b bool) byte {
	if b {
		return 1
	}
	return 0
}

func deriveDiskKey(tag string, key [32]byte) [32]byte {
	h := sha256.New()
	writeLenStr(h, tag)
	writeCompilerRevision(h)
	h.Write(key[:])
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func (d *Driver) computeNodeSourceDigest(
	node *packages.GraphNode,
	pkgPath string,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	buildTags []string,
	overlay map[string][]byte,
) ([32]byte, error) {
	sum, _, err := d.computeNodeSourceDigestWithIndex(node, pkgPath, spec, goTC, buildTags, newOverlayIndex(overlay))
	return sum, err
}

func (d *Driver) computeNodeSourceDigestWithIndex(
	node *packages.GraphNode,
	pkgPath string,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	buildTags []string,
	ovIdx *overlayIndex,
) ([32]byte, int64, error) {
	return d.computeNodeSourceDigestWithEnv(node, pkgPath, spec, goTC, buildTags, ovIdx, nil)
}

func (d *Driver) computeNodeSourceDigestWithEnv(
	node *packages.GraphNode,
	pkgPath string,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	buildTags []string,
	ovIdx *overlayIndex,
	srcEnv *sourceDigestEnv,
) ([32]byte, int64, error) {
	h := sha256.New()
	writeLenStr(h, "llgo-pkg-src-v3")
	writeLenStr(h, pkgPath)
	writeLenStr(h, node.GoVersion)
	goMinor := 0
	if goTC != nil {
		goMinor = goTC.Minor
	}
	writeU64(h, uint64(goMinor))
	h.Write([]byte{byte(node.Scope())})
	writeLenStr(h, spec.GOOS)
	writeLenStr(h, spec.GOARCH)
	writeLenStr(h, spec.Triple)
	writeLenStr(h, spec.CPU)
	writeLenStr(h, spec.Features)
	writeU64(h, uint64(spec.WordSize()))
	writeU64(h, uint64(spec.PtrSize()))

	allTags := make([]string, 0, len(buildTags)+len(spec.BuildTags))
	allTags = append(allTags, buildTags...)
	allTags = append(allTags, spec.BuildTags...)
	slices.Sort(allTags)
	allTags = slices.Compact(allTags)
	writeU64(h, uint64(len(allTags)))
	for _, tag := range allTags {
		writeLenStr(h, tag)
	}

	var cgoEnvDigest [32]byte
	if srcEnv != nil {
		cgoEnvDigest = srcEnv.cgoEnvDigest
	} else {
		cgoEnvDigest = captureCGoEnvDigest()
	}
	h.Write(cgoEnvDigest[:])

	hashFileList := func(paths []string) (int64, error) {
		sorted := slices.Clone(paths)
		slices.Sort(sorted)
		sorted = slices.Compact(sorted)
		writeU64(h, uint64(len(sorted)))
		var totalBytes int64
		for _, p := range sorted {
			writeLenStr(h, filepath.Base(p))
			if sum, sz, deleted, ok := ovIdx.lookupDigestAndSize(p, node); ok {
				if deleted {
					h.Write([]byte{0})
					continue
				}
				h.Write([]byte{1})
				h.Write(sum[:])
				totalBytes += sz
				continue
			}
			h.Write([]byte{1})
			sum, sz, _, err := d.statIndex.DigestAndSize(p)
			if err != nil {
				return 0, err
			}
			h.Write(sum[:])
			totalBytes += sz
		}
		return totalBytes, nil
	}

	goBytes, err := hashFileList(node.GoFiles)
	if err != nil {
		return [32]byte{}, 0, err
	}
	if _, err := hashFileList(node.AsmFiles); err != nil {
		return [32]byte{}, 0, err
	}

	// Collect all sibling native/header files in node.Dir (plus node metadata
	// and virtual overlay entries) so editing any local .h/.c/.S invalidates
	// L1/L2 without re-hashing Plan 9 .s files already covered by node.AsmFiles.
	siblings := collectSiblingNativeFilesWithIndex(node, ovIdx)
	if _, err := hashFileList(siblings); err != nil {
		return [32]byte{}, 0, err
	}

	embedFiles := slices.Clone(node.EmbedFiles)
	slices.Sort(embedFiles)
	writeU64(h, uint64(len(embedFiles)))
	for _, ef := range embedFiles {
		writeLenStr(h, ef)
		full := ef
		if !filepath.IsAbs(full) {
			full = filepath.Join(node.Dir, filepath.FromSlash(ef))
		}
		if sum, _, _, ok := ovIdx.lookupDigestAndSize(full, node); ok {
			h.Write(sum[:])
			continue
		}
		sum, _, err := d.statIndex.Digest(full)
		if err != nil {
			return [32]byte{}, 0, err
		}
		h.Write(sum[:])
	}

	var out [32]byte
	h.Sum(out[:0])
	return d.compilerKey(out), goBytes, nil
}

func isSiblingNativeExt(name string) bool {
	ext := filepath.Ext(name)
	if ext == ".S" {
		return true
	}
	switch strings.ToLower(ext) {
	case ".h", ".hh", ".hpp", ".hxx", ".c", ".cc", ".cpp", ".cxx", ".m", ".mm", ".asm":
		return true
	default:
		return false
	}
}

func collectSiblingNativeFiles(node *packages.GraphNode, overlay map[string][]byte) []string {
	return collectSiblingNativeFilesWithIndex(node, newOverlayIndex(overlay))
}

func collectSiblingNativeFilesWithIndex(node *packages.GraphNode, ovIdx *overlayIndex) []string {
	seen := make(map[string]struct{}, len(node.HeaderFiles)+len(node.NativeFiles))
	add := func(p string) {
		if p == "" {
			return
		}
		seen[filepath.Clean(p)] = struct{}{}
	}
	for _, p := range node.HeaderFiles {
		add(p)
	}
	for _, p := range node.NativeFiles {
		add(p)
	}
	if node.Dir != "" {
		cleanDir := filepath.Clean(node.Dir)
		if entries, err := os.ReadDir(cleanDir); err == nil {
			for _, ent := range entries {
				if ent.IsDir() || !isSiblingNativeExt(ent.Name()) {
					continue
				}
				full := filepath.Join(cleanDir, ent.Name())
				if data, ok := ovIdx.lookup(full, node); ok && data == nil {
					continue
				}
				add(full)
			}
		}
		for _, ck := range ovIdx.siblingNativeInDir(cleanDir) {
			add(ck)
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func lookupOverlay(path string, node *packages.GraphNode, overlay map[string][]byte) ([]byte, bool) {
	clean := filepath.Clean(path)
	if node != nil && node.SourceOverlay != nil {
		if data, ok := node.SourceOverlay[path]; ok {
			return data, true
		}
		if data, ok := node.SourceOverlay[clean]; ok {
			return data, true
		}
		if !filepath.IsAbs(clean) {
			if abs, err := filepath.Abs(clean); err == nil {
				if data, ok := node.SourceOverlay[abs]; ok {
					return data, true
				}
			}
		}
	}
	if overlay != nil {
		if data, ok := overlay[path]; ok {
			return data, true
		}
		if data, ok := overlay[clean]; ok {
			return data, true
		}
		if !filepath.IsAbs(clean) {
			if abs, err := filepath.Abs(clean); err == nil {
				if data, ok := overlay[abs]; ok {
					return data, true
				}
			}
		}
	}
	return nil, false
}

func readSourceBytes(path string, node *packages.GraphNode, overlay map[string][]byte) ([]byte, error) {
	if data, ok := lookupOverlay(path, node, overlay); ok {
		return data, nil
	}
	return os.ReadFile(path)
}

func readEmbedMap(node *packages.GraphNode, overlay map[string][]byte) (map[string][]byte, error) {
	if len(node.EmbedFiles) == 0 {
		return nil, nil
	}
	out := make(map[string][]byte, len(node.EmbedFiles))
	for _, ef := range node.EmbedFiles {
		full := ef
		if !filepath.IsAbs(full) {
			full = filepath.Join(node.Dir, filepath.FromSlash(ef))
		}
		data, err := readSourceBytes(full, node, overlay)
		if err != nil {
			return nil, err
		}
		out[ef] = data
	}
	return out, nil
}

func computeStage12Key(tag string, srcDigest [32]byte, depHashes [][32]byte) [32]byte {
	h := sha256.New()
	writeLenStr(h, tag)
	writeCompilerRevision(h)
	h.Write(srcDigest[:])
	writeU64(h, uint64(len(depHashes)))
	for _, dh := range depHashes {
		h.Write(dh[:])
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func computePlanConfigSalt(spec *target.Spec, mode build.BuildMode) [32]byte {
	h := sha256.New()
	writeLenStr(h, "llgo-plan-salt-v1")
	writeCompilerRevision(h)
	writeLenStr(h, spec.Triple)
	writeLenStr(h, spec.GOOS)
	writeLenStr(h, spec.GOARCH)
	h.Write([]byte{byte(mode)})
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func computeCodegenConfigDigest(spec *target.Spec, cfg build.Config, gcName string, coroMode compiler.CoroMode) [32]byte {
	return computeCodegenConfigDigestWithPGO(spec, cfg, gcName, coroMode, [32]byte{}, disableDStackForBuild(spec, coroMode))
}

func computeCodegenConfigDigestWithPGO(spec *target.Spec, cfg build.Config, gcName string, coroMode compiler.CoroMode, pgoDigest [32]byte, disableDStack bool) [32]byte {
	ldSpec, _ := build.ParseLDFlags(cfg.LDFlags)
	effDbg := effectiveBuildDebugInfoWithArtifact(spec, cfg, ldSpec, false)
	h := sha256.New()
	writeLenStr(h, "llgo-codegen-cfg-v12")
	writeCompilerRevision(h)
	writeLenStr(h, spec.Triple)
	writeLenStr(h, spec.GOOS)
	writeLenStr(h, spec.GOARCH)
	writeLenStr(h, spec.CPU)
	writeLenStr(h, spec.Features)
	writeLenStr(h, spec.TargetABI)
	writeLenStr(h, effectiveRelocationModel(spec, cfg.Mode))
	writeLenStr(h, strings.TrimSpace(spec.CodeModel))
	writeLenStr(h, gcName)
	writeLenStr(h, coroMode.String())
	writeLenStr(h, strings.ToLower(strings.TrimSpace(cfg.LTO)))
	writeLenStr(h, cfg.LLVMPGO)
	h.Write([]byte{
		byte(cfg.OptLevel),
		byte(cfg.Mode),
		byte(cfg.PCLNMode),
		byte(cfg.DebugArtifact),
		boolByte(effDbg),
		boolByte(cfg.TrimPath),
		boolByte(cfg.Race),
		boolByte(cfg.ASan),
		boolByte(cfg.MSan),
		boolByte(spec.IsBareMetal()),
		boolByte(cfg.SaturatingFloatToInt),
		boolByte(disableDStack),
	})
	var out [32]byte
	h.Sum(out[:0])
	return mixCodegenPGOAndCoverDigest(out, cfg, pgoDigest)
}

func estimateGoIRBytes(p *goir.Package) int64 {
	if p == nil {
		return 0
	}
	var n int64 = 1024 + int64(p.NumTypes())*96 + int64(p.NumGlobals())*128 + int64(p.NumSymbols())*32
	for fi := range p.NumFuncs() {
		fn := p.FuncAt(fi)
		n += 256 + int64(fn.NumBlocks())*64 + int64(fn.NumValues())*48
	}
	return n
}

// estimateGoIRCodegenCost estimates native optimization cost for LPT package
// ranking, adding a superlinear O(V^2) single-function term so packages with
// oversized solo functions start immediately at codegen start.
func estimateGoIRCodegenCost(p *goir.Package) int64 {
	if p == nil {
		return 0
	}
	var lin int64 = 1024 + int64(p.NumTypes())*96 + int64(p.NumGlobals())*128 + int64(p.NumSymbols())*32
	var totalSuper, maxSuper int64
	for fi := range p.NumFuncs() {
		fn := p.FuncAt(fi)
		if !fn.IsDefined() {
			continue
		}
		nb, nv := int64(fn.NumBlocks()), int64(fn.NumValues())
		lin += 256 + nb*64 + nv*48
		fv := nv + nb*4
		if fv > 512 {
			v := min(fv, 1<<20)
			s := (v * v) / 4
			totalSuper += s
			if s > maxSuper {
				maxSuper = s
			}
		}
	}
	// Weight the single heaviest function strongly because an oversized solo
	// unit cannot be parallelized across shards.
	return lin + totalSuper + maxSuper*16
}

type diskCgoMeta struct {
	PkgDir           string   `json:"pkg_dir"`
	SrcDigest        [32]byte `json:"src_digest"`
	CgoHash          [32]byte `json:"cgo_hash"`
	CPPFlags         []string `json:"cpp_flags,omitempty"`
	CFlags           []string `json:"c_flags,omitempty"`
	LDFlags          []string `json:"ld_flags,omitempty"`
	DarwinFrameworks []string `json:"darwin_frameworks,omitempty"`
	CompanionC       []byte   `json:"companion_c,omitempty"`
	ExportHeader     []byte   `json:"export_header,omitempty"`
}

func toDiskCgoMeta(m *cgoPkgMeta) *diskCgoMeta {
	if m == nil {
		return nil
	}
	return &diskCgoMeta{
		PkgDir:           m.pkgDir,
		SrcDigest:        m.srcDigest,
		CgoHash:          m.cgoHash,
		CPPFlags:         m.cppFlags,
		CFlags:           m.cFlags,
		LDFlags:          m.ldFlags,
		DarwinFrameworks: m.darwinFrameworks,
		CompanionC:       m.companionC,
		ExportHeader:     m.exportHeader,
	}
}

func fromDiskCgoMeta(m *diskCgoMeta) *cgoPkgMeta {
	if m == nil {
		return nil
	}
	return &cgoPkgMeta{
		pkgDir:           m.PkgDir,
		srcDigest:        m.SrcDigest,
		cgoHash:          m.CgoHash,
		cppFlags:         m.CPPFlags,
		cFlags:           m.CFlags,
		ldFlags:          m.LDFlags,
		darwinFrameworks: m.DarwinFrameworks,
		companionC:       m.CompanionC,
		exportHeader:     m.ExportHeader,
	}
}

type diskL2Index struct {
	Version       int                         `json:"v"`
	SummaryDigest [32]byte                    `json:"summary_digest"`
	SrcBytes      int64                       `json:"src_bytes,omitempty"`
	HasPkgInit    bool                        `json:"has_pkg_init"`
	DefinesMain   bool                        `json:"defines_main,omitempty"`
	HasGCRoots    bool                        `json:"has_gc_roots,omitempty"`
	HasTypelinks  bool                        `json:"has_typelinks,omitempty"`
	GoVersion     string                      `json:"go_version"`
	CgoMeta       *diskCgoMeta                `json:"cgo_meta,omitempty"`
	HasAsm        bool                        `json:"has_asm,omitempty"`
	AsmSigs       map[string]plan9asm.FuncSig `json:"asm_sigs,omitempty"`
	AsmGoAsmH     string                      `json:"asm_go_asm_h,omitempty"`
	AsmSymAliases map[string]string           `json:"asm_sym_aliases,omitempty"`
}

func newL2EntryFromDisk(pkgPath string, srcDigest, l2Key [32]byte, diskL2 *diskL2Index) *l2Entry {
	e := &l2Entry{
		pkgPath:       pkgPath,
		srcDigest:     srcDigest,
		l2Key:         l2Key,
		srcBytes:      diskL2.SrcBytes,
		summaryDigest: diskL2.SummaryDigest,
		hasPkgInit:    diskL2.HasPkgInit,
		definesMain:   diskL2.DefinesMain,
		hasGCRoots:    diskL2.HasGCRoots,
		hasTypelinks:  diskL2.HasTypelinks,
		goVersion:     diskL2.GoVersion,
		cgoMeta:       fromDiskCgoMeta(diskL2.CgoMeta),
		hasAsm:        diskL2.HasAsm,
		asmSigs:       diskL2.AsmSigs,
		asmGoAsmH:     diskL2.AsmGoAsmH,
		asmSymAliases: diskL2.AsmSymAliases,
	}
	e.exportSaved.Store(true)
	e.summarySaved.Store(true)
	return e
}

func loadDiskL2Summary(dc *DiskCache, l2Key [32]byte) ([]byte, bool) {
	if dc == nil {
		return nil, false
	}
	ref, hit, err := dc.Get(deriveDiskKey("llgo-disk-l2sum-v7", l2Key))
	if err != nil || !hit {
		return nil, false
	}
	raw, err := os.ReadFile(ref.Path)
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	return raw, true
}

func saveDiskL2Summary(dc *DiskCache, l2Key [32]byte, raw []byte) bool {
	if dc == nil || len(raw) == 0 {
		return false
	}
	key := deriveDiskKey("llgo-disk-l2sum-v7", l2Key)
	if dc.Has(key) {
		return true
	}
	_, err := dc.PutBytes(key, raw)
	return err == nil
}

func loadDiskL2ExportIR(dc *DiskCache, l2Key [32]byte) (*goir.Package, bool) {
	if dc == nil {
		return nil, false
	}
	ref, hit, err := dc.Get(deriveDiskKey("llgo-disk-l2exp-v1", l2Key))
	if err != nil || !hit {
		return nil, false
	}
	raw, err := os.ReadFile(ref.Path)
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	pkg, err := goir.DecodeExportedBodies(raw)
	if err != nil {
		return nil, false
	}
	return pkg, true
}

func encodeDiskL2ExportIR(dc *DiskCache, l2Key [32]byte, pkg *goir.Package) (raw []byte, alreadyOnDisk bool) {
	if dc == nil || pkg == nil {
		return nil, false
	}
	key := deriveDiskKey("llgo-disk-l2exp-v1", l2Key)
	if dc.Has(key) {
		return nil, true
	}
	inlineSyms := pkg.SummaryInlineSyms(pkg.PkgPath() == "runtime")
	raw, err := goir.EncodeExportedBodies(pkg, inlineSyms)
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	return raw, false
}

func saveDiskL2ExportIRBytes(dc *DiskCache, l2Key [32]byte, raw []byte) (saved bool, diskReadable bool) {
	if dc == nil || len(raw) == 0 {
		return false, false
	}
	key := deriveDiskKey("llgo-disk-l2exp-v1", l2Key)
	if dc.Has(key) {
		return true, true
	}
	if _, err := dc.PutBytes(key, raw); err != nil {
		return false, false
	}
	return true, dc.Has(key)
}

func saveDiskL2ExportIR(dc *DiskCache, l2Key [32]byte, pkg *goir.Package) bool {
	raw, already := encodeDiskL2ExportIR(dc, l2Key, pkg)
	if already {
		return true
	}
	saved, _ := saveDiskL2ExportIRBytes(dc, l2Key, raw)
	return saved
}

func loadDiskPlan(dc *DiskCache, planKey [32]byte) (*ipa.ProgramFacts, bool) {
	facts, _, ok := loadDiskPlanWithRef(dc, planKey)
	return facts, ok
}

func loadDiskPlanWithRef(dc *DiskCache, planKey [32]byte) (*ipa.ProgramFacts, ArtifactRef, bool) {
	if dc == nil {
		return nil, ArtifactRef{}, false
	}
	ref, hit, err := dc.Get(deriveDiskKey("llgo-disk-plan-v2", planKey))
	if err != nil || !hit {
		return nil, ArtifactRef{}, false
	}
	raw, err := os.ReadFile(ref.Path)
	if err != nil {
		return nil, ArtifactRef{}, false
	}
	facts, err := ipa.UnmarshalProgramFactsLazy(raw)
	if err != nil {
		return nil, ArtifactRef{}, false
	}
	return facts, ref, true
}

func saveDiskPlan(dc *DiskCache, planKey [32]byte, result *compiler.AnalyzeResult) {
	raw, err := result.EncodedFacts()
	if err != nil {
		return
	}
	_, _ = dc.PutBytes(deriveDiskKey("llgo-disk-plan-v2", planKey), raw)
}

func shardManifestConfig(pkgCfg [32]byte, opts lir.ShardOptions) [32]byte {
	h := sha256.New()
	h.Write([]byte("llgo-shard-manifest-v1\x00"))
	h.Write(pkgCfg[:])
	for _, v := range []int{opts.TargetShardWeight, opts.SoloFuncWeight, opts.MaxShards, opts.MinFuncsToShard, opts.FixedBuckets, opts.MinDataShardWeight} {
		writeU64(h, uint64(v))
	}
	if opts.MaxShardWeight != 0 {
		writeU64(h, uint64(opts.MaxShardWeight))
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func computePreAsmKey(l2Key [32]byte, sigs map[string]plan9asm.FuncSig, goAsmH string, aliases map[string]string) [32]byte {
	h := sha256.New()
	writeLenStr(h, "llgo-pre-asm-v6")
	h.Write(l2Key[:])
	writeLenStr(h, goAsmH)
	writeU64(h, uint64(len(aliases)))
	for _, k := range slices.Sorted(maps.Keys(aliases)) {
		writeLenStr(h, k)
		writeLenStr(h, aliases[k])
	}
	writeU64(h, uint64(len(sigs)))
	writeSlots := func(slots []plan9asm.Slot) {
		writeU64(h, uint64(len(slots)))
		for _, s := range slots {
			writeLenStr(h, s.Name)
			h.Write([]byte{byte(s.Kind), boolByte(s.HasOffset)})
			writeU64(h, uint64(s.Offset))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(sigs)) {
		writeLenStr(h, k)
		sig := sigs[k]
		h.Write([]byte{byte(sig.ABI)})
		writeSlots(sig.Params)
		writeSlots(sig.Results)
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func selectBackendArtifact(out *backend.CompileOutput, opts backend.Options) ([]byte, error) {
	if out == nil {
		return nil, errors.New("backend returned nil CompileOutput")
	}
	if opts.EmitBitcode && !opts.EmitObject {
		if len(out.Bitcode) == 0 {
			return nil, errors.New("backend emitted empty LTO bitcode")
		}
		return out.Bitcode, nil
	}
	if len(out.Object) == 0 {
		return nil, errors.New("backend emitted empty object bytes")
	}
	return out.Object, nil
}
