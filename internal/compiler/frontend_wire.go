package compiler

import (
	"context"
	"errors"
	"fmt"
	"io"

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
	var reply frontendReply
	if err := e.invoke(ctx, "compile", req.WithResolvedExports(), &reply); err != nil {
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
		pkg, err := goir.DecodePackage(reply.Package)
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

func serveCompile(ctx context.Context, msg *frame, enc io.Writer) error {
	var req CompileRequest
	if err := msg.decode(&req); err != nil {
		return err
	}
	res, err := new(Local).CompilePackage(ctx, &req)
	var reply frontendReply
	if res != nil {
		reply.Output = res.CompileOutput
	}
	if err != nil {
		reply.Failure = err.Error()
	} else if req.SnapshotOnly {
		reply.Package = res.Snapshot
	} else if res.Package != nil {
		reply.Package, err = goir.EncodePackage(res.Package)
		if err != nil {
			return err
		}
	}
	return send(enc, "compile.result", reply)
}
