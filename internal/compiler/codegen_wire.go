package compiler

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
)

type lowerInput struct {
	Package, Facts []byte
	FactsPath      string
	FactsDigest    [sha256.Size]byte
	Options        LowerOptions
	Paths          []string
}

func (in *lowerInput) releasePayload() {
	in.Package = nil
	in.Facts = nil
	in.FactsPath = ""
}

type lowerReply struct {
	CGU           []byte
	MidStart      time.Time
	MidEnd, Lower time.Duration
}

type emitInput struct {
	Config      backend.ActionConfig
	CGU         []byte
	IR          string
	Options     backend.Options
	BackendID   string
	Fingerprint [32]byte
}

func (in *emitInput) releasePayload() {
	in.CGU = nil
	in.IR = ""
}

func lowerPayload(req *CodegenRequest) (*lowerInput, error) {
	pkg, err := goir.EncodePackage(req.Package)
	if err != nil {
		return nil, err
	}
	in := &lowerInput{Package: pkg, Options: req.Options}
	if req.Bodies != nil {
		in.Paths = req.Bodies.Paths
	}
	if path, digest, err := req.FactsFile(); err != nil {
		return nil, err
	} else if path != "" {
		in.FactsPath = path
		in.FactsDigest = digest
		return in, nil
	}
	facts, err := req.EncodedFacts()
	if err != nil {
		return nil, err
	}
	in.Facts = facts
	return in, nil
}

func (in *lowerInput) request(load func(string) (*goir.Package, error)) (*CodegenRequest, error) {
	pkg, err := goir.DecodePackage(in.Package)
	if err != nil {
		return nil, err
	}
	factsRaw := in.Facts
	if len(factsRaw) == 0 && in.FactsPath != "" {
		data, err := os.ReadFile(in.FactsPath)
		if err != nil {
			return nil, fmt.Errorf("compiler: read program facts: %w", err)
		}
		if sha256.Sum256(data) != in.FactsDigest {
			return nil, errors.New("compiler: program facts checksum mismatch")
		}
		factsRaw = data
	}
	facts, err := ipa.UnmarshalProgramFacts(factsRaw)
	if err != nil {
		return nil, err
	}
	in.Options.Target.Finalize()
	req := &CodegenRequest{Package: pkg, Facts: facts, Options: in.Options}
	if len(in.Paths) > 0 {
		req.Bodies = &BodySource{Paths: in.Paths, Load: load}
	}
	return req, nil
}

func (e *Exec) GenerateCode(ctx context.Context, req *CodegenRequest) (*CodegenResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.validate(); err != nil {
		return nil, err
	}
	if v := req.Emit; v != nil {
		in := &emitInput{Config: v.Config, Options: v.Options, IR: v.IR, BackendID: v.BackendID, Fingerprint: v.Fingerprint}
		if v.CGU != nil {
			data, err := lir.EncodeCGU(v.CGU)
			if err != nil {
				return nil, err
			}
			in.CGU = data
		}
		var out backend.CompileOutput
		if err := e.invoke(ctx, "emit", in, &out); err != nil {
			return nil, err
		}
		return &CodegenResult{Output: &out}, nil
	}
	in, err := lowerPayload(req)
	if err != nil {
		return nil, err
	}
	var reply lowerReply
	if err := e.exchange(ctx, "lower", in, &reply, req.Bodies); err != nil {
		return nil, err
	}
	cgu, err := e.decodeCGUReply(reply.CGU)
	reply.CGU = nil
	if err != nil {
		return nil, err
	}
	return &CodegenResult{CGU: cgu, MidStart: reply.MidStart, MidEnd: reply.MidEnd, Lower: reply.Lower}, nil
}

// Only the bodies actually consulted by optimization cross the pipe. A child
// cannot ask the parent to open arbitrary files or resolve a new package.
func (s *BodySource) respond(msg *frame, enc io.Writer) error {
	var path string
	if err := msg.decode(&path); err != nil {
		return err
	}
	if s == nil || !slices.Contains(s.Paths, path) {
		return fmt.Errorf("compiler: unexpected body request for %q", path)
	}
	p, err := s.Load(path)
	if err != nil {
		return fmt.Errorf("materialize body %s: %w", path, err)
	}
	raw, err := p.EncodedImport()
	if err != nil {
		return err
	}
	return send(enc, "body.result", raw)
}

func serveLower(ctx context.Context, msg *frame, dec io.Reader, enc io.Writer) error {
	var in lowerInput
	if err := msg.decode(&in); err != nil {
		return err
	}
	msg.close()
	req, err := in.request(func(path string) (*goir.Package, error) {
		if err := send(enc, "body", path); err != nil {
			return nil, err
		}
		resp, err := receive(dec)
		if err != nil {
			return nil, err
		}
		defer resp.close()
		if resp.Kind != "body.result" {
			return nil, errors.New("compiler: missing imported body response")
		}
		var raw []byte
		if err := resp.decode(&raw); err != nil {
			return nil, err
		}
		if len(raw) == 0 {
			// The import exists but has no materialized body. This is a
			// normal lookup miss, just as it is for the in-process optimizer.
			return nil, nil
		}
		return goir.DecodeImport(raw)
	})
	in.releasePayload()
	if err != nil {
		return err
	}
	r, err := new(Local).GenerateCode(ctx, req)
	req = nil
	if err != nil {
		return err
	}
	data, err := lir.EncodeCGU(r.CGU)
	r.CGU = nil
	if err != nil {
		return err
	}
	return send(enc, "lower.result", lowerReply{CGU: data, MidStart: r.MidStart, MidEnd: r.MidEnd, Lower: r.Lower})
}

func serveEmit(ctx context.Context, msg *frame, enc io.Writer, open BackendFactory) error {
	var in emitInput
	if err := msg.decode(&in); err != nil {
		return err
	}
	msg.close()
	in.Options.Target.Finalize()
	v := &EmitRequest{Options: in.Options, IR: in.IR, BackendID: in.BackendID, Fingerprint: in.Fingerprint}
	if in.CGU != nil {
		unit, err := lir.DecodeCGU(in.CGU)
		if err != nil {
			return err
		}
		v.CGU = unit
	}
	in.releasePayload()
	if open == nil {
		return errors.New("compiler: missing backend factory")
	}
	be, err := open(in.Config)
	if err != nil {
		return err
	}
	if be != nil {
		defer be.Close()
	}
	res, err := (&Local{Backend: be}).GenerateCode(ctx, &CodegenRequest{Emit: v})
	v = nil
	if err != nil {
		return err
	}
	return send(enc, "emit.result", res.Output)
}
