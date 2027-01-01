package compiler

import (
	"context"
	"io"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

// analysisInput is wire-private. Only the encoded summaries and the binary
// ProgramFacts response share their formats with the driver's disk caches.
type analysisInput struct {
	Summaries [][]byte
	Options   ipa.PlanOptions
}

func (in *analysisInput) releasePayload() {
	in.Summaries = nil
}

func (e *Exec) AnalyzeProgram(ctx context.Context, req *AnalyzeRequest) (*AnalyzeResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.validate(); err != nil {
		return nil, err
	}
	in := &analysisInput{Options: req.Options, Summaries: make([][]byte, len(req.Summaries))}
	for i, s := range req.Summaries {
		data, err := goir.EncodeRawSummary(s)
		if err != nil {
			return nil, err
		}
		in.Summaries[i] = data
	}
	var data []byte
	if err := e.invoke(ctx, "analyze", in, &data); err != nil {
		return nil, err
	}
	facts, err := ipa.UnmarshalProgramFacts(data)
	if err != nil {
		return nil, err
	}
	return &AnalyzeResult{Facts: facts, encoded: data}, nil
}

func serveAnalysis(ctx context.Context, msg *frame, enc io.Writer) error {
	var in analysisInput
	if err := msg.decode(&in); err != nil {
		return err
	}
	msg.close()
	req := AnalyzeRequest{Options: in.Options, Summaries: make([]*goir.RawSummary, len(in.Summaries))}
	for i, data := range in.Summaries {
		s, err := goir.DecodeRawSummary(data)
		if err != nil {
			return err
		}
		req.Summaries[i] = s
	}
	in.releasePayload()
	res, err := new(Local).AnalyzeProgram(ctx, &req)
	req.Summaries = nil
	if err != nil {
		return err
	}
	data, err := res.Facts.MarshalBinary()
	res = nil
	if err != nil {
		return err
	}
	return send(enc, "analyze.result", data)
}
