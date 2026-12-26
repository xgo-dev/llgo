package compiler

import (
	"context"
	"encoding/gob"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

// The binary codecs here are also used by the DAG's summary and plan caches.
type analysisInput struct {
	Summaries [][]byte
	Options   ipa.PlanOptions
}

func (e *Exec) AnalyzeProgram(ctx context.Context, req *AnalyzeRequest) (*AnalyzeResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.validate(); err != nil {
		return nil, err
	}
	in := analysisInput{Options: req.Options, Summaries: make([][]byte, len(req.Summaries))}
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
	return &AnalyzeResult{Facts: facts}, nil
}

func serveAnalysis(ctx context.Context, msg *frame, enc *gob.Encoder) error {
	var in analysisInput
	if err := msg.decode(&in); err != nil {
		return err
	}
	req := AnalyzeRequest{Options: in.Options, Summaries: make([]*goir.RawSummary, len(in.Summaries))}
	for i, data := range in.Summaries {
		s, err := goir.DecodeRawSummary(data)
		if err != nil {
			return err
		}
		req.Summaries[i] = s
	}
	res, err := new(Local).AnalyzeProgram(ctx, &req)
	if err != nil {
		return err
	}
	data, err := res.Facts.MarshalBinary()
	if err != nil {
		return err
	}
	return send(enc, "analyze.result", data)
}
