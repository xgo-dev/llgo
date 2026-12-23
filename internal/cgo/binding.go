package cgo

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/format"
	goparser "go/parser"
	"go/token"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// BindingMode selects how external `pkg/tool/<os>_<arch>/cgo` is invoked when
// running the optional cmd/cgo fallback or Go 1.28+ `-binding` frontend.
type BindingMode uint8

const (
	// BindingModeAuto uses `cgo -binding` on Go 1.28+ and falls back to classic
	// mode if the tool rejects `-binding`.
	BindingModeAuto BindingMode = iota
	// BindingModeBinding explicitly requests Go 1.28+ `cgo -binding` mode.
	BindingModeBinding
	// BindingModeClassic invokes classic `cgo` (`_cgo_gotypes.go` + `*.cgo2.c`).
	BindingModeClassic
)

// BindingRunOptions configures an external `pkg/tool/<os>_<arch>/cgo` invocation.
type BindingRunOptions struct {
	GoToolchain *toolchain.GoToolchain
	Target      *target.Spec
	PkgPath     string
	ObjDir      string
	SrcDir      string
	GoFiles     []string
	Flags       *ResolvedFlags
	Mode        BindingMode
	Runner      CommandRunner
}

// BindingRunResult describes the outcome of invoking `pkg/tool/<os>_<arch>/cgo`.
type BindingRunResult struct {
	UsedBindingFlag bool
	FallbackClassic bool
	Args            []string
	Stdout          []byte
	Stderr          []byte
}

// RunCgoBinding invokes matched GOROOT `pkg/tool/<os>_<arch>/cgo` directly
// (never spawning the `go` driver binary), supporting Go 1.28 `-binding` mode
// with graceful fallback to classic mode when `-binding` is unsupported.
func RunCgoBinding(ctx context.Context, opts BindingRunOptions) (*BindingRunResult, error) {
	if opts.GoToolchain == nil || !opts.GoToolchain.HasCgoTool() {
		return nil, fmt.Errorf("cgo: GoToolchain.CgoTool is not available")
	}
	if len(opts.GoFiles) == 0 {
		return nil, fmt.Errorf("cgo: no input Go files specified for cmd/cgo")
	}
	runner := opts.Runner
	if runner == nil {
		runner = ExecCommandRunner{}
	}

	tryBinding := opts.Mode == BindingModeBinding || (opts.Mode == BindingModeAuto && opts.GoToolchain.Minor >= 28)
	env := buildCgoEnv(opts.Target, opts.Flags)
	args := buildCgoArgs(opts, tryBinding)
	stdout, stderr, err := runner.Run(ctx, opts.SrcDir, env, opts.GoToolchain.CgoTool, args...)
	if err == nil {
		return &BindingRunResult{UsedBindingFlag: tryBinding, Args: args, Stdout: stdout, Stderr: stderr}, nil
	}

	if tryBinding && opts.Mode == BindingModeAuto && isUnknownBindingFlag(stderr, err) {
		classicArgs := buildCgoArgs(opts, false)
		cOut, cErr, err2 := runner.Run(ctx, opts.SrcDir, env, opts.GoToolchain.CgoTool, classicArgs...)
		res := &BindingRunResult{FallbackClassic: true, Args: classicArgs, Stdout: cOut, Stderr: cErr}
		if err2 != nil {
			return res, fmt.Errorf("cgo classic fallback failed: %w: %s", err2, strings.TrimSpace(string(cErr)))
		}
		return res, nil
	}
	return &BindingRunResult{UsedBindingFlag: tryBinding, Args: args, Stdout: stdout, Stderr: stderr},
		fmt.Errorf("cgo failed: %w: %s", err, strings.TrimSpace(string(stderr)))
}

func buildCgoArgs(opts BindingRunOptions, useBinding bool) []string {
	var args []string
	if opts.ObjDir != "" {
		args = append(args, "-objdir", filepath.Clean(opts.ObjDir))
	}
	if opts.PkgPath != "" {
		args = append(args, "-importpath", opts.PkgPath)
	}
	if useBinding {
		args = append(args, "-binding")
	}
	args = append(args, "--")
	if opts.Flags != nil {
		args = append(args, opts.Flags.CPPFLAGS...)
		args = append(args, opts.Flags.CFLAGS...)
	}
	return append(args, opts.GoFiles...)
}

func buildCgoEnv(spec *target.Spec, flags *ResolvedFlags) []string {
	var env []string
	if spec != nil {
		if spec.GOOS != "" {
			env = append(env, "GOOS="+spec.GOOS)
		}
		if spec.GOARCH != "" {
			env = append(env, "GOARCH="+spec.GOARCH)
		}
	}
	env = append(env, "CGO_ENABLED=1")
	if flags != nil {
		if len(flags.CFLAGS) > 0 {
			env = append(env, "CGO_CFLAGS="+strings.Join(flags.CFLAGS, " "))
		}
		if len(flags.CPPFLAGS) > 0 {
			env = append(env, "CGO_CPPFLAGS="+strings.Join(flags.CPPFLAGS, " "))
		}
		if len(flags.LDFLAGS) > 0 {
			env = append(env, "CGO_LDFLAGS="+strings.Join(flags.LDFLAGS, " "))
		}
	}
	return env
}

func isUnknownBindingFlag(stderr []byte, err error) bool {
	combined := strings.ToLower(string(stderr))
	if err != nil {
		combined += " " + strings.ToLower(err.Error())
	}
	return strings.Contains(combined, "flag provided but not defined") && strings.Contains(combined, "-binding")
}

// PreprocessLLGoCgoOverlay strips `#cgo llgo...` and `#cgo ... llvm-config:...`
// lines inside an `import "C"` preamble while preserving exact line numbers.
func PreprocessLLGoCgoOverlay(src []byte) []byte {
	fset := token.NewFileSet()
	file, err := goparser.ParseFile(fset, "overlay.go", src, goparser.ParseComments)
	if err != nil || file == nil {
		return src
	}
	cg := findImportCPreamble(file)
	if cg == nil {
		return src
	}
	startLine, endLine := fset.Position(cg.Pos()).Line, fset.Position(cg.End()).Line
	lines := strings.Split(string(src), "\n")
	changed := false
	for ln := max(startLine, 1); ln <= endLine && ln-1 < len(lines); ln++ {
		trimmed := strings.TrimSpace(lines[ln-1])
		if isLLGoOnlyCgoLine(trimmed) {
			if strings.HasPrefix(trimmed, "//") {
				lines[ln-1] = "//"
			} else {
				lines[ln-1] = ""
			}
			changed = true
		}
	}
	if !changed {
		return src
	}
	return []byte(strings.Join(lines, "\n"))
}

func isLLGoOnlyCgoLine(trimmed string) bool {
	s := strings.TrimSpace(strings.TrimPrefix(trimmed, "//"))
	if !isCgoLine(s) {
		return false
	}
	header, _, ok := strings.Cut(strings.TrimSpace(s[4:]), ":")
	if !ok {
		return false
	}
	fields := strings.Fields(header)
	if len(fields) == 0 {
		return false
	}
	if fields[len(fields)-1] == "llvm-config" {
		return true
	}
	for _, clause := range fields[:len(fields)-1] {
		for _, term := range strings.Split(clause, ",") {
			if term == "llgo" {
				return true
			}
		}
	}
	return false
}

// RewriteCgo1Go unwraps `cmd/cgo`'s synthetic `_cgoCheckPointer` IIFE closures
// directly into `_Cfunc_*` calls, eliminating stack closure allocation and
// cross-package inlining blockers per Proposal 01 §7.2.
func RewriteCgo1Go(fset *token.FileSet, filename string, src []byte) ([]byte, int, error) {
	if fset == nil {
		fset = token.NewFileSet()
	}
	file, err := goparser.ParseFile(fset, filename, src, goparser.ParseComments)
	if err != nil {
		return nil, 0, err
	}
	elided := 0
	walkScopedFile(file, true, func(e ast.Expr, _ bool, _ int, _ *scopeTracker) (ast.Expr, bool) {
		if call, ok := e.(*ast.CallExpr); ok {
			if unwrapped, ok := tryElideCgoCheckClosure(call); ok {
				elided++
				return unwrapped, true
			}
		}
		return e, true
	})
	if elided == 0 {
		return src, 0, nil
	}
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, file); err != nil {
		return nil, 0, err
	}
	return buf.Bytes(), elided, nil
}

func tryElideCgoCheckClosure(call *ast.CallExpr) (*ast.CallExpr, bool) {
	if len(call.Args) != 0 {
		return nil, false
	}
	fl, ok := call.Fun.(*ast.FuncLit)
	if !ok || fl.Type == nil || fl.Body == nil || len(fl.Body.List) < 2 || (fl.Type.Params != nil && len(fl.Type.Params.List) != 0) {
		return nil, false
	}

	bindings := make(map[string]ast.Expr)
	sawCheck := false
	lastIdx := len(fl.Body.List) - 1
	for i := 0; i < lastIdx; i++ {
		switch s := fl.Body.List[i].(type) {
		case *ast.AssignStmt:
			if s.Tok != token.DEFINE || len(s.Lhs) != 1 || len(s.Rhs) != 1 {
				return nil, false
			}
			id, ok := s.Lhs[0].(*ast.Ident)
			if !ok || !strings.HasPrefix(id.Name, "_cgo") {
				return nil, false
			}
			bindings[id.Name] = s.Rhs[0]
		case *ast.ExprStmt:
			c, ok := s.X.(*ast.CallExpr)
			if !ok {
				return nil, false
			}
			fnId, ok := c.Fun.(*ast.Ident)
			if !ok || fnId.Name != "_cgoCheckPointer" {
				return nil, false
			}
			sawCheck = true
		default:
			return nil, false
		}
	}
	if !sawCheck {
		return nil, false
	}

	var targetCall *ast.CallExpr
	switch last := fl.Body.List[lastIdx].(type) {
	case *ast.ReturnStmt:
		if len(last.Results) != 1 {
			return nil, false
		}
		targetCall, ok = last.Results[0].(*ast.CallExpr)
	case *ast.ExprStmt:
		targetCall, ok = last.X.(*ast.CallExpr)
	}
	if !ok || targetCall == nil {
		return nil, false
	}
	fnId, ok := targetCall.Fun.(*ast.Ident)
	if !ok || !strings.HasPrefix(fnId.Name, "_Cfunc_") {
		return nil, false
	}

	useCount := make(map[string]int, len(bindings))
	for _, arg := range targetCall.Args {
		ast.Inspect(arg, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				if _, bound := bindings[id.Name]; bound {
					useCount[id.Name]++
				}
			}
			return true
		})
	}
	for _, cnt := range useCount {
		if cnt > 1 {
			return nil, false
		}
	}

	pos := call.Pos()
	newArgs := make([]ast.Expr, len(targetCall.Args))
	for i, arg := range targetCall.Args {
		newArgs[i] = rebaseExprPos(substituteCgoTemps(arg, bindings), pos)
	}
	var ellipsis token.Pos
	if targetCall.Ellipsis.IsValid() {
		ellipsis = pos
	}
	return &ast.CallExpr{
		Fun: &ast.Ident{NamePos: pos, Name: fnId.Name}, Lparen: pos, Args: newArgs, Ellipsis: ellipsis, Rparen: pos,
	}, true
}

func rebaseExprPos(e ast.Expr, pos token.Pos) ast.Expr {
	switch x := e.(type) {
	case *ast.Ident:
		return &ast.Ident{NamePos: pos, Name: x.Name}
	case *ast.BasicLit:
		return &ast.BasicLit{ValuePos: pos, Kind: x.Kind, Value: x.Value}
	case *ast.ParenExpr:
		return &ast.ParenExpr{Lparen: pos, X: rebaseExprPos(x.X, pos), Rparen: pos}
	case *ast.UnaryExpr:
		return &ast.UnaryExpr{OpPos: pos, Op: x.Op, X: rebaseExprPos(x.X, pos)}
	case *ast.StarExpr:
		return &ast.StarExpr{Star: pos, X: rebaseExprPos(x.X, pos)}
	case *ast.BinaryExpr:
		return &ast.BinaryExpr{X: rebaseExprPos(x.X, pos), OpPos: pos, Op: x.Op, Y: rebaseExprPos(x.Y, pos)}
	case *ast.SelectorExpr:
		return &ast.SelectorExpr{X: rebaseExprPos(x.X, pos), Sel: &ast.Ident{NamePos: pos, Name: x.Sel.Name}}
	case *ast.IndexExpr:
		return &ast.IndexExpr{X: rebaseExprPos(x.X, pos), Lbrack: pos, Index: rebaseExprPos(x.Index, pos), Rbrack: pos}
	case *ast.CallExpr:
		args := make([]ast.Expr, len(x.Args))
		for i, a := range x.Args {
			args[i] = rebaseExprPos(a, pos)
		}
		var ell token.Pos
		if x.Ellipsis.IsValid() {
			ell = pos
		}
		return &ast.CallExpr{Fun: rebaseExprPos(x.Fun, pos), Lparen: pos, Args: args, Ellipsis: ell, Rparen: pos}
	}
	return e
}

func substituteCgoTemps(e ast.Expr, bindings map[string]ast.Expr) ast.Expr {
	if e == nil || len(bindings) == 0 {
		return e
	}
	switch x := e.(type) {
	case *ast.Ident:
		if repl, ok := bindings[x.Name]; ok {
			return repl
		}
	case *ast.ParenExpr:
		x.X = substituteCgoTemps(x.X, bindings)
	case *ast.UnaryExpr:
		x.X = substituteCgoTemps(x.X, bindings)
	case *ast.StarExpr:
		x.X = substituteCgoTemps(x.X, bindings)
	case *ast.CallExpr:
		x.Fun = substituteCgoTemps(x.Fun, bindings)
		for i, a := range x.Args {
			x.Args[i] = substituteCgoTemps(a, bindings)
		}
	case *ast.BinaryExpr:
		x.X = substituteCgoTemps(x.X, bindings)
		x.Y = substituteCgoTemps(x.Y, bindings)
	case *ast.IndexExpr:
		x.X = substituteCgoTemps(x.X, bindings)
		x.Index = substituteCgoTemps(x.Index, bindings)
	case *ast.SelectorExpr:
		x.X = substituteCgoTemps(x.X, bindings)
	}
	return e
}
