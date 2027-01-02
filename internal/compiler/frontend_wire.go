package compiler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"

	"github.com/xgo-dev/llgo/internal/goir"
)

// Compiler diagnostics are a valid response even when the source is invalid.
// A broken protocol or process, in contrast, never yields a partial result.
type frontendReply struct {
	Output  CompileOutput
	Package []byte
	Failure string
}

func (e *Exec) CompilePackage(ctx context.Context, req *CompileRequest) (*CompileResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.validate(); err != nil {
		return nil, err
	}
	wireReq := req
	var (
		reqKind string
		onMsg   func(*frame, io.Writer) error
	)
	if req.depLookup != nil || len(req.DepExports) != 0 {
		cp := *req
		cp.LazyDepPaths, cp.DepExports = req.wireExports()
		cp.depPaths, cp.depLookup, cp.depFileLookup = nil, nil, nil
		if req.depFileLookup != nil && len(req.depPaths) > 0 {
			var files map[string]ExportFileRef
			for _, p := range req.depPaths {
				if _, ok := req.DepExports[p]; ok {
					continue
				}
				if ref, ok := req.depFileLookup(p); ok && ref.Path != "" {
					if files == nil {
						files = make(map[string]ExportFileRef, len(req.depPaths))
					}
					files[p] = ref
				}
			}
			cp.DepExportFiles = files
		}
		wireReq = &cp
		reqKind = "export"
		onMsg = req.respondExport
	}
	var reply frontendReply
	if err := e.exchangeWith(ctx, "compile", wireReq, &reply, reqKind, onMsg); err != nil {
		return nil, err
	}
	out := &CompileResult{CompileOutput: reply.Output}
	if reply.Failure != "" {
		return out, errors.New(reply.Failure)
	}
	if req.SnapshotOnly {
		// The matching worker encoded the verified snapshot. The frame
		// checksum covers the exact bytes that the tool will publish.
		if len(reply.Package) == 0 {
			return nil, fmt.Errorf("compiler: missing snapshot for %q", req.PkgPath)
		}
		out.Snapshot = reply.Package
	} else if !req.ExportOnly {
		pkg, err := e.decodePackageReply(reply.Package)
		reply.Package = nil
		if err != nil {
			return nil, err
		}
		if pkg.PkgPath() != req.PkgPath || pkg.Summary() == nil {
			return nil, fmt.Errorf("compiler: invalid package result for %q", req.PkgPath)
		}
		out.Package = pkg
	}
	return out, nil
}

// wireExports advertises the same dependency set as the local importer.
// The driver usually supplies only sorted lazy paths. Explicit packagefiles
// and generated CGo imports can add or shadow entries in that set.
func (r *CompileRequest) wireExports() (paths []string, inline map[string][]byte) {
	// Keep small explicit sets in the initial frame. A separate request
	// and reply for each small dependency can cost more than the data.
	budget := streamCopyBufSize
	for _, data := range r.DepExports {
		budget -= len(data)
		if budget < 0 {
			break
		}
	}
	if budget >= 0 {
		return r.depPaths, r.DepExports
	}
	paths = slices.Grow(slices.Clip(r.depPaths), len(r.DepExports))
	for path, data := range r.DepExports {
		// An empty RPC response means "missing". Keep an explicitly empty
		// blob inline so both modes diagnose malformed input identically.
		if len(data) == 0 {
			if inline == nil {
				inline = make(map[string][]byte)
			}
			inline[path] = data
			continue
		}
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return slices.Compact(paths), inline
}

// Only the dependency L1 exports actually consulted by type checking cross the
// pipe. A child cannot ask for a package outside the caller's dependency graph.
func (r *CompileRequest) respondExport(msg *frame, enc io.Writer) error {
	var path string
	if err := msg.decode(&path); err != nil {
		return err
	}
	if r == nil || !r.HasDepExport(path) {
		return fmt.Errorf("compiler: unexpected export request for %q", path)
	}
	if data, ok := r.DepExports[path]; ok {
		return send(enc, "export.result", data)
	}
	if r.depLookup == nil {
		return fmt.Errorf("compiler: unexpected export request for %q", path)
	}
	data, ok := r.depLookup(path)
	if !ok {
		return send(enc, "export.result", []byte(nil))
	}
	return send(enc, "export.result", data)
}

func readExportFile(ref ExportFileRef) ([]byte, bool) {
	if ref.Path == "" || ref.Offset < 0 {
		return nil, false
	}
	f, err := os.Open(ref.Path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() < ref.Offset {
		return nil, false
	}
	n := info.Size() - ref.Offset
	if n == 0 {
		return []byte{}, true
	}
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, ref.Offset); err != nil && err != io.EOF {
		return nil, false
	}
	return buf, true
}

func serveCompile(ctx context.Context, msg *frame, dec io.Reader, enc io.Writer) error {
	var req CompileRequest
	if err := msg.decode(&req); err != nil {
		return err
	}
	msg.close()
	var (
		wireMu  sync.Mutex
		wireErr error
	)
	if len(req.LazyDepPaths) > 0 {
		paths := req.LazyDepPaths
		fileRefs := req.DepExportFiles
		req.LazyDepPaths = nil
		req.DepExportFiles = nil
		req.SetDepExportLookup(paths, func(path string) ([]byte, bool) {
			if ref, ok := fileRefs[path]; ok {
				if data, ok := readExportFile(ref); ok {
					return data, true
				}
			}
			if dec == nil {
				return nil, false
			}
			wireMu.Lock()
			defer wireMu.Unlock()
			if wireErr != nil {
				return nil, false
			}
			if err := send(enc, "export", path); err != nil {
				wireErr = err
				return nil, false
			}
			resp, err := receive(dec)
			if err != nil {
				wireErr = err
				return nil, false
			}
			defer resp.close()
			if resp.Kind != "export.result" {
				wireErr = errors.New("compiler: missing dependency export response")
				return nil, false
			}
			var raw []byte
			if err := resp.decode(&raw); err != nil {
				wireErr = err
				return nil, false
			}
			if len(raw) == 0 {
				return nil, false
			}
			return raw, true
		})
	}
	res, err := new(Local).CompilePackage(ctx, &req)
	req.Files = nil
	req.Embeds = nil
	req.DepExports = nil
	if wireErr != nil {
		return wireErr
	}
	var reply frontendReply
	if res != nil {
		reply.Output = res.CompileOutput
	}
	if err != nil {
		reply.Failure = err.Error()
	} else if req.SnapshotOnly {
		reply.Package = res.Snapshot
		res.Snapshot = nil
	} else if res.Package != nil {
		reply.Package, err = goir.EncodePackage(res.Package)
		res.Package = nil
		if err != nil {
			return err
		}
	}
	return send(enc, "compile.result", &reply)
}
