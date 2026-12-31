package irgate_test

import (
	"bytes"
	"crypto/sha256"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

var (
	updateIRSnapshots = flag.Bool("update-ir-snapshots", false, "update golden normalized LLVM IR snapshots under testdata/ir_snapshots/")

	irVerifierMu    sync.Mutex
	irVerifierCache = make(map[string][2]string)
	verifiedIRCache sync.Map // map[[32]byte]struct{} (only records passing IR digests)
	irVerifySemOnce sync.Once
	irVerifySem     chan struct{}
	reLLVMMajor     = regexp.MustCompile(`version\s+(\d+)\.`)
)

func acquireIRVerifySlot() func() {
	irVerifySemOnce.Do(func() {
		irVerifySem = make(chan struct{}, max(runtime.GOMAXPROCS(0)/2, 2))
	})
	irVerifySem <- struct{}{}
	return func() { <-irVerifySem }
}

type irGapEntry struct {
	id       string
	platform string
	reason   string
}

type irCheckResult struct {
	id     string
	passed bool
	detail string
}

func matchIRPlatform(sel, goos, goarch string) bool {
	sel = strings.TrimSpace(sel)
	if sel == "" {
		return true
	}
	pair := goos + "/" + goarch
	for _, raw := range strings.Split(sel, ",") {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			continue
		}
		neg := false
		if strings.HasPrefix(tok, "!") {
			neg = true
			tok = strings.TrimSpace(strings.TrimPrefix(tok, "!"))
		}
		hit := tok == goos || tok == goarch || tok == pair
		if (neg && !hit) || (!neg && hit) {
			return true
		}
	}
	return false
}

func evaluateIRRatchet(surface string, checks []irCheckResult, gaps []irGapEntry, goos, goarch string) (passed, tracked int, violations []string) {
	gapReason := make(map[string]string, len(gaps))
	activeGap := make(map[string]bool, len(gaps))
	for _, g := range gaps {
		id := strings.TrimSpace(g.id)
		if id == "" || strings.TrimSpace(g.reason) == "" {
			violations = append(violations, fmt.Sprintf("[%s] invalid-gap: %+v", surface, g))
			continue
		}
		if _, dup := gapReason[id]; dup {
			violations = append(violations, fmt.Sprintf("[%s] duplicate-gap: %s", surface, id))
			continue
		}
		gapReason[id] = g.reason
		if matchIRPlatform(g.platform, goos, goarch) {
			activeGap[id] = true
		}
	}

	seen := make(map[string]bool, len(checks))
	for _, c := range checks {
		if seen[c.id] {
			violations = append(violations, fmt.Sprintf("[%s] duplicate-check: %s", surface, c.id))
			continue
		}
		seen[c.id] = true
		isGap := activeGap[c.id]
		if c.passed {
			if isGap {
				violations = append(violations, fmt.Sprintf("[%s] unexpected-pass: %s (remove from gap manifest; old reason: %s)", surface, c.id, gapReason[c.id]))
			} else {
				passed++
			}
		} else {
			if isGap {
				tracked++
			} else {
				violations = append(violations, fmt.Sprintf("[%s] unexpected-fail: %s (%s)", surface, c.id, c.detail))
			}
		}
	}

	for _, g := range gaps {
		id := strings.TrimSpace(g.id)
		if id != "" && activeGap[id] && !seen[id] {
			violations = append(violations, fmt.Sprintf("[%s] stale-gap: %s (never evaluated; reason: %s)", surface, id, g.reason))
		}
	}
	return passed, tracked, violations
}

func enforceIRRatchet(t *testing.T, surface string, checks []irCheckResult, gaps []irGapEntry) {
	t.Helper()
	passed, tracked, violations := evaluateIRRatchet(surface, checks, gaps, runtime.GOOS, runtime.GOARCH)
	t.Logf("[%s] %d / %d passed, %d tracked gaps", surface, passed, len(checks), tracked)
	for _, v := range violations {
		t.Error(v)
	}
}

func toolLLVMMajor(toolPath string) string {
	if toolPath == "" {
		return ""
	}
	stem := strings.TrimSuffix(filepath.Base(toolPath), filepath.Ext(toolPath))
	if idx := strings.LastIndexByte(stem, '-'); idx >= 0 && idx+1 < len(stem) {
		suf := stem[idx+1:]
		allDigits := true
		for i := range len(suf) {
			if suf[i] < '0' || suf[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return suf
		}
	}
	out, err := exec.Command(toolPath, "--version").CombinedOutput()
	if err != nil {
		return ""
	}
	if m := reLLVMMajor.FindSubmatch(out); len(m) == 2 {
		return string(m[1])
	}
	return ""
}

func llvmToolCandidates(base, clangPath, clangMajor string) []string {
	var cands []string
	if clangPath != "" {
		dir := filepath.Dir(clangPath)
		if clangMajor != "" {
			cands = append(cands, filepath.Join(dir, base+"-"+clangMajor))
		}
		cands = append(cands, filepath.Join(dir, base))
		if clangMajor != "" {
			cands = append(cands, base+"-"+clangMajor)
		}
		// Never fall back to unversioned or older mismatched PATH tools (e.g.
		// /usr/bin/opt-18 when clangPath is LLVM 23): fall back to clangPath.
		return cands
	}
	cands = append(cands, base)
	for _, v := range []string{"23", "22", "21", "20", "19", "18"} {
		cands = append(cands, base+"-"+v)
	}
	cands = append(cands,
		filepath.Join("/opt/homebrew/opt/llvm/bin", base),
		filepath.Join("/opt/homebrew/bin", base),
		filepath.Join("/usr/local/opt/llvm/bin", base),
	)
	return cands
}

func resolveLLVMIRVerifier(clangPath string) (kind, path string) {
	irVerifierMu.Lock()
	if cached, ok := irVerifierCache[clangPath]; ok {
		irVerifierMu.Unlock()
		return cached[0], cached[1]
	}
	irVerifierMu.Unlock()

	clangMajor := toolLLVMMajor(clangPath)
	matchMajor := func(candPath string) bool {
		if clangMajor == "" {
			return true
		}
		cm := toolLLVMMajor(candPath)
		return cm != "" && cm == clangMajor
	}

	var foundKind, foundPath string
	for _, tool := range []string{"opt", "llvm-as"} {
		for _, cand := range llvmToolCandidates(tool, clangPath, clangMajor) {
			if p, err := exec.LookPath(cand); err == nil && matchMajor(p) {
				foundKind = tool
				foundPath = p
				break
			}
		}
		if foundPath != "" {
			break
		}
	}
	if foundPath == "" && clangPath != "" {
		foundKind = "clang"
		foundPath = clangPath
	}
	if foundPath == "" {
		for _, cand := range llvmToolCandidates("clang", "", "") {
			if p, err := exec.LookPath(cand); err == nil {
				foundKind = "clang"
				foundPath = p
				break
			}
		}
	}

	irVerifierMu.Lock()
	irVerifierCache[clangPath] = [2]string{foundKind, foundPath}
	irVerifierMu.Unlock()
	return foundKind, foundPath
}

func verifyLLVMIRWithTool(kind, path, modName, irText string) error {
	if strings.TrimSpace(irText) == "" {
		return fmt.Errorf("empty LLVM IR for %s", modName)
	}
	var cmd *exec.Cmd
	switch kind {
	case "opt":
		cmd = exec.Command(path, "-passes=verify", "-disable-output")
	case "llvm-as":
		cmd = exec.Command(path, "-o", os.DevNull)
	case "clang":
		cmd = exec.Command(path, "-x", "ir", "-O0", "-S", "-emit-llvm", "-Wno-override-module", "-o", os.DevNull, "-")
	default:
		return fmt.Errorf("unknown verifier kind %q", kind)
	}
	cmd.Stdin = strings.NewReader(irText)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s verify %s failed: %v\n%s", kind, modName, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// verifyLLVMIRModule runs LLVM `opt -passes=verify -disable-output` (including
// versioned opt-23..opt-18, falling back to llvm-as or `clang -x ir -O0 -S
// -emit-llvm -o <DevNull> -` when opt is absent on the host).
// Byte-identical IR modules verified by the same tool binary are memoized
// process-wide so parallel showcase tests do not re-verify identical stdlib IR.
func verifyLLVMIRModule(clangPath, modName, irText string) error {
	kind, path := resolveLLVMIRVerifier(clangPath)
	if path == "" {
		return fmt.Errorf("no LLVM IR verifier (opt/llvm-as/clang) found on host")
	}
	h := sha256.New()
	_, _ = h.Write([]byte(kind))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(path))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(irText))
	var key [32]byte
	h.Sum(key[:0])
	if _, ok := verifiedIRCache.Load(key); ok {
		return nil
	}
	release := acquireIRVerifySlot()
	defer release()
	if _, ok := verifiedIRCache.Load(key); ok {
		return nil
	}
	if err := verifyLLVMIRWithTool(kind, path, modName, irText); err != nil {
		return err
	}
	verifiedIRCache.Store(key, struct{}{})
	return nil
}

type parsedIRFunc struct {
	name         string
	header       string
	raw          string
	calls        []string
	intrinsics   []string
	hasPoisonRet bool
	hasUndefRet  bool
	hasExitSys   bool
}

type parsedIRModule struct {
	funcs       map[string]*parsedIRFunc
	order       []string
	decls       map[string]string
	hasReflect  bool
	userFuncCnt int
}

var (
	reIRFuncSym  = regexp.MustCompile(`@("[^"]+"|[-a-zA-Z0-9_$.]+)`)
	reIRCallSym  = regexp.MustCompile(`\b(?:call|invoke)\b[^@\n]*@("[^"]+"|[-a-zA-Z0-9_$.]+)`)
	reIRSSAReg   = regexp.MustCompile(`%([a-zA-Z_$.][a-zA-Z0-9_$.]*|[0-9]+)`)
	reIRMeta     = regexp.MustCompile(`(?:,\s*|\s+)![a-zA-Z0-9_.]+\s+![0-9]+`)
	reIRAttrGrp  = regexp.MustCompile(`\s+#[0-9]+`)
	reIRRTTIHash = regexp.MustCompile(`(rtti\.[^"\s]+?)\.[0-9a-fA-F]{12,}`)
	reIRStrHash  = regexp.MustCompile(`(@"(?:[^"]+\.)?\$str\.)[0-9a-fA-F]{8,}"`)
	reIRAnonHash = regexp.MustCompile(`(@"(?:[^"]+\.)?(?:\$const|\$fval|\$lit)\.)[0-9a-fA-F]{8,}"`)
	reIRBlockLbl = regexp.MustCompile(`^([a-zA-Z0-9_$.]+):(?:\s*;.*)?$`)
	reIRTrailCmt = regexp.MustCompile(`\s*;.*$`)
)

func parseIRModule(ir string) *parsedIRModule {
	mod := &parsedIRModule{
		funcs:      make(map[string]*parsedIRFunc),
		decls:      make(map[string]string),
		hasReflect: strings.Contains(ir, `"reflect.`) || strings.Contains(ir, `@reflect.`),
	}
	lines := strings.Split(strings.ReplaceAll(ir, "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "declare ") {
			if m := reIRFuncSym.FindStringSubmatch(trimmed); len(m) == 2 {
				mod.decls[strings.Trim(m[1], `"`)] = trimmed
			}
			continue
		}
		if !strings.HasPrefix(trimmed, "define ") {
			continue
		}
		m := reIRFuncSym.FindStringSubmatch(trimmed)
		if len(m) != 2 {
			continue
		}
		name := strings.Trim(m[1], `"`)
		start := i
		for i < len(lines) && strings.TrimSpace(lines[i]) != "}" {
			i++
		}
		end := min(i, len(lines)-1)
		raw := strings.Join(lines[start:end+1], "\n")
		pf := &parsedIRFunc{name: name, header: trimmed, raw: raw}
		callSet := make(map[string]bool)
		intrSet := make(map[string]bool)
		for _, bl := range lines[start+1 : end] {
			lt := strings.TrimSpace(bl)
			if strings.HasPrefix(lt, "ret ") {
				if strings.Contains(lt, " poison") {
					pf.hasPoisonRet = true
				}
				if strings.Contains(lt, " undef") {
					pf.hasUndefRet = true
				}
			}
			for _, cm := range reIRCallSym.FindAllStringSubmatch(lt, -1) {
				callee := strings.Trim(cm[1], `"`)
				if strings.HasPrefix(callee, "llvm.") {
					if !intrSet[callee] {
						intrSet[callee] = true
						pf.intrinsics = append(pf.intrinsics, callee)
					}
				} else if !callSet[callee] {
					callSet[callee] = true
					pf.calls = append(pf.calls, callee)
				}
				if strings.Contains(callee, "exitsyscall") {
					pf.hasExitSys = true
				}
			}
		}
		slices.Sort(pf.calls)
		slices.Sort(pf.intrinsics)
		mod.funcs[name] = pf
		mod.order = append(mod.order, name)
		if !strings.HasPrefix(name, "__llgo") && !strings.HasPrefix(name, "runtime.") && !strings.HasPrefix(name, "rtti.") {
			mod.userFuncCnt++
		}
	}
	return mod
}

// normalizeFuncBodyIR produces a deterministic full normalized LLVM IR body
// by alpha-renaming SSA parameters (%arg0, %arg1, ...) and values (%v0, %v1, ...),
// canonicalizing block labels (bb0, bb1, ...), stripping volatile debug/prof
// metadata and numbered attribute groups, and redacting hex content hashes.
func normalizeFuncBodyIR(raw string) string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	blkMap := make(map[string]string)
	blkIdx := 0
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if m := reIRBlockLbl.FindStringSubmatch(t); len(m) == 2 {
			if _, ok := blkMap[m[1]]; !ok {
				blkMap[m[1]] = fmt.Sprintf("bb%d", blkIdx)
				blkIdx++
			}
		}
	}

	regMap := make(map[string]string)
	argIdx := 0
	valIdx := 0
	cleanMeta := func(s string) string {
		s = reIRTrailCmt.ReplaceAllString(s, "")
		s = reIRMeta.ReplaceAllString(s, "")
		s = reIRAttrGrp.ReplaceAllString(s, "")
		for {
			next := reIRRTTIHash.ReplaceAllString(s, "${1}.<hash>")
			if next == s {
				break
			}
			s = next
		}
		s = reIRStrHash.ReplaceAllString(s, `${1}<hash>"`)
		s = reIRAnonHash.ReplaceAllString(s, `${1}<hash>"`)
		return strings.TrimRight(s, " \t")
	}

	var out []string
	for idx, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, ";") {
			continue
		}
		if idx == 0 && strings.HasPrefix(t, "define ") {
			s := cleanMeta(t)
			s = reIRSSAReg.ReplaceAllStringFunc(s, func(m string) string {
				if mapped, ok := regMap[m]; ok {
					return mapped
				}
				mapped := fmt.Sprintf("%%arg%d", argIdx)
				argIdx++
				regMap[m] = mapped
				return mapped
			})
			out = append(out, s)
			continue
		}
		if m := reIRBlockLbl.FindStringSubmatch(t); len(m) == 2 {
			out = append(out, blkMap[m[1]]+":")
			continue
		}
		s := cleanMeta(line)
		s = reIRSSAReg.ReplaceAllStringFunc(s, func(m string) string {
			rawName := strings.TrimPrefix(m, "%")
			if blk, ok := blkMap[rawName]; ok {
				return "%" + blk
			}
			if mapped, ok := regMap[m]; ok {
				return mapped
			}
			mapped := fmt.Sprintf("%%v%d", valIdx)
			valIdx++
			regMap[m] = mapped
			return mapped
		})
		out = append(out, s)
	}
	return strings.Join(out, "\n")
}

func buildFullIRSnapshot(mod *parsedIRModule, funcNames []string) string {
	var b strings.Builder
	b.WriteString("; LLGo Canonical Normalized LLVM IR Snapshot (target: linux/amd64, -O2)\n")
	b.WriteString("; Regenerate intentionally with: go test ./internal/irgate -run TestIRShowcaseFullSnapshot -update-ir-snapshots\n\n")
	for _, name := range funcNames {
		fn, ok := mod.funcs[name]
		if !ok {
			fmt.Fprintf(&b, "; MISSING FUNCTION: %s\n\n", name)
			continue
		}
		b.WriteString(normalizeFuncBodyIR(fn.raw))
		b.WriteString("\n\n")
	}
	return b.String()
}

func assertOrUpdateIRSnapshot(t *testing.T, snapPath, got string) {
	t.Helper()
	got = strings.ReplaceAll(got, "\r\n", "\n")
	if *updateIRSnapshots {
		if err := os.MkdirAll(filepath.Dir(snapPath), 0o755); err != nil {
			t.Fatalf("mkdir snapshot dir: %v", err)
		}
		if err := os.WriteFile(snapPath, []byte(got), 0o644); err != nil {
			t.Fatalf("write snapshot %s: %v", snapPath, err)
		}
		t.Logf("updated IR snapshot %s (%d bytes)", snapPath, len(got))
		return
	}
	wantRaw, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatalf("read IR snapshot %s (run with -update-ir-snapshots to generate): %v", snapPath, err)
	}
	want := strings.ReplaceAll(string(wantRaw), "\r\n", "\n")
	if got != want {
		gotLines := strings.Split(got, "\n")
		wantLines := strings.Split(want, "\n")
		firstDiff := -1
		for i := 0; i < len(gotLines) || i < len(wantLines); i++ {
			var gl, wl string
			if i < len(gotLines) {
				gl = gotLines[i]
			}
			if i < len(wantLines) {
				wl = wantLines[i]
			}
			if gl != wl {
				firstDiff = i + 1
				t.Fatalf("IR snapshot mismatch in %s at line %d:\n  want: %q\n   got: %q\n(re-run with -update-ir-snapshots if this IR change is intentional)",
					snapPath, firstDiff, wl, gl)
			}
		}
	}
}

func TestIRGateRatchetCounterexamples(t *testing.T) {
	t.Parallel()
	_, _, vFail := evaluateIRRatchet("demo", []irCheckResult{{id: "ok", passed: false, detail: "bad"}}, nil, "linux", "amd64")
	if len(vFail) != 1 || !strings.Contains(vFail[0], "unexpected-fail:") {
		t.Fatalf("expected unexpected-fail, got %v", vFail)
	}
	_, _, vPass := evaluateIRRatchet("demo", []irCheckResult{{id: "gap1", passed: true}}, []irGapEntry{{id: "gap1", reason: "old"}}, "linux", "amd64")
	if len(vPass) != 1 || !strings.Contains(vPass[0], "unexpected-pass:") {
		t.Fatalf("expected unexpected-pass, got %v", vPass)
	}
	_, _, vStale := evaluateIRRatchet("demo", []irCheckResult{{id: "x", passed: true}}, []irGapEntry{{id: "ghost", reason: "old"}}, "linux", "amd64")
	if len(vStale) != 1 || !strings.Contains(vStale[0], "stale-gap:") {
		t.Fatalf("expected stale-gap, got %v", vStale)
	}
}

func TestLLVMIRVerifierPaths(t *testing.T) {
	t.Parallel()
	const validIR = "target triple = \"wasm32-unknown-wasi\"\ndefine i32 @ok(i32 %a) {\n  ret i32 %a\n}\n"
	const badTypeIR = "define i64 @bad_type(i32 %a) {\n  ret i32 %a\n}\n"
	const badDomIR = "define i32 @bad_dom(i1 %c) {\nentry:\n  br i1 %c, label %a, label %b\na:\n  %x = add i32 1, 2\n  br label %b\nb:\n  ret i32 %x\n}\n"

	checkTool := func(t *testing.T, kind, path string) {
		t.Helper()
		if err := verifyLLVMIRWithTool(kind, path, "valid", validIR); err != nil {
			t.Fatalf("%s (%s) rejected valid IR: %v", kind, path, err)
		}
		if err := verifyLLVMIRWithTool(kind, path, "bad_type", badTypeIR); err == nil {
			t.Fatalf("%s (%s) accepted invalid type-mismatch IR", kind, path)
		}
		if err := verifyLLVMIRWithTool(kind, path, "bad_dom", badDomIR); err == nil {
			t.Fatalf("%s (%s) accepted invalid SSA dominance IR", kind, path)
		}
	}

	testedAny := false
	for _, cand := range llvmToolCandidates("opt", "", "") {
		if p, err := exec.LookPath(cand); err == nil {
			testedAny = true
			p := p
			t.Run("opt", func(t *testing.T) {
				t.Parallel()
				checkTool(t, "opt", p)
			})
			break
		}
	}
	for _, cand := range llvmToolCandidates("clang", "", "") {
		if p, err := exec.LookPath(cand); err == nil {
			testedAny = true
			p := p
			t.Run("clang_fallback", func(t *testing.T) {
				t.Parallel()
				checkTool(t, "clang", p)
			})
			break
		}
	}
	if !testedAny {
		t.Skip("neither opt nor clang found on PATH")
	}

	// Verify sibling/version-matching candidate list never falls back to older
	// unrelated opt-18 when clangPath specifies LLVM 23.
	cands := llvmToolCandidates("opt", "/opt/llvm-23/bin/clang-23", "23")
	for _, c := range cands {
		if strings.Contains(c, "-18") || c == "opt" {
			t.Fatalf("llvmToolCandidates for clang-23 must not include mismatched %q: %v", c, cands)
		}
	}
}
