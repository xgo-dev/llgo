// Package reduce implements automatic delta-debugging minimization of captured
// LLGo compiler action bundles (created by `llgo build -work` / `-x -work`).
package reduce

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xgo-dev/llgo/internal/compiler"
)

const maxFixpointRounds = 5

// Options configures a single reduction run.
type Options struct {
	ActionPath string    // Path to a captured manifest .json or -work directory
	OutDir     string    // Destination directory for minimized bundle (must differ from input dir)
	Predicate  Predicate // Failure predicate (used when Oracle is nil)
	Oracle     Oracle    // Optional custom Oracle injection for in-process tests
	MaxSteps   int       // Safety bound on oracle evaluations (<= 0 means unlimited)
	Log        io.Writer // Optional verbose progress writer
}

// Result contains the before/after statistics and output paths of a reduction.
type Result struct {
	Action        string
	Package       string
	InputManifest string
	OutDir        string
	ManifestPath  string
	ReplayScript  string
	SummaryPath   string
	ReproFile     string
	SourceFiles   []string
	ReplayCommand string

	BeforeSource SourceMetrics
	AfterSource  SourceMetrics
	BeforeGoIR   GoIRMetrics
	AfterGoIR    GoIRMetrics
	BeforeBytes  int64
	AfterBytes   int64

	Steps         int
	CacheHits     int
	Accepted      int
	BudgetReached bool
	Elapsed       time.Duration
}

// Run validates the baseline action bundle, executes coarse-to-fine delta
// debugging passes, and exports a minimized, self-contained reproducer bundle.
func Run(ctx context.Context, opts Options) (*Result, error) {
	start := time.Now()
	if strings.TrimSpace(opts.ActionPath) == "" {
		return nil, errors.New("reduce: -action path is required")
	}

	oracle := opts.Oracle
	if oracle == nil {
		var err error
		oracle, err = NewExecOracle(opts.Predicate)
		if err != nil {
			return nil, err
		}
	}

	bundle, stage, baselineRes, err := resolveAndVerifyBaseline(ctx, opts.ActionPath, oracle, opts.Log)
	if err != nil {
		return nil, err
	}
	defer stage.Close()
	_ = baselineRes

	outDir := strings.TrimSpace(opts.OutDir)
	if outDir == "" {
		outDir, err = os.MkdirTemp("", "llgo-reduced-*")
		if err != nil {
			return nil, fmt.Errorf("reduce: create output dir: %w", err)
		}
	} else {
		absOut, aerr := filepath.Abs(outDir)
		if aerr != nil {
			return nil, aerr
		}
		if SamePath(absOut, bundle.Dir) {
			return nil, fmt.Errorf("reduce: -out directory %s must not be the same as input bundle directory %s", absOut, bundle.Dir)
		}
		outDir = absOut
	}

	beforeBytes, err := BundleBytes(bundle.Dir, bundle.ManifestPath, bundle.Manifest)
	if err != nil {
		return nil, err
	}

	tracker := newEvalTracker(ctx, oracle, bundle.Manifest.Action, opts.MaxSteps, opts.Log)

	res := &Result{
		Action:        bundle.Manifest.Action,
		Package:       bundle.Manifest.Package,
		InputManifest: bundle.ManifestPath,
		BeforeBytes:   beforeBytes,
	}

	var finalManifest Manifest
	var finalCompileReq *compiler.CompileRequest

	switch bundle.Manifest.Action {
	case "package":
		req, err := DecodeCompileRequest(bundle)
		if err != nil {
			return nil, err
		}
		res.BeforeSource = ComputeSourceMetrics(req)
		r := &compileReducer{
			baseManifest: bundle.Manifest,
			stage:        stage,
			tracker:      tracker,
			cur:          req,
			curReqID:     bundle.Manifest.Request,
		}
		runErr := runCompilePasses(r)
		if runErr != nil && !errors.Is(runErr, errBudgetReached) {
			return nil, runErr
		}
		finalManifest = bundle.Manifest
		finalManifest.Request = r.curReqID
		finalCompileReq = r.cur
		res.AfterSource = ComputeSourceMetrics(r.cur)

	case "llvm":
		pkg, rawGoIR, err := DecodeGoIR(bundle)
		if err != nil {
			return nil, err
		}
		res.BeforeGoIR = ComputeGoIRMetrics(pkg, rawGoIR, bundle.Manifest.Bodies)
		r := &goirReducer{
			stage:        stage,
			tracker:      tracker,
			curManifest:  bundle.Manifest,
			curPkg:       pkg,
			curGoIRBytes: rawGoIR,
		}
		runErr := r.reduceGoIR()
		if runErr != nil && !errors.Is(runErr, errBudgetReached) {
			return nil, runErr
		}
		finalManifest = r.curManifest
		res.AfterGoIR = ComputeGoIRMetrics(r.curPkg, r.curGoIRBytes, r.curManifest.Bodies)

	default:
		return nil, fmt.Errorf("reduce: unsupported action kind %q (supported: package, llvm)", bundle.Manifest.Action)
	}

	res.Steps = tracker.evals
	res.CacheHits = tracker.cacheHits
	res.Accepted = tracker.accepted
	res.BudgetReached = tracker.budgetReached
	res.Elapsed = time.Since(start)

	exp, err := exportMinimizedBundle(bundle, stage, outDir, finalManifest, finalCompileReq, "")
	if err != nil {
		return nil, err
	}
	res.OutDir = exp.OutDir
	res.ManifestPath = exp.ManifestPath
	res.ReplayScript = exp.ReplayScript
	res.SummaryPath = exp.SummaryPath
	res.ReproFile = exp.ReproFile
	res.SourceFiles = exp.SourceFiles
	res.AfterBytes = exp.BundleBytes
	res.ReplayCommand = fmt.Sprintf(
		"llgo tool compile -replay %s -emit=%s -o %s",
		QuoteShellPath(res.ManifestPath),
		res.Action,
		QuoteShellPath(filepath.Join(res.OutDir, "action.out")),
	)

	summary := res.FormatReport()
	if err := writeFileAtomic(res.SummaryPath, []byte(summary), 0o644); err != nil {
		return nil, err
	}
	return res, nil
}

func runCompilePasses(r *compileReducer) error {
	for round := range maxFixpointRounds {
		progress := false
		c, err := r.reduceFiles()
		if c {
			progress = true
		}
		if err != nil {
			return err
		}

		declsChanged, err := r.reduceAllFilesDecls()
		if declsChanged {
			progress = true
		}
		if err != nil {
			return err
		}

		// Drop newly unreferenced files immediately before spending steps on
		// fine-grained body hollowing or statement ddmin inside them.
		if declsChanged && len(r.cur.Files) > 1 {
			c, err = r.reduceFiles()
			if c {
				progress = true
			}
			if err != nil {
				return err
			}
		}

		c, err = r.reduceAllFilesBodies()
		if c {
			progress = true
		}
		if err != nil {
			return err
		}

		if !progress {
			break
		}
		r.tracker.logf("reduce: completed source fixpoint round %d\n", round+1)
	}
	_, err := r.reduceDepExports()
	return err
}

func resolveAndVerifyBaseline(ctx context.Context, actionPath string, oracle Oracle, log io.Writer) (*Bundle, *stageDir, OracleResult, error) {
	fi, err := os.Stat(actionPath)
	if err != nil {
		return nil, nil, OracleResult{}, fmt.Errorf("reduce: stat %s: %w", actionPath, err)
	}
	if !fi.IsDir() {
		b, err := LoadManifest(actionPath)
		if err != nil {
			return nil, nil, OracleResult{}, err
		}
		stage, res, err := checkBaselineInStage(ctx, b, oracle)
		if err != nil {
			return nil, nil, OracleResult{}, err
		}
		if !res.Interesting {
			stage.Close()
			return nil, nil, res, formatBaselineError(b, res)
		}
		if log != nil {
			fmt.Fprintf(log, "reduce: baseline verified (%s, action=%s, package=%s)\n", filepath.Base(b.ManifestPath), b.Manifest.Action, b.Manifest.Package)
		}
		return b, stage, res, nil
	}

	bundles, err := DiscoverActions(actionPath)
	if err != nil {
		return nil, nil, OracleResult{}, err
	}
	// Check newest actions first (a failing build's latest recorded action is
	// typically the failing step).
	var tried []string
	var lastRes OracleResult
	for i := len(bundles) - 1; i >= 0; i-- {
		b := bundles[i]
		if b.Manifest.Action != "package" && b.Manifest.Action != "llvm" {
			continue
		}
		tried = append(tried, fmt.Sprintf("%s (%s %s)", filepath.Base(b.ManifestPath), b.Manifest.Action, b.Manifest.Package))
		stage, res, cerr := checkBaselineInStage(ctx, b, oracle)
		if cerr != nil {
			return nil, nil, OracleResult{}, cerr
		}
		if res.Interesting {
			if log != nil {
				fmt.Fprintf(log, "reduce: selected failing action %s (%s %s)\n", filepath.Base(b.ManifestPath), b.Manifest.Action, b.Manifest.Package)
			}
			return b, stage, res, nil
		}
		stage.Close()
		lastRes = res
	}
	if len(tried) == 0 {
		return nil, nil, OracleResult{}, fmt.Errorf("reduce: no reducible (package or llvm) action manifests in %s", actionPath)
	}
	return nil, nil, lastRes, fmt.Errorf(
		"reduce: baseline predicate did not match any action in %s (checked %d actions: %s; last exit=%d)\n%s",
		actionPath, len(tried), strings.Join(tried, ", "), lastRes.ExitCode,
		truncateOutput(lastRes.Output, 512),
	)
}

// checkBaselineInStage stages b into an isolated temporary directory before
// invoking oracle.Check so the user's input directory is never written to,
// even when it is read-only or a custom -cmd writes alongside $1.
func checkBaselineInStage(ctx context.Context, b *Bundle, oracle Oracle) (*stageDir, OracleResult, error) {
	stage, err := newStageDir(b)
	if err != nil {
		return nil, OracleResult{}, err
	}
	stagedManifest, err := stage.stageManifest(b.Manifest)
	if err != nil {
		stage.Close()
		return nil, OracleResult{}, err
	}
	res, err := oracle.Check(ctx, stagedManifest, b.Manifest.Action)
	if err != nil {
		stage.Close()
		return nil, OracleResult{}, err
	}
	return stage, res, nil
}

func formatBaselineError(b *Bundle, res OracleResult) error {
	var msg strings.Builder
	fmt.Fprintf(&msg, "reduce: baseline action %s (%s %s) did not reproduce predicate",
		filepath.Base(b.ManifestPath), b.Manifest.Action, b.Manifest.Package)
	if res.TimedOut {
		msg.WriteString(" (timed out)")
	} else {
		fmt.Fprintf(&msg, " (exit=%d)", res.ExitCode)
	}
	if snippet := truncateOutput(res.Output, 1024); snippet != "" {
		fmt.Fprintf(&msg, "\noutput:\n%s", snippet)
	}
	return errors.New(msg.String())
}

// FormatReport renders a concise human-readable before/after summary report.
func (r *Result) FormatReport() string {
	var b strings.Builder
	fmt.Fprintf(&b, "llgo tool reduce: package %s (action: %s)\n", r.Package, r.Action)
	switch r.Action {
	case "package":
		fmt.Fprintf(&b, "  files:       %d -> %d\n", r.BeforeSource.Files, r.AfterSource.Files)
		fmt.Fprintf(&b, "  decls:       %d -> %d\n", r.BeforeSource.Decls, r.AfterSource.Decls)
		fmt.Fprintf(&b, "  lines:       %d -> %d\n", r.BeforeSource.Lines, r.AfterSource.Lines)
		fmt.Fprintf(&b, "  source:      %d B -> %d B\n", r.BeforeSource.Bytes, r.AfterSource.Bytes)
		fmt.Fprintf(&b, "  dep_exports: %d -> %d\n", r.BeforeSource.DepExports, r.AfterSource.DepExports)
	case "llvm":
		fmt.Fprintf(&b, "  funcs_def:   %d -> %d (total: %d -> %d)\n",
			r.BeforeGoIR.DefinedFuncs, r.AfterGoIR.DefinedFuncs,
			r.BeforeGoIR.TotalFuncs, r.AfterGoIR.TotalFuncs)
		fmt.Fprintf(&b, "  globals:     %d -> %d\n", r.BeforeGoIR.Globals, r.AfterGoIR.Globals)
		fmt.Fprintf(&b, "  bodies:      %d -> %d\n", r.BeforeGoIR.Bodies, r.AfterGoIR.Bodies)
		fmt.Fprintf(&b, "  goir:        %d B -> %d B\n", r.BeforeGoIR.GoIRBytes, r.AfterGoIR.GoIRBytes)
	}
	fmt.Fprintf(&b, "  bundle:      %d B -> %d B\n", r.BeforeBytes, r.AfterBytes)
	fmt.Fprintf(&b, "  steps:       %d (cached: %d, accepted: %d)\n", r.Steps, r.CacheHits, r.Accepted)
	fmt.Fprintf(&b, "  elapsed:     %s\n", r.Elapsed.Round(time.Millisecond))
	fmt.Fprintf(&b, "  output:      %s\n", r.OutDir)
	if r.ReproFile != "" {
		fmt.Fprintf(&b, "  repro:       %s\n", r.ReproFile)
	} else if len(r.SourceFiles) > 0 {
		fmt.Fprintf(&b, "  sources:     %s (%d files)\n", filepath.Join(r.OutDir, "src"), len(r.SourceFiles))
	}
	fmt.Fprintf(&b, "  replay_sh:   %s\n", r.ReplayScript)
	fmt.Fprintf(&b, "  replay:      %s\n", r.ReplayCommand)
	if r.BudgetReached {
		b.WriteString("  note:        stopped early at -max-steps limit (best reduced reproducer saved)\n")
	}
	return b.String()
}
