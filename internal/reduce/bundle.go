package reduce

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/goir"
)

// Manifest mirrors the JSON action capture manifest format written by
// llgo build -work (internal/dag/compiler_record.go).
type Manifest struct {
	Version  int               `json:"Version"`
	Compiler string            `json:"Compiler"`
	Action   string            `json:"Action"`
	Package  string            `json:"Package"`
	Request  string            `json:"Request"`
	GoIR     string            `json:",omitempty"`
	Facts    string            `json:",omitempty"`
	Bodies   map[string]string `json:",omitempty"`
}

// Bundle represents a validated captured action manifest and its blob directory.
type Bundle struct {
	Dir          string
	ManifestPath string
	Manifest     Manifest
}

// LoadManifest reads and validates a captured action manifest and verifies that
// all referenced content-addressed blobs exist with intact SHA-256 digests.
func LoadManifest(path string) (*Bundle, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("reduce: parse manifest %s: %w", path, err)
	}
	if m.Version <= 0 || m.Action == "" || m.Request == "" {
		return nil, fmt.Errorf("reduce: invalid manifest %s (missing version, action, or request)", path)
	}
	dir := filepath.Dir(absPath)
	b := &Bundle{
		Dir:          dir,
		ManifestPath: absPath,
		Manifest:     m,
	}
	if err := b.verifyBlobs(); err != nil {
		return nil, fmt.Errorf("reduce: %s: %w", path, err)
	}
	return b, nil
}

// DiscoverActions scans a -work directory and returns all valid captured action
// manifests sorted by filename.
func DiscoverActions(dir string) ([]*Bundle, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		names = append(names, e.Name())
	}
	slices.Sort(names)
	var bundles []*Bundle
	for _, name := range names {
		b, err := LoadManifest(filepath.Join(absDir, name))
		if err != nil {
			continue
		}
		bundles = append(bundles, b)
	}
	if len(bundles) == 0 {
		return nil, fmt.Errorf("reduce: no valid action manifests found in %s", dir)
	}
	return bundles, nil
}

func (b *Bundle) verifyBlobs() error {
	for _, id := range b.referencedBlobIDs() {
		if _, err := readVerifiedBlob(b.Dir, id); err != nil {
			return err
		}
	}
	return nil
}

func (b *Bundle) referencedBlobIDs() []string {
	return manifestBlobIDs(b.Manifest)
}

func manifestBlobIDs(m Manifest) []string {
	seen := make(map[string]struct{}, 4+len(m.Bodies))
	var ids []string
	add := func(id string) {
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	add(m.Request)
	add(m.GoIR)
	add(m.Facts)
	bodyKeys := slices.Sorted(maps.Keys(m.Bodies))
	for _, k := range bodyKeys {
		add(m.Bodies[k])
	}
	return ids
}

func validateDigestID(id string) ([sha256.Size]byte, error) {
	var want [sha256.Size]byte
	raw, err := hex.DecodeString(id)
	if err != nil || len(raw) != sha256.Size {
		return want, fmt.Errorf("invalid artifact ID %q", id)
	}
	copy(want[:], raw)
	return want, nil
}

func readVerifiedBlob(dir, id string) ([]byte, error) {
	want, err := validateDigestID(id)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, id))
	if err != nil {
		return nil, fmt.Errorf("read artifact %s: %w", id, err)
	}
	sum := sha256.Sum256(data)
	if sum != want {
		return nil, fmt.Errorf("checksum mismatch for artifact %s", id)
	}
	return data, nil
}

// DecodeCompileRequest decodes the gob-encoded compiler.CompileRequest for a
// "package" action bundle.
func DecodeCompileRequest(b *Bundle) (*compiler.CompileRequest, error) {
	if b.Manifest.Action != "package" {
		return nil, fmt.Errorf("reduce: expected package action, got %q", b.Manifest.Action)
	}
	raw, err := readVerifiedBlob(b.Dir, b.Manifest.Request)
	if err != nil {
		return nil, err
	}
	var req compiler.CompileRequest
	if err := gob.NewDecoder(bytes.NewReader(raw)).Decode(&req); err != nil {
		return nil, fmt.Errorf("reduce: decode CompileRequest: %w", err)
	}
	return &req, nil
}

// EncodeCompileRequest encodes req in the exact gob wire format expected by
// llgo tool compile -replay.
func EncodeCompileRequest(req *compiler.CompileRequest) ([]byte, error) {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(req); err != nil {
		return nil, fmt.Errorf("reduce: encode CompileRequest: %w", err)
	}
	return buf.Bytes(), nil
}

// DecodeGoIR decodes the frozen Stage 2 GoIR Package from an "llvm" action.
func DecodeGoIR(b *Bundle) (*goir.Package, []byte, error) {
	if b.Manifest.Action != "llvm" {
		return nil, nil, fmt.Errorf("reduce: expected llvm action, got %q", b.Manifest.Action)
	}
	raw, err := readVerifiedBlob(b.Dir, b.Manifest.GoIR)
	if err != nil {
		return nil, nil, err
	}
	pkg, err := goir.DecodePackage(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("reduce: decode GoIR package: %w", err)
	}
	return pkg, raw, nil
}

// BundleBytes computes the total byte size of a manifest and its deduplicated
// referenced artifact blobs.
func BundleBytes(dir, manifestPath string, m Manifest) (int64, error) {
	fi, err := os.Stat(manifestPath)
	if err != nil {
		return 0, err
	}
	total := fi.Size()
	for _, id := range manifestBlobIDs(m) {
		bfi, err := os.Stat(filepath.Join(dir, id))
		if err != nil {
			return 0, err
		}
		total += bfi.Size()
	}
	return total, nil
}

// stageDir manages an isolated temporary directory for candidate evaluations
// so the original input bundle is never modified.
type stageDir struct {
	dir     string
	written map[string]bool
}

func newStageDir(src *Bundle) (*stageDir, error) {
	dir, err := os.MkdirTemp("", "llgo-reduce-stage-*")
	if err != nil {
		return nil, err
	}
	s := &stageDir{
		dir:     dir,
		written: make(map[string]bool, 8),
	}
	for _, id := range src.referencedBlobIDs() {
		srcPath := filepath.Join(src.Dir, id)
		dstPath := filepath.Join(dir, id)
		if err := linkOrCopyFile(srcPath, dstPath, 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return nil, err
		}
		s.written[id] = true
	}
	return s, nil
}

func (s *stageDir) Close() {
	if s != nil && s.dir != "" {
		_ = os.RemoveAll(s.dir)
	}
}

func (s *stageDir) writeBlob(data []byte) (string, error) {
	sum := sha256.Sum256(data)
	id := hex.EncodeToString(sum[:])
	if s.written[id] {
		return id, nil
	}
	if err := writeFileAtomic(filepath.Join(s.dir, id), data, 0o600); err != nil {
		return "", err
	}
	s.written[id] = true
	return id, nil
}

func (s *stageDir) stageManifest(m Manifest) (string, error) {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "", err
	}
	raw = append(raw, '\n')
	path := filepath.Join(s.dir, "candidate.json")
	if err := writeFileAtomic(path, raw, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// ExportResult describes the artifacts written to the output directory.
type ExportResult struct {
	OutDir       string
	ManifestPath string
	ReplayScript string
	SummaryPath  string
	ReproFile    string
	SourceFiles  []string
	BundleBytes  int64
}

func exportMinimizedBundle(
	src *Bundle,
	stage *stageDir,
	outDir string,
	finalManifest Manifest,
	compileReq *compiler.CompileRequest,
	summaryText string,
) (*ExportResult, error) {
	absOut, err := filepath.Abs(outDir)
	if err != nil {
		return nil, err
	}
	if SamePath(absOut, src.Dir) {
		return nil, fmt.Errorf("reduce: output directory %s must differ from input bundle directory %s", absOut, src.Dir)
	}
	if err := os.MkdirAll(absOut, 0o755); err != nil {
		return nil, err
	}

	// Copy only the blobs referenced by finalManifest into outDir.
	for _, id := range manifestBlobIDs(finalManifest) {
		blobDir := stage.dir
		if !stage.written[id] {
			blobDir = src.Dir
		}
		data, err := readVerifiedBlob(blobDir, id)
		if err != nil {
			return nil, err
		}
		if err := writeFileAtomic(filepath.Join(absOut, id), data, 0o600); err != nil {
			return nil, err
		}
	}

	manifestBytes, err := json.MarshalIndent(finalManifest, "", "  ")
	if err != nil {
		return nil, err
	}
	manifestBytes = append(manifestBytes, '\n')
	manifestPath := filepath.Join(absOut, "action.json")
	if err := writeFileAtomic(manifestPath, manifestBytes, 0o644); err != nil {
		return nil, err
	}

	res := &ExportResult{
		OutDir:       absOut,
		ManifestPath: manifestPath,
		ReplayScript: filepath.Join(absOut, "replay.sh"),
		SummaryPath:  filepath.Join(absOut, "summary.txt"),
	}

	if compileReq != nil && len(compileReq.Files) > 0 {
		srcOutDir := filepath.Join(absOut, "src")
		if err := os.MkdirAll(srcOutDir, 0o755); err != nil {
			return nil, err
		}
		usedNames := make(map[string]int, len(compileReq.Files))
		for i, sf := range compileReq.Files {
			name := sanitizeExportFilename(sf.Name, i, usedNames)
			dst := filepath.Join(srcOutDir, name)
			if err := writeFileAtomic(dst, sf.Contents(), 0o644); err != nil {
				return nil, err
			}
			res.SourceFiles = append(res.SourceFiles, dst)
		}
		if len(compileReq.Files) == 1 {
			reproPath := filepath.Join(absOut, "repro.go")
			if err := writeFileAtomic(reproPath, compileReq.Files[0].Contents(), 0o644); err != nil {
				return nil, err
			}
			res.ReproFile = reproPath
		}
	}

	replayScript := buildReplayScript(finalManifest)
	if err := writeFileAtomic(res.ReplayScript, []byte(replayScript), 0o755); err != nil {
		return nil, err
	}

	bundleBytes, err := BundleBytes(absOut, manifestPath, finalManifest)
	if err != nil {
		return nil, err
	}
	res.BundleBytes = bundleBytes

	if summaryText != "" {
		if err := writeFileAtomic(res.SummaryPath, []byte(summaryText), 0o644); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func buildReplayScript(m Manifest) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("set -eu\n")
	b.WriteString("# Minimized LLGo compiler action reproducer\n")
	fmt.Fprintf(&b, "# Package: %s\n", strconv.Quote(m.Package))
	fmt.Fprintf(&b, "# Action:  %s\n", strconv.Quote(m.Action))
	b.WriteString("DIR=$(CDPATH= cd -- \"$(dirname -- \"$0\")\" && pwd)\n")
	b.WriteString("LLGO=${LLGO:-llgo}\n")
	fmt.Fprintf(&b, "exec \"$LLGO\" tool compile -replay \"$DIR/action.json\" -emit=%s -o \"$DIR/action.out\" \"$@\"\n", QuoteShellPath(m.Action))
	return b.String()
}

func sanitizeExportFilename(raw string, idx int, used map[string]int) string {
	base := filepath.Base(strings.ReplaceAll(raw, "\\", "/"))
	base = strings.TrimSpace(base)
	if base == "" || base == "." || base == ".." || base == "/" {
		base = fmt.Sprintf("file_%d.go", idx)
	}
	if !strings.HasSuffix(base, ".go") {
		base += ".go"
	}
	if used[base] == 0 {
		used[base] = 1
		return base
	}
	stem := strings.TrimSuffix(base, ".go")
	for n := used[base] + 1; ; n++ {
		cand := fmt.Sprintf("%s_%d.go", stem, n)
		if used[cand] == 0 {
			used[base] = n
			used[cand] = 1
			return cand
		}
	}
}

func linkOrCopyFile(src, dst string, mode os.FileMode) error {
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return writeFileAtomic(dst, data, mode)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".reduce-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// QuoteShellPath quotes path safely for POSIX shells.
func QuoteShellPath(path string) string {
	return "'" + strings.ReplaceAll(path, "'", "'\\''") + "'"
}

// SamePath reports whether a and b resolve to the same filesystem path.
func SamePath(a, b string) bool {
	ca, errA := canonicalPath(a)
	cb, errB := canonicalPath(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ca == cb
}

func canonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		return eval, nil
	}
	return abs, nil
}
