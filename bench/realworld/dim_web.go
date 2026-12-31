package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type webRunOutput struct {
	Requests    int     `json:"requests"`
	Workers     int     `json:"workers"`
	ElapsedNS   int64   `json:"elapsed_ns"`
	ReqPerSec   float64 `json:"req_per_sec"`
	NSPerOp     float64 `json:"ns_per_op"`
	P50NS       int64   `json:"p50_ns"`
	P95NS       int64   `json:"p95_ns"`
	P99NS       int64   `json:"p99_ns"`
	Checksum    uint64  `json:"checksum"`
	RenderedAvg float64 `json:"rendered_avg"`
}

func runDimWeb(ctx context.Context, cfg runConfig, layout RepoLayout, workDir string) (*WebResult, error) {
	srcDir := filepath.Join(workDir, "web_src")
	if err := PrepareGoModule(srcDir, "example.com/rwweb", map[string]string{
		"main.go": layout.WebServiceGo(),
	}); err != nil {
		return nil, err
	}

	goCache := filepath.Join(workDir, "web_gocache")
	llgoCache := filepath.Join(workDir, "web_llgocache")
	goBin := nativeExePath(filepath.Join(workDir, "web_go"))
	llgoBin := nativeExePath(filepath.Join(workDir, "web_llgo"))

	goEnv := BuildEnv(map[string]string{"GOCACHE": goCache})
	if _, err := RunCommand(ctx, srcDir, goEnv, cfg.goBin, "build", "-ldflags=-s -w", "-o", goBin, "."); err != nil {
		return nil, fmt.Errorf("build webservice (go): %w", err)
	}
	llgoEnv := BuildEnv(map[string]string{"GOCACHE": goCache, "LLGO_CACHE": llgoCache})
	if _, err := RunCommand(ctx, srcDir, llgoEnv, cfg.llgoBin, "build", "-O2", "-ldflags=-s -w", "-cache-dir="+llgoCache, "-o", llgoBin, "."); err != nil {
		return nil, fmt.Errorf("build webservice (llgo -O2): %w", err)
	}

	goBreakdown, err := InspectBinary(goBin)
	if err != nil {
		return nil, fmt.Errorf("inspect webservice (go): %w", err)
	}
	llgoBreakdown, err := InspectBinary(llgoBin)
	if err != nil {
		return nil, fmt.Errorf("inspect webservice (llgo): %w", err)
	}

	const (
		webRequests = 2000
		webWarmup   = 200
		webWorkers  = 8
	)
	runArgs := []string{
		"-requests=" + strconv.Itoa(webRequests),
		"-warmup=" + strconv.Itoa(webWarmup),
		"-workers=" + strconv.Itoa(webWorkers),
	}

	type acc struct {
		reqPerSec []float64
		nsPerOp   []float64
		p50       []float64
		p99       []float64
		maxRSS    []float64
		checksum  uint64
		hasChk    bool
	}
	var targets [2]acc
	bins := [2]string{goBin, llgoBin}
	names := [2]string{"go", "llgo"}

	order := ABBAOrder(2, cfg.rounds)
	for _, idx := range order {
		res, err := RunCommand(ctx, workDir, os.Environ(), bins[idx], runArgs...)
		if err != nil {
			return nil, fmt.Errorf("run webservice (%s): %w", names[idx], err)
		}
		var out webRunOutput
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &out); err != nil {
			return nil, fmt.Errorf("parse webservice (%s) output %q: %w", names[idx], res.Stdout, err)
		}
		t := &targets[idx]
		if t.hasChk && t.checksum != out.Checksum {
			return nil, fmt.Errorf("webservice (%s) checksum drift: got 0x%x want 0x%x", names[idx], out.Checksum, t.checksum)
		}
		t.checksum = out.Checksum
		t.hasChk = true
		t.reqPerSec = append(t.reqPerSec, out.ReqPerSec)
		t.nsPerOp = append(t.nsPerOp, out.NSPerOp)
		t.p50 = append(t.p50, float64(out.P50NS))
		t.p99 = append(t.p99, float64(out.P99NS))
		t.maxRSS = append(t.maxRSS, float64(res.MaxRSSBytes))
	}

	if targets[0].checksum != targets[1].checksum {
		return nil, fmt.Errorf("webservice checksum mismatch: go=0x%x llgo=0x%x", targets[0].checksum, targets[1].checksum)
	}

	return &WebResult{
		Requests: webRequests,
		Warmup:   webWarmup,
		Workers:  webWorkers,
		Go: WebTargetResult{
			Flags:       "go build -ldflags=\"-s -w\"",
			ReqPerSec:   Summarize(targets[0].reqPerSec),
			NSPerOp:     Summarize(targets[0].nsPerOp),
			P50NS:       Summarize(targets[0].p50),
			P99NS:       Summarize(targets[0].p99),
			MaxRSSBytes: Summarize(targets[0].maxRSS),
			Binary:      goBreakdown,
			Checksum:    targets[0].checksum,
		},
		LLGo: WebTargetResult{
			Flags:       "llgo build -O2 -ldflags=\"-s -w\"",
			ReqPerSec:   Summarize(targets[1].reqPerSec),
			NSPerOp:     Summarize(targets[1].nsPerOp),
			P50NS:       Summarize(targets[1].p50),
			P99NS:       Summarize(targets[1].p99),
			MaxRSSBytes: Summarize(targets[1].maxRSS),
			Binary:      llgoBreakdown,
			Checksum:    targets[1].checksum,
		},
	}, nil
}
