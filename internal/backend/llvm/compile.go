package llvm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/xgo-dev/llgo/internal/backend"
)

const (
	cc1OutSentinel      = "__LLGO_CC1_OUT_SENTINEL__"
	compileAsmWaitDelay = 5 * time.Second
)

func optLevelFlag(level backend.OptLevel) (string, error) {
	switch level {
	case backend.OptO0:
		return "-O0", nil
	case backend.OptO1:
		return "-O1", nil
	case backend.OptO2:
		return "-O2", nil
	case backend.OptO3:
		return "-O3", nil
	case backend.OptOs:
		return "-Os", nil
	case backend.OptOz:
		return "-Oz", nil
	default:
		return "", fmt.Errorf("llvm: unknown OptLevel %d", level)
	}
}

func (b *Backend) buildClangBaseArgs(rt resolvedTarget, opts backend.Options) ([]string, error) {
	optFlag, err := optLevelFlag(opts.OptLevel)
	if err != nil {
		return nil, err
	}

	isAVR := strings.HasPrefix(strings.ToLower(rt.triple), "avr")
	if isAVR && optFlag == "-O0" {
		// LLVM's AVR RegAllocFast (-O0) exhausts AVR's 3 pointer pairs (X/Y/Z)
		// on standard Go indirect funcval/interface calls; use -O1 so LLVM's
		// greedy register allocator handles double-indirection icalls cleanly.
		optFlag = "-O1"
	}

	args := []string{
		"-x", "ir",
		optFlag,
		"-target", rt.triple,
		"-Wno-override-module",
	}
	if isAVR && rt.cpu != "" && rt.cpu != "generic" {
		args = append(args, "-mmcu="+rt.cpu)
	}

	if opts.DebugInfo {
		args = append(args, "-g")
	}
	if opts.Race {
		args = append(args, "-fsanitize=thread")
	}
	if opts.ASan {
		args = append(args, "-fsanitize=address")
	}
	if opts.MSan {
		args = append(args, "-fsanitize=memory")
	}

	switch pgo := strings.TrimSpace(opts.LLVMPGO); pgo {
	case "", "off":
	case "generate":
		args = append(args, "-fprofile-generate")
	default:
		args = append(args, "-fprofile-use="+pgo)
	}

	if rt.isELF {
		args = append(args, "-ffunction-sections", "-fdata-sections")
	}
	if !rt.isWasm {
		switch strings.ToLower(strings.TrimSpace(rt.relocModel)) {
		case "pic":
			args = append(args, "-fPIC")
		case "static":
			args = append(args, "-fno-PIC")
		}
	}
	if cm := strings.TrimSpace(rt.codeModel); cm != "" {
		args = append(args, "-mcmodel="+cm)
	}
	if rt.isEmbedded && !rt.isELF {
		args = append(args, "-ffunction-sections", "-fdata-sections")
	}
	if abi := strings.TrimSpace(rt.targetABI); abi != "" {
		args = append(args, "-mabi="+abi)
	}
	if (opts.OptLevel == backend.OptOs || opts.OptLevel == backend.OptOz) &&
		!opts.Race && !opts.ASan && !opts.MSan {
		args = append(args, "-Xclang", "-fmerge-functions")
	}
	if opts.OptLevel == backend.OptOs && !rt.isWasm && !rt.isEmbedded &&
		(rt.isMachO || rt.isELF) && (strings.HasPrefix(rt.triple, "aarch64") || strings.HasPrefix(rt.triple, "arm64")) {
		args = append(args, "-mllvm", "-enable-machine-outliner=always")
	}
	if opts.DisableShrinkWrap {
		args = append(args, "-mllvm", "-enable-shrink-wrap=false")
	}

	args = append(args, b.extraArgs...)
	return args, nil
}

func (b *Backend) canUseDirectCC1(opts backend.Options) bool {
	if runtime.GOOS == "windows" || b.clangPath == "" || len(b.extraArgs) > 0 {
		return false
	}
	if opts.Race || opts.ASan || opts.MSan || opts.DisableShrinkWrap {
		return false
	}
	if pgo := strings.TrimSpace(opts.LLVMPGO); pgo != "" && pgo != "off" {
		return false
	}
	return true
}

func (b *Backend) compileWithClang(irText string, rt resolvedTarget, opts backend.Options) (obj []byte, bc []byte, err error) {
	if b.clangPath == "" {
		return nil, nil, errors.New("llvm: clang toolchain not found (set Config.ClangPath or install clang on PATH)")
	}
	if !b.clangIsApple && b.clangMajor > 0 && b.clangMajor < 16 {
		return nil, nil, fmt.Errorf("llvm: unsupported clang major version %d (%q); minimum supported LLVM major is 16", b.clangMajor, b.clangVersion)
	}

	baseArgs, err := b.buildClangBaseArgs(rt, opts)
	if err != nil {
		return nil, nil, err
	}

	tmpDir, err := os.MkdirTemp(b.tempDir, "llgo-llvm-*")
	if err != nil {
		return nil, nil, fmt.Errorf("llvm: create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	allowCC1 := b.canUseDirectCC1(opts)
	if opts.EmitObject {
		outPath := filepath.Join(tmpDir, "out.o")
		if err := b.compileArtifact(baseArgs, false, false, outPath, irText, allowCC1); err != nil {
			return nil, nil, err
		}
		obj, err = os.ReadFile(outPath)
		if err != nil {
			return nil, nil, fmt.Errorf("llvm: read compiled object: %w", err)
		}
	}

	if opts.EmitBitcode {
		outPath := filepath.Join(tmpDir, "out.bc")
		if err := b.compileArtifact(baseArgs, true, opts.LTOThin, outPath, irText, allowCC1); err != nil {
			return nil, nil, err
		}
		bc, err = os.ReadFile(outPath)
		if err != nil {
			return nil, nil, fmt.Errorf("llvm: read compiled bitcode: %w", err)
		}
	}

	return obj, bc, nil
}

func driverArgsForArtifact(baseArgs []string, emitBitcode, ltoThin bool, outPath string) []string {
	args := make([]string, 0, len(baseArgs)+5)
	args = append(args, baseArgs...)
	args = append(args, "-c")
	if emitBitcode {
		if ltoThin {
			args = append(args, "-flto=thin")
		} else {
			args = append(args, "-emit-llvm")
		}
	}
	args = append(args, "-o", outPath, "-")
	return args
}

func cc1CacheKey(baseArgs []string, emitBitcode, ltoThin bool) string {
	mode := "obj"
	if emitBitcode {
		if ltoThin {
			mode = "bc-thin"
		} else {
			mode = "bc"
		}
	}
	return mode + "\x00" + strings.Join(baseArgs, "\x00")
}

func (b *Backend) compileArtifact(baseArgs []string, emitBitcode, ltoThin bool, outPath, irText string, allowCC1 bool) error {
	if allowCC1 {
		if tmpl, ok := b.lookupOrProbeCC1(baseArgs, emitBitcode, ltoThin); ok && tmpl.Valid {
			args := instantiateCC1Args(tmpl, outPath)
			err := b.runCommand(tmpl.Exe, args, irText)
			if err == nil {
				return nil
			}
			// If the cached -cc1 executable disappeared on disk, invalidate and fall back.
			if errors.Is(err, os.ErrNotExist) {
				b.invalidateCC1(cc1CacheKey(baseArgs, emitBitcode, ltoThin))
			} else {
				return err
			}
		}
	}
	return b.runCommand(b.clangPath, driverArgsForArtifact(baseArgs, emitBitcode, ltoThin, outPath), irText)
}

func instantiateCC1Args(tmpl cc1Template, outPath string) []string {
	args := slices.Clone(tmpl.Args)
	args[tmpl.OutIdx] = outPath
	if tmpl.DebugDirIdx >= 0 || tmpl.CovDirIdx >= 0 {
		if wd, err := os.Getwd(); err == nil && wd != "" {
			if tmpl.DebugDirIdx >= 0 {
				args[tmpl.DebugDirIdx] = "-fdebug-compilation-dir=" + wd
			}
			if tmpl.CovDirIdx >= 0 {
				args[tmpl.CovDirIdx] = "-fcoverage-compilation-dir=" + wd
			}
		}
	}
	return args
}

func (b *Backend) lookupOrProbeCC1(baseArgs []string, emitBitcode, ltoThin bool) (cc1Template, bool) {
	return b.lookupOrProbeCC1WithSync(baseArgs, emitBitcode, ltoThin, b.clangIsApple)
}

func (b *Backend) lookupOrProbeCC1WithSync(baseArgs []string, emitBitcode, ltoThin, syncProbe bool) (cc1Template, bool) {
	key := cc1CacheKey(baseArgs, emitBitcode, ltoThin)
	b.cc1Mu.Lock()
	if tmpl, ok := b.cc1Cache[key]; ok {
		b.cc1Mu.Unlock()
		return tmpl, true
	}
	if done, inflight := b.cc1Probing[key]; inflight {
		b.cc1Mu.Unlock()
		if !syncProbe {
			return cc1Template{}, false
		}
		<-done
		b.cc1Mu.Lock()
		tmpl, ok := b.cc1Cache[key]
		b.cc1Mu.Unlock()
		return tmpl, ok
	}
	if b.closed.Load() {
		b.cc1Mu.Unlock()
		return cc1Template{}, false
	}
	if b.cc1Probing == nil {
		b.cc1Probing = make(map[string]chan struct{})
	}
	b.cc1Probing[key] = make(chan struct{})
	b.probeWG.Add(1)
	b.cc1Mu.Unlock()

	runProbe := func(args []string) cc1Template {
		defer b.probeWG.Done()
		var tmpl cc1Template
		defer func() {
			b.storeCC1Template(key, tmpl)
		}()
		tmpl = b.probeCC1Template(args, emitBitcode, ltoThin)
		return tmpl
	}

	// On Apple clang (/usr/bin/clang xcrun shim) or when synchronous probing is
	// requested to populate the direct llc -O0 template once, probe
	// synchronously. Concurrent syncProbe callers wait on the in-flight channel
	// above so they never race past an unfinished probe and drop target flags
	// such as -mrelocation-model pic.
	if syncProbe {
		return runProbe(baseArgs), true
	}

	baseCopy := slices.Clone(baseArgs)
	go runProbe(baseCopy)
	return cc1Template{}, false
}

func (b *Backend) storeCC1Template(key string, tmpl cc1Template) {
	b.cc1Mu.Lock()
	if b.cc1Cache == nil {
		b.cc1Cache = make(map[string]cc1Template)
	}
	b.cc1Cache[key] = tmpl
	done := b.cc1Probing[key]
	delete(b.cc1Probing, key)
	var snapshot map[string]cc1Template
	if b.clangIDValid && tmpl.Valid {
		snapshot = cloneCC1Map(b.cc1Cache)
	}
	b.cc1Mu.Unlock()
	if done != nil {
		close(done)
	}

	if snapshot != nil {
		rec := clangProbeRecord{
			Identity:   b.clangID,
			Version:    b.clangVersion,
			CC1:        snapshot,
			LLCPath:    b.llcPath,
			LLCStat:    b.llcStat,
			LLCChecked: true,
		}
		memClangProbeMu.Lock()
		memClangProbes[b.clangID] = rec
		memClangProbeMu.Unlock()
		saveDiskClangProbe(rec, b.cacheDir)
	}
}

func (b *Backend) invalidateCC1(key string) {
	b.cc1Mu.Lock()
	delete(b.cc1Cache, key)
	b.cc1Mu.Unlock()
}

func (b *Backend) probeCC1Template(baseArgs []string, emitBitcode, ltoThin bool) cc1Template {
	probeArgs := make([]string, 0, len(baseArgs)+6)
	probeArgs = append(probeArgs, "-###")
	probeArgs = append(probeArgs, driverArgsForArtifact(baseArgs, emitBitcode, ltoThin, cc1OutSentinel)...)
	cmd := exec.Command(b.clangPath, probeArgs...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return cc1Template{}
	}
	tmpl, ok := parseCC1ProbeOutput(stderr.String(), os.TempDir())
	if !ok {
		return cc1Template{}
	}
	if st, err := os.Stat(tmpl.Exe); err != nil || st.IsDir() {
		return cc1Template{}
	}
	return tmpl
}

// parseCC1ProbeOutput parses `clang -###` stderr and extracts a reusable
// single-command `-cc1` template when it is safe to bypass the clang driver.
func parseCC1ProbeOutput(stderr, hostTmpDir string) (cc1Template, bool) {
	var cmds [][]string
	for line := range strings.SplitSeq(stderr, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, `"`) {
			continue
		}
		argv, ok := splitQuotedCommandLine(trimmed)
		if !ok || len(argv) == 0 {
			return cc1Template{}, false
		}
		cmds = append(cmds, argv)
	}
	if len(cmds) != 1 {
		return cc1Template{}, false
	}
	argv := cmds[0]
	if len(argv) < 5 || argv[1] != "-cc1" {
		return cc1Template{}, false
	}
	cleanTmp := ""
	if hostTmpDir != "" {
		cleanTmp = filepath.Clean(hostTmpDir)
	}
	args := argv[1:]
	outIdx := -1
	debugDirIdx := -1
	covDirIdx := -1
	sawXIR := false
	sawStdin := false
	for i, a := range args {
		if a == cc1OutSentinel {
			if outIdx >= 0 || i == 0 || args[i-1] != "-o" {
				return cc1Template{}, false
			}
			outIdx = i
			continue
		}
		if strings.HasPrefix(a, "-fdebug-compilation-dir=") {
			debugDirIdx = i
			continue
		}
		if strings.HasPrefix(a, "-fcoverage-compilation-dir=") {
			covDirIdx = i
			continue
		}
		if a == "-x" && i+1 < len(args) && args[i+1] == "ir" {
			sawXIR = true
		}
		if a == "-" && (i == 0 || args[i-1] != "-main-file-name") {
			sawStdin = true
		}
		if strings.HasPrefix(a, "/tmp/") || strings.HasPrefix(a, "/var/folders/") ||
			(cleanTmp != "" && strings.HasPrefix(a, cleanTmp+string(filepath.Separator))) {
			return cc1Template{}, false
		}
	}
	if outIdx < 0 || !sawXIR || !sawStdin {
		return cc1Template{}, false
	}
	return cc1Template{
		Exe:         argv[0],
		Args:        args,
		OutIdx:      outIdx,
		DebugDirIdx: debugDirIdx,
		CovDirIdx:   covDirIdx,
		Valid:       true,
	}, true
}

func splitQuotedCommandLine(line string) ([]string, bool) {
	var args []string
	var cur strings.Builder
	inQuote := false
	inToken := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			inToken = true
			continue
		}
		if c == '"' {
			inQuote = !inQuote
			inToken = true
			continue
		}
		if !inQuote && (c == ' ' || c == '\t') {
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
			continue
		}
		cur.WriteByte(c)
		inToken = true
	}
	if inQuote || escaped {
		return nil, false
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args, true
}

func (b *Backend) runCommand(exe string, args []string, irText string) error {
	cmd := exec.Command(exe, args...)
	cmd.Stdin = strings.NewReader(irText)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("llvm: clang failed (%w):\n%s", err, msg)
		}
		return fmt.Errorf("llvm: clang failed: %w", err)
	}
	return nil
}

// SupportsIR21Clang reports whether the configured clang executable is a
// non-Apple LLVM >= 21 toolchain capable of consuming modern LLVM textual IR
// directly (for example captures(none) parameter attributes). Unparseable
// versions (major == 0) and Apple clang return false; useLegacyNoCapture
// applies !SupportsIR21Clang() whenever clang is configured so both predicates
// stay aligned.
func (b *Backend) SupportsIR21Clang() bool {
	return b != nil && b.clangPath != "" && !b.clangIsApple && b.clangMajor >= 21
}

// CompileIRToAsm compiles LLVM textual IR to target assembly via clang -S under
// ctx using buildClangBaseArgs (matching compileWithClang target flags and
// ExtraArgs). It returns the emitted assembly from stdout, raw clang stderr
// (for caller cross-target availability checks and diagnostics), and any
// execution error; it returns an error immediately if the backend is closed or
// no clang executable was found. Callers passing IR from
// CompileCGU(..., EmitIR: true) must ensure the IR matches the configured clang
// version (for example, LLVM 21+ captures(none) attributes are rejected by
// Apple clang and LLVM < 21; check SupportsIR21Clang first). A nil ctx defaults
// to context.Background(); WaitDelay (compileAsmWaitDelay) and Unix
// process-group cancellation bound teardown if the clang driver spawns a -cc1
// subprocess.
func (b *Backend) CompileIRToAsm(ctx context.Context, irText string, opts backend.Options) (string, string, error) {
	if b == nil || b.clangPath == "" {
		return "", "", errors.New("llvm: clang toolchain not found")
	}
	if b.closed.Load() {
		return "", "", errors.New("llvm: backend is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	addrSize := int64(8)
	if opts.Target != nil && opts.Target.PtrSize() != 0 {
		addrSize = opts.Target.PtrSize()
	}
	rt, err := resolveTarget(opts.Target, addrSize)
	if err != nil {
		return "", "", err
	}
	baseArgs, err := b.buildClangBaseArgs(rt, opts)
	if err != nil {
		return "", "", err
	}
	args := make([]string, 0, len(baseArgs)+4)
	args = append(args, baseArgs...)
	args = append(args, "-S", "-o", "-", "-")

	cmd := exec.CommandContext(ctx, b.clangPath, args...)
	configureCompileAsmProc(cmd)
	cmd.WaitDelay = compileAsmWaitDelay
	cmd.Stdin = strings.NewReader(irText)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	return stdout.String(), stderr.String(), err
}

// ExtractFuncIR extracts the full LLVM textual IR definition of sym, anchored
// to line-start `define ` headers. It matches @sym( or @"sym"( as the defined
// function symbol (skipping balanced return-type braces such as `{ i64, i1 }`
// and return-attribute parens), scans past the balanced parameter list (so
// literal-struct parameter types such as `{ i32, i32 }` do not terminate
// extraction early), and tracks body brace nesting while skipping string
// literals and `;` comments for both single- and multi-line definitions.
func ExtractFuncIR(ir, sym string) string {
	quoted, plain := `@"`+sym+`"(`, `@`+sym+`(`
	for pos := 0; pos < len(ir); {
		lineEnd := strings.IndexByte(ir[pos:], '\n')
		var line string
		var nextPos int
		if lineEnd < 0 {
			line = ir[pos:]
			nextPos = len(ir)
		} else {
			line = ir[pos : pos+lineEnd]
			nextPos = pos + lineEnd + 1
		}
		if strings.HasPrefix(line, "define ") {
			if paramOff, ok := matchDefineHeader(line, quoted, plain); ok {
				if end, found := findFuncBodyEnd(ir, pos+paramOff); found {
					return ir[pos:end]
				}
				return ir[pos:]
			}
		}
		pos = nextPos
	}
	return ""
}

func matchDefineHeader(line, quoted, plain string) (int, bool) {
	parenDepth, braceDepth := 0, 0
	inStr, escaped := false, false
	for i := len("define "); i < len(line); i++ {
		c := line[i]
		if inStr {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case ';':
			return -1, false
		case '"':
			inStr = true
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '{':
			braceDepth++
		case '}':
			if braceDepth > 0 {
				braceDepth--
			}
		case '@':
			if parenDepth != 0 || braceDepth != 0 {
				continue
			}
			prev := line[i-1]
			if prev != ' ' && prev != '\t' && prev != '}' && prev != '>' {
				continue
			}
			if strings.HasPrefix(line[i:], quoted) {
				return i + len(quoted) - 1, true
			}
			if strings.HasPrefix(line[i:], plain) {
				return i + len(plain) - 1, true
			}
			return -1, false
		}
	}
	return -1, false
}

func findFuncBodyEnd(ir string, paramOpen int) (int, bool) {
	// First walk balanced (...) of the parameter list so literal-struct
	// parameter types like `{ i32, i32 }` are ignored before body brace tracking.
	parenDepth := 0
	inStr, inComment, escaped := false, false, false
	bodySearch := -1
	for i := paramOpen; i < len(ir); i++ {
		c := ir[i]
		if inComment {
			if c == '\n' {
				inComment = false
			}
			continue
		}
		if inStr {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case ';':
			inComment = true
		case '"':
			inStr = true
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
				if parenDepth == 0 {
					bodySearch = i + 1
				}
			}
		}
		if bodySearch >= 0 {
			break
		}
	}
	if bodySearch < 0 {
		return 0, false
	}

	// Next track body `{` / `}` nesting starting at the first `{` after `)`.
	depth := 0
	inStr, inComment, escaped = false, false, false
	for i := bodySearch; i < len(ir); i++ {
		c := ir[i]
		if inComment {
			if c == '\n' {
				inComment = false
			}
			continue
		}
		if inStr {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case ';':
			inComment = true
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
				if depth == 0 {
					end := i + 1
					if end < len(ir) && ir[end] == '\n' {
						end++
					}
					return end, true
				}
			}
		}
	}
	return 0, false
}
