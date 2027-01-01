package dag

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

// ActionTrace is opt-in. WorkDir must be a new private directory. The capture
// can contain source code, embedded files and debug paths. It is independent
// of the build cache and never changes which actions run.
type ActionTrace struct {
	WorkDir string
	Log     io.Writer
}

type recordingCompiler struct {
	compiler.Compiler
	trace   ActionTrace
	backend backend.Backend
	mu      sync.Mutex
	seq     int
}

const recordingVersion = 4

// Match the compiler identity used by the driver's caches. A schema revision
// alone cannot detect different lowering behavior from another executable.
func recordingCompilerID() string {
	h := sha256.New()
	writeCompilerRevision(h)
	return hex.EncodeToString(h.Sum(nil))
}

// Files are addressed by their digest relative to the manifest. No source
// paths or cache paths need to be reopened when replaying an action.
type manifest struct {
	Version  int
	Compiler string
	Action   string
	Package  string
	Request  string
	GoIR     string            `json:",omitempty"`
	Facts    string            `json:",omitempty"`
	Bodies   map[string]string `json:",omitempty"`
}

type recordedAnalysis struct {
	Options   ipa.PlanOptions
	Summaries [][]byte
}

type recordedCodegen struct {
	Options     compiler.LowerOptions
	Paths       []string
	BackendID   string
	Fingerprint [32]byte
	Config      backend.IRReplayConfig
	LLVM        backend.Options
}

func (r *recordingCompiler) save(data []byte) (string, error) {
	return r.saveWithID(data, sha256.Sum256(data))
}

func (r *recordingCompiler) saveWithID(data []byte, digest [sha256.Size]byte) (string, error) {
	id := hex.EncodeToString(digest[:])
	path := filepath.Join(r.trace.WorkDir, id)
	// PublishFile renames a complete temporary file. Concurrent writers for
	// identical content are interchangeable.
	if _, err := os.Stat(path); err == nil {
		return id, nil
	}
	return id, PublishFile(path, data, 0600)
}

func (r *recordingCompiler) record(m manifest, req any) error {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(req); err != nil {
		return err
	}
	id, err := r.save(buf.Bytes())
	if err != nil {
		return err
	}
	m.Request = id
	m.Version = recordingVersion
	m.Compiler = recordingCompilerID()
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	path := filepath.Join(r.trace.WorkDir, fmt.Sprintf("%04d-%s.json", r.seq, m.Action))
	if err := PublishFile(path, append(data, '\n'), 0600); err != nil {
		return err
	}
	if r.trace.Log != nil {
		fmt.Fprintf(r.trace.Log, "llgo tool compile -replay %s -emit=%s -o %s # %s\n", quoteReplayPath(path), m.Action, quoteReplayPath(path+".out"), m.Package)
	}
	return nil
}

// Quote a literal path for a POSIX shell, including quotes and substitutions
// in the user's temporary directory.
func quoteReplayPath(path string) string {
	return "'" + strings.ReplaceAll(path, "'", "'\\''") + "'"
}

func (r *recordingCompiler) log(action, path string) {
	if r.trace.Log == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	fmt.Fprintf(r.trace.Log, "llgo: %s %s\n", action, path)
}

func (r *recordingCompiler) CompilePackage(ctx context.Context, req *compiler.CompileRequest) (*compiler.CompileResult, error) {
	if r.trace.WorkDir == "" {
		r.log("compile", req.PkgPath)
		return r.Compiler.CompilePackage(ctx, req)
	}
	var (
		mu   sync.Mutex
		used = make(map[string][]byte, len(req.DepExports))
	)
	maps.Copy(used, req.DepExports)
	work := req.WithDepExportObserver(func(path string, data []byte) {
		mu.Lock()
		used[path] = data
		mu.Unlock()
	})
	res, runErr := r.Compiler.CompilePackage(ctx, work)
	snap := *req
	snap.DepExports = used
	snap.LazyDepPaths = nil
	if err := r.record(manifest{Action: "package", Package: req.PkgPath}, &snap); err != nil {
		return nil, errors.Join(runErr, err)
	}
	return res, runErr
}

func (r *recordingCompiler) AnalyzeProgram(ctx context.Context, req *compiler.AnalyzeRequest) (*compiler.AnalyzeResult, error) {
	if r.trace.WorkDir != "" {
		in := recordedAnalysis{Options: req.Options}
		for _, s := range req.Summaries {
			data, err := goir.EncodeRawSummary(s)
			if err != nil {
				return nil, err
			}
			in.Summaries = append(in.Summaries, data)
		}
		if err := r.record(manifest{Action: "plan", Package: req.Options.EntryID}, in); err != nil {
			return nil, err
		}
	} else {
		r.log("analyze", req.Options.EntryID)
	}
	return r.Compiler.AnalyzeProgram(ctx, req)
}

func (r *recordingCompiler) GenerateCode(ctx context.Context, req *compiler.CodegenRequest) (*compiler.CodegenResult, error) {
	// Reproduce unsplit package IR. The driver still chooses which shards
	// require emission and publishes their objects in the normal way.
	if req.Emit != nil {
		id := "assembly"
		if req.Emit.CGU != nil {
			id = req.Emit.CGU.ID
		}
		r.log("emit", id)
		return r.Compiler.GenerateCode(ctx, req)
	}
	if r.trace.WorkDir == "" {
		r.log("codegen", req.Package.PkgPath())
		return r.Compiler.GenerateCode(ctx, req)
	}
	rec := manifest{Package: req.Package.PkgPath(), Action: "llvm", Bodies: make(map[string]string)}
	pkg, err := goir.EncodePackage(req.Package)
	if err != nil {
		return nil, err
	}
	rec.GoIR, err = r.save(pkg)
	if err != nil {
		return nil, err
	}
	facts, digest, err := req.FactsSnapshot()
	if err != nil {
		return nil, err
	}
	rec.Facts, err = r.saveWithID(facts, digest)
	if err != nil {
		return nil, err
	}
	in := recordedCodegen{Options: req.Options, BackendID: r.backend.ID(), Fingerprint: r.backend.Fingerprint(), LLVM: req.BackendOptions}
	if b, ok := r.backend.(backend.IRReplayConfigurer); ok {
		in.Config = b.IRReplayConfig()
	}
	// LLVM profiles are consumed by external object/bitcode compilation.
	// The IR action must not retain the original .profdata path.
	in.LLVM.LLVMPGO = ""
	work := *req
	if src := req.Bodies; src != nil {
		in.Paths = src.Paths
		work.Bodies = &compiler.BodySource{Paths: src.Paths, Load: func(path string) (*goir.Package, error) {
			p, err := src.Load(path)
			if err != nil {
				return nil, err
			}
			data, err := p.EncodedImport()
			if err != nil {
				return nil, err
			}
			id, err := r.save(data)
			if err != nil {
				return nil, err
			}
			rec.Bodies[path] = id
			return p, nil
		}}
	}
	res, runErr := r.Compiler.GenerateCode(ctx, &work)
	// Preserve the inputs after a failed child too. Only successful actions
	// with a complete recording can proceed to cache publication.
	if err := r.record(rec, in); err != nil {
		return nil, errors.Join(runErr, err)
	}
	return res, runErr
}

func readArtifact(root *os.Root, id string) ([]byte, error) {
	digest, err := hex.DecodeString(id)
	if err != nil || len(digest) != sha256.Size {
		return nil, fmt.Errorf("replay: invalid artifact ID %q", id)
	}
	data, err := root.ReadFile(id)
	if err != nil {
		return nil, fmt.Errorf("replay: read artifact %s: %w", id, err)
	}
	sum := sha256.Sum256(data)
	if !bytes.Equal(sum[:], digest) {
		return nil, fmt.Errorf("replay: checksum mismatch for %s", id)
	}
	return data, nil
}

// Replay runs a trusted capture without source loading, graph discovery,
// shared cache lookup or linking. A nil compiler selects local execution.
// Only local LLVM emission needs the backend factory.
func Replay(ctx context.Context, cc compiler.Compiler, newBackend compiler.BackendFactory, path, emit, output string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return fmt.Errorf("replay: manifest: %w", err)
	}
	if m.Version != recordingVersion || m.Compiler != recordingCompilerID() {
		return errors.New("replay: incompatible compiler or capture version")
	}
	if emit != "" && emit != m.Action {
		return fmt.Errorf("replay: expected -emit=%s for this action", m.Action)
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer root.Close()
	raw, err := readArtifact(root, m.Request)
	if err != nil {
		return err
	}
	if cc == nil {
		cc = &compiler.Local{}
	}
	dec := gob.NewDecoder(bytes.NewReader(raw))
	var result []byte
	switch m.Action {
	case "package":
		var req compiler.CompileRequest
		if err := dec.Decode(&req); err != nil {
			return err
		}
		if req.PkgPath != m.Package || req.ExportOnly || req.SnapshotOnly {
			return errors.New("replay: expected a full compile of the recorded package")
		}
		req.SnapshotOnly = true
		out, err := cc.CompilePackage(ctx, &req)
		if err != nil {
			return err
		}
		if out == nil || len(out.Snapshot) == 0 {
			return errors.New("replay: missing package snapshot")
		}
		result = out.Snapshot
	case "plan":
		var in recordedAnalysis
		if err := dec.Decode(&in); err != nil {
			return err
		}
		if in.Options.EntryID != m.Package {
			return errors.New("replay: analysis entry mismatch")
		}
		req := compiler.AnalyzeRequest{Options: in.Options}
		for _, raw := range in.Summaries {
			s, err := goir.DecodeRawSummary(raw)
			if err != nil {
				return err
			}
			req.Summaries = append(req.Summaries, s)
		}
		out, err := cc.AnalyzeProgram(ctx, &req)
		if err != nil {
			return err
		}
		if out == nil || out.Facts == nil {
			return errors.New("replay: missing program facts")
		}
		result, err = out.EncodedFacts()
		if err != nil {
			return err
		}
	case "llvm":
		var in recordedCodegen
		if err := dec.Decode(&in); err != nil {
			return err
		}
		result, err = m.replayCodegen(ctx, root, cc, newBackend, in)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("replay: unsupported action %q", m.Action)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(output), 0755); err != nil {
		return err
	}
	return PublishFile(output, result, 0644)
}

func (m *manifest) replayCodegen(ctx context.Context, root *os.Root, cc compiler.Compiler, newBackend compiler.BackendFactory, in recordedCodegen) ([]byte, error) {
	raw, err := readArtifact(root, m.GoIR)
	if err != nil {
		return nil, err
	}
	pkg, err := goir.DecodePackage(raw)
	if err != nil {
		return nil, err
	}
	if pkg.PkgPath() != m.Package {
		return nil, errors.New("replay: package mismatch")
	}
	raw, err = readArtifact(root, m.Facts)
	if err != nil {
		return nil, err
	}
	facts, err := ipa.UnmarshalProgramFacts(raw)
	if err != nil {
		return nil, err
	}
	if in.Options.Target == nil || in.LLVM.Target == nil {
		return nil, errors.New("replay: missing target")
	}
	in.Options.Target.Finalize()
	in.LLVM.Target.Finalize()
	req := compiler.CodegenRequest{Options: in.Options, Package: pkg, Facts: facts}
	if len(in.Paths) > 0 {
		req.Bodies = &compiler.BodySource{Paths: in.Paths, Load: func(path string) (*goir.Package, error) {
			raw, err := readArtifact(root, m.Bodies[path])
			if err != nil {
				return nil, err
			}
			if len(raw) == 0 {
				return nil, nil
			}
			p, err := goir.DecodeImport(raw)
			if err != nil {
				return nil, err
			}
			if p.PkgPath() != path {
				return nil, fmt.Errorf("replay: imported package mismatch for %q", path)
			}
			return p, nil
		}}
	}
	lowered, err := cc.GenerateCode(ctx, &req)
	if err != nil {
		return nil, err
	}
	// Replay never requests an external object or reads a profile from disk.
	in.LLVM.EmitIR, in.LLVM.EmitObject, in.LLVM.EmitBitcode = true, false, false
	in.LLVM.LLVMPGO = ""
	cfg := backend.ActionConfig{Replay: &in.Config}
	if local, ok := cc.(*compiler.Local); ok && local.Backend == nil {
		if newBackend == nil {
			return nil, errors.New("replay: missing backend factory")
		}
		be, err := newBackend(cfg)
		if err != nil {
			return nil, err
		}
		if be != nil {
			defer be.Close()
		}
		cc = &compiler.Local{Backend: be}
	}
	out, err := cc.GenerateCode(ctx, &compiler.CodegenRequest{Emit: &compiler.EmitRequest{
		Config: cfg, CGU: lowered.CGU, Options: in.LLVM, BackendID: in.BackendID, Fingerprint: in.Fingerprint,
	}})
	if err != nil {
		return nil, err
	}
	return []byte(out.Output.IR), nil
}
