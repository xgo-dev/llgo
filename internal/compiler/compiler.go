// Package compiler executes individual LLGo compiler actions. The caller owns
// dependency discovery, scheduling, cache policy and publication.
package compiler

import (
	"context"
	"errors"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

// Compiler is shared by direct calls and per-action child processes. Methods
// may run concurrently. Inputs are immutable for the duration of a call.
type Compiler interface {
	CompilePackage(context.Context, *CompileRequest) (*CompileResult, error)
	AnalyzeProgram(context.Context, *AnalyzeRequest) (*AnalyzeResult, error)
	Close() error
}

// Local runs the production passes directly on frozen inputs.
type Local struct{}

func (*Local) Close() error { return nil }

type AnalyzeRequest struct {
	Summaries []*goir.RawSummary
	Options   ipa.PlanOptions
}

type AnalyzeResult struct {
	Facts   *ipa.ProgramFacts
	encoded []byte
}

// EncodedFacts returns the immutable plan for publication, reusing the bytes
// already validated by the subprocess adapter when available.
func (r *AnalyzeResult) EncodedFacts() ([]byte, error) {
	if r.encoded != nil {
		return r.encoded, nil
	}
	return r.Facts.MarshalBinary()
}

func (r *AnalyzeRequest) validate() error {
	if r == nil || len(r.Summaries) == 0 {
		return errors.New("compiler: no package summaries")
	}
	for _, s := range r.Summaries {
		if s == nil {
			return errors.New("compiler: nil package summary")
		}
	}
	return nil
}

func (*Local) AnalyzeProgram(ctx context.Context, req *AnalyzeRequest) (*AnalyzeResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.validate(); err != nil {
		return nil, err
	}
	facts, err := ipa.AnalyzeChecked(req.Summaries, req.Options)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &AnalyzeResult{Facts: facts}, nil
}

var (
	_ Compiler = (*Local)(nil)
	_ Compiler = (*Exec)(nil)
)
