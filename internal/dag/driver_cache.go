package dag

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

const (
	driverConfigRevision     = "llgo-driver-v49"
	diskFrontendCacheVersion = 23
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
	h := sha256.New()
	writeLenStr(h, "llgo-pkg-src-v2")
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

	for _, envKey := range []string{"CGO_ENABLED", "CGO_CPPFLAGS", "CGO_CFLAGS", "CGO_CXXFLAGS", "CGO_LDFLAGS", "PKG_CONFIG", "PKG_CONFIG_PATH", "PKG_CONFIG_LIBDIR"} {
		writeLenStr(h, envKey)
		writeLenStr(h, os.Getenv(envKey))
	}

	hashFileList := func(paths []string) error {
		sorted := slices.Clone(paths)
		slices.Sort(sorted)
		sorted = slices.Compact(sorted)
		writeU64(h, uint64(len(sorted)))
		for _, p := range sorted {
			writeLenStr(h, filepath.Base(p))
			if data, ok := lookupOverlay(p, node, overlay); ok {
				if data == nil {
					h.Write([]byte{0})
					continue
				}
				h.Write([]byte{1})
				sum := sha256.Sum256(data)
				h.Write(sum[:])
				continue
			}
			h.Write([]byte{1})
			sum, _, err := d.statIndex.Digest(p)
			if err != nil {
				return err
			}
			h.Write(sum[:])
		}
		return nil
	}

	if err := hashFileList(node.GoFiles); err != nil {
		return [32]byte{}, err
	}
	if err := hashFileList(node.AsmFiles); err != nil {
		return [32]byte{}, err
	}

	// Collect all sibling native/header/asm files in node.Dir (plus node metadata
	// and virtual overlay entries) so editing any local .h/.c/.s invalidates L1/L2.
	siblings := collectSiblingNativeFiles(node, overlay)
	if err := hashFileList(siblings); err != nil {
		return [32]byte{}, err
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
		if data, ok := lookupOverlay(full, node, overlay); ok {
			sum := sha256.Sum256(data)
			h.Write(sum[:])
			continue
		}
		sum, _, err := d.statIndex.Digest(full)
		if err != nil {
			return [32]byte{}, err
		}
		h.Write(sum[:])
	}

	var out [32]byte
	h.Sum(out[:0])
	return out, nil
}

func isSiblingNativeExt(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".h", ".hh", ".hpp", ".hxx", ".c", ".cc", ".cpp", ".cxx", ".s", ".m", ".mm", ".asm":
		return true
	default:
		return false
	}
}

func collectSiblingNativeFiles(node *packages.GraphNode, overlay map[string][]byte) []string {
	seen := make(map[string]struct{}, len(node.HeaderFiles)+len(node.NativeFiles)+len(node.AsmFiles))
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
	for _, p := range node.AsmFiles {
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
				if data, ok := lookupOverlay(full, node, overlay); ok && data == nil {
					continue
				}
				add(full)
			}
		}
		for k, v := range overlay {
			if v == nil {
				continue
			}
			ck := filepath.Clean(k)
			if filepath.Dir(ck) == cleanDir && isSiblingNativeExt(ck) {
				add(ck)
			}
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
		if abs, err := filepath.Abs(clean); err == nil {
			if data, ok := node.SourceOverlay[abs]; ok {
				return data, true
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
		if abs, err := filepath.Abs(clean); err == nil {
			if data, ok := overlay[abs]; ok {
				return data, true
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

func computeCodegenConfigDigest(spec *target.Spec, cfg build.Config, gcName string, coroMode coro.Mode) [32]byte {
	return computeCodegenConfigDigestWithPGO(spec, cfg, gcName, coroMode, [32]byte{})
}

func computeCodegenConfigDigestWithPGO(spec *target.Spec, cfg build.Config, gcName string, coroMode coro.Mode, pgoDigest [32]byte) [32]byte {
	ldSpec, _ := build.ParseLDFlags(cfg.LDFlags)
	effDbg := effectiveBuildDebugInfoWithArtifact(spec, cfg, ldSpec, false)
	h := sha256.New()
	writeLenStr(h, "llgo-codegen-cfg-v10")
	writeCompilerRevision(h)
	writeLenStr(h, spec.Triple)
	writeLenStr(h, spec.GOOS)
	writeLenStr(h, spec.GOARCH)
	writeLenStr(h, spec.CPU)
	writeLenStr(h, spec.Features)
	writeLenStr(h, spec.TargetABI)
	writeLenStr(h, effectiveRelocationModel(spec, cfg.Mode))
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

var diskL1BinMagic = [4]byte{'L', 'L', 'G', '1'}

func loadDiskL1(dc *DiskCache, l1Key [32]byte) (*l1Entry, bool) {
	if dc == nil {
		return nil, false
	}
	ref, hit, err := dc.Get(deriveDiskKey("llgo-disk-l1-v3", l1Key))
	if err != nil || !hit {
		return nil, false
	}
	raw, err := os.ReadFile(ref.Path)
	if err != nil || len(raw) < 4+32+4 {
		return nil, false
	}
	if raw[0] != diskL1BinMagic[0] || raw[1] != diskL1BinMagic[1] || raw[2] != diskL1BinMagic[2] || raw[3] != diskL1BinMagic[3] {
		return nil, false
	}
	var exportHash [32]byte
	copy(exportHash[:], raw[4:36])
	verLen := binary.LittleEndian.Uint32(raw[36:40])
	if uint64(verLen) > uint64(len(raw)-40) {
		return nil, false
	}
	end := 40 + int(verLen)
	goVersion := string(raw[40:end])
	exportData := raw[end:]
	return &l1Entry{
		exportData: exportData,
		exportHash: exportHash,
		goVersion:  goVersion,
	}, true
}

func saveDiskL1(dc *DiskCache, l1Key [32]byte, e *l1Entry) {
	if dc == nil || e == nil {
		return
	}
	buf := make([]byte, 4+32+4+len(e.goVersion)+len(e.exportData))
	copy(buf[0:4], diskL1BinMagic[:])
	copy(buf[4:36], e.exportHash[:])
	binary.LittleEndian.PutUint32(buf[36:40], uint32(len(e.goVersion)))
	copy(buf[40:40+len(e.goVersion)], e.goVersion)
	copy(buf[40+len(e.goVersion):], e.exportData)
	_, _ = dc.PutBytes(deriveDiskKey("llgo-disk-l1-v3", l1Key), buf)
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
	return &l2Entry{
		pkgPath:       pkgPath,
		srcDigest:     srcDigest,
		l2Key:         l2Key,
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
}

func loadDiskL2Index(dc *DiskCache, l2Key [32]byte) (*diskL2Index, bool) {
	if dc == nil {
		return nil, false
	}
	ref, hit, err := dc.Get(deriveDiskKey("llgo-disk-l2idx-v2", l2Key))
	if err != nil || !hit {
		return nil, false
	}
	raw, err := os.ReadFile(ref.Path)
	if err != nil {
		return nil, false
	}
	var rec diskL2Index
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Version != diskFrontendCacheVersion {
		return nil, false
	}
	return &rec, true
}

func saveDiskL2Index(dc *DiskCache, l2Key [32]byte, e *l2Entry) {
	if dc == nil || e == nil {
		return
	}
	asmSigs, asmGoAsmH, asmSymAliases := e.asmMetaSnapshot()
	raw, err := json.Marshal(diskL2Index{
		Version:       diskFrontendCacheVersion,
		SummaryDigest: e.summaryDigest,
		HasPkgInit:    e.hasPkgInit,
		DefinesMain:   e.definesMain,
		HasGCRoots:    e.hasGCRoots,
		HasTypelinks:  e.hasTypelinks,
		GoVersion:     e.goVersion,
		CgoMeta:       toDiskCgoMeta(e.cgoMeta),
		HasAsm:        e.hasAsm,
		AsmSigs:       asmSigs,
		AsmGoAsmH:     asmGoAsmH,
		AsmSymAliases: asmSymAliases,
	})
	if err != nil {
		return
	}
	_, _ = dc.PutBytes(deriveDiskKey("llgo-disk-l2idx-v2", l2Key), raw)
}

func loadDiskL2Summary(dc *DiskCache, l2Key [32]byte) ([]byte, bool) {
	if dc == nil {
		return nil, false
	}
	ref, hit, err := dc.Get(deriveDiskKey("llgo-disk-l2sum-v3", l2Key))
	if err != nil || !hit {
		return nil, false
	}
	raw, err := os.ReadFile(ref.Path)
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	return raw, true
}

func saveDiskL2Summary(dc *DiskCache, l2Key [32]byte, raw []byte) {
	if dc == nil || len(raw) == 0 {
		return
	}
	key := deriveDiskKey("llgo-disk-l2sum-v3", l2Key)
	if dc.Has(key) {
		return
	}
	_, _ = dc.PutBytes(key, raw)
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

func saveDiskL2ExportIR(dc *DiskCache, l2Key [32]byte, pkg *goir.Package) {
	if dc == nil || pkg == nil {
		return
	}
	key := deriveDiskKey("llgo-disk-l2exp-v1", l2Key)
	if dc.Has(key) {
		return
	}
	var inlineSyms map[string]bool
	isRuntime := pkg.PkgPath() == "runtime"
	if sum := pkg.Summary(); sum != nil {
		for _, fs := range sum.Funcs {
			if fs.InlineCandidate || (isRuntime && goir.IsRuntimeInlineHelper(fs.Sym)) {
				if inlineSyms == nil {
					inlineSyms = make(map[string]bool)
				}
				inlineSyms[fs.Sym] = true
			}
		}
	}
	raw, err := goir.EncodeExportedBodies(pkg, inlineSyms)
	if err != nil || len(raw) == 0 {
		return
	}
	_, _ = dc.PutBytes(key, raw)
}

func loadDiskPlan(dc *DiskCache, planKey [32]byte) (*ipa.ProgramFacts, bool) {
	if dc == nil {
		return nil, false
	}
	ref, hit, err := dc.Get(deriveDiskKey("llgo-disk-plan-v2", planKey))
	if err != nil || !hit {
		return nil, false
	}
	raw, err := os.ReadFile(ref.Path)
	if err != nil {
		return nil, false
	}
	facts, err := ipa.UnmarshalProgramFacts(raw)
	if err != nil {
		return nil, false
	}
	return facts, true
}

func saveDiskPlan(dc *DiskCache, planKey [32]byte, facts *ipa.ProgramFacts) {
	if dc == nil || facts == nil {
		return
	}
	raw, err := facts.MarshalBinary()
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
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func loadKeyManifestRefs(dc *DiskCache, manifestKey [32]byte, allowEmpty bool) ([]ArtifactRef, bool) {
	return loadKeyManifestRefsWithPCLN(dc, manifestKey, allowEmpty, false)
}

func loadKeyManifestRefsWithPCLN(dc *DiskCache, manifestKey [32]byte, allowEmpty, needPCLN bool) ([]ArtifactRef, bool) {
	ref, hit, err := dc.Get(manifestKey)
	if err != nil || !hit {
		return nil, false
	}
	raw, err := os.ReadFile(ref.Path)
	if err != nil {
		return nil, false
	}
	var hexKeys []string
	if err := json.Unmarshal(raw, &hexKeys); err != nil {
		return nil, false
	}
	if len(hexKeys) == 0 {
		if allowEmpty {
			return nil, true
		}
		return nil, false
	}
	refs := make([]ArtifactRef, len(hexKeys))
	for i, hk := range hexKeys {
		b, err := hex.DecodeString(hk)
		if err != nil || len(b) != 32 {
			return nil, false
		}
		var k [32]byte
		copy(k[:], b)
		sRef, sHit := getCachedObjectRef(dc, k, needPCLN)
		if !sHit {
			return nil, false
		}
		refs[i] = sRef
	}
	return refs, true
}

func storeKeyManifest(dc *DiskCache, manifestKey [32]byte, keys [][32]byte) {
	hexKeys := make([]string, len(keys))
	for i, k := range keys {
		hexKeys[i] = hex.EncodeToString(k[:])
	}
	raw, err := json.Marshal(hexKeys)
	if err != nil {
		return
	}
	_, _ = dc.PutBytes(manifestKey, raw)
}

func computePreAsmKey(l2Key [32]byte, sigs map[string]plan9asm.FuncSig, goAsmH string, aliases map[string]string) [32]byte {
	h := sha256.New()
	writeLenStr(h, "llgo-pre-asm-v5")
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
