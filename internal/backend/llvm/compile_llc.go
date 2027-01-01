package llvm

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
)

type probedLLCCandidate struct {
	path string
	id   clangStatIdentity
	out  []byte
}

func probeSiblingLLCCandidates(clangPath, realClangPath string) []probedLLCCandidate {
	if clangPath == "" {
		return nil
	}
	exeName := "llc"
	if runtime.GOOS == "windows" {
		exeName = "llc.exe"
	}
	var dirs []string
	if realClangPath != "" {
		dirs = append(dirs, filepath.Dir(realClangPath))
	}
	if d := filepath.Dir(clangPath); d != "" && (len(dirs) == 0 || dirs[0] != d) {
		dirs = append(dirs, d)
	}
	var out []probedLLCCandidate
	for _, dir := range dirs {
		cand := filepath.Join(dir, exeName)
		id, ok := statClangIdentity(cand)
		if !ok {
			continue
		}
		raw, err := exec.Command(cand, "--version").Output()
		if err != nil {
			continue
		}
		out = append(out, probedLLCCandidate{path: cand, id: id, out: raw})
	}
	return out
}

func selectSiblingLLCFromCandidates(cands []probedLLCCandidate, clangMajor int, isApple bool) (string, clangStatIdentity, bool) {
	if isApple || clangMajor < 16 {
		return "", clangStatIdentity{}, false
	}
	wantVer := []byte("LLVM version " + strconv.Itoa(clangMajor) + ".")
	for _, c := range cands {
		if bytes.Contains(c.out, wantVer) {
			return c.path, c.id, true
		}
	}
	return "", clangStatIdentity{}, false
}

func discoverSiblingLLC(clangPath, realClangPath string, clangMajor int, isApple bool) (string, clangStatIdentity, bool) {
	if isApple || clangMajor < 16 || clangPath == "" {
		return "", clangStatIdentity{}, false
	}
	return selectSiblingLLCFromCandidates(probeSiblingLLCCandidates(clangPath, realClangPath), clangMajor, isApple)
}

func validateCachedLLC(rec clangProbeRecord) string {
	if !rec.LLCChecked || rec.LLCPath == "" {
		return ""
	}
	id, ok := statClangIdentity(rec.LLCPath)
	if !ok || id != rec.LLCStat {
		return ""
	}
	return rec.LLCPath
}

func cguHasAlwaysInline(cgu *lir.CGU) bool {
	if cgu == nil {
		return false
	}
	for _, fn := range cgu.Funcs {
		if fn != nil && fn.NumBlocks() > 0 && fn.Spec.HasAttr(lir.AttrAlwaysInline) {
			return true
		}
	}
	return false
}

func (b *Backend) canUseDirectLLC(cgu *lir.CGU, rt resolvedTarget, opts backend.Options) bool {
	if b == nil || b.llcPath == "" || len(b.extraArgs) > 0 {
		return false
	}
	if opts.OptLevel != backend.OptO0 || !opts.EmitObject || opts.EmitBitcode {
		return false
	}
	if opts.Race || opts.ASan || opts.MSan {
		return false
	}
	if pgo := strings.TrimSpace(opts.LLVMPGO); pgo != "" && pgo != "off" {
		return false
	}
	if rt.isWasm || rt.isEmbedded || strings.HasPrefix(strings.ToLower(rt.triple), "avr") {
		return false
	}
	if !rt.isMachO && !rt.isELF && !rt.isCOFF {
		return false
	}
	if cguHasAlwaysInline(cgu) {
		return false
	}
	return true
}

func extractCC1ValueFlag(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func extractCC1PrefixFlag(args []string, prefix string) string {
	for _, a := range args {
		if val, ok := strings.CutPrefix(a, prefix); ok {
			return val
		}
	}
	return ""
}

func buildLLCArgs(rt resolvedTarget, opts backend.Options, cc1 cc1Template, outPath string) ([]string, bool) {
	triple := ""
	if cc1.Valid {
		triple = extractCC1ValueFlag(cc1.Args, "-triple")
	}
	if triple == "" {
		if rt.isMachO || rt.isELF {
			// Mach-O requires clang's resolved SDK version triple (e.g.
			// arm64-apple-macosx27.0.0) and ELF requires clang's probed
			// default relocation model (e.g. -mrelocation-model pic on
			// PIE-by-default distros) so direct llc never silently falls
			// back to static relocation codegen.
			return nil, false
		}
		triple = rt.triple
	}
	if triple == "" {
		return nil, false
	}

	args := make([]string, 0, 14)
	args = append(args, "-O0", "-mtriple="+triple, "-filetype=obj")

	if rt.isELF {
		args = append(args, "-function-sections", "-data-sections")
	}

	reloc := ""
	if cc1.Valid {
		reloc = extractCC1ValueFlag(cc1.Args, "-mrelocation-model")
	}
	if reloc == "" {
		switch strings.ToLower(strings.TrimSpace(rt.relocModel)) {
		case "pic":
			reloc = "pic"
		case "static":
			reloc = "static"
		}
	}
	if rt.isELF && reloc == "" {
		return nil, false
	}
	switch reloc {
	case "pic", "static", "dynamic-no-pic", "ropi", "rwpi", "ropi-rwpi":
		args = append(args, "-relocation-model="+reloc)
	}

	if cm := strings.TrimSpace(rt.codeModel); cm != "" {
		args = append(args, "-code-model="+cm)
	}
	if abi := strings.TrimSpace(rt.targetABI); abi != "" {
		args = append(args, "-target-abi="+abi)
	}
	if cc1.Valid {
		switch tune := extractCC1PrefixFlag(cc1.Args, "-debugger-tuning="); tune {
		case "lldb", "gdb", "sce", "dbx":
			args = append(args, "-debugger-tune="+tune)
		}
	}
	if opts.DisableShrinkWrap {
		args = append(args, "-enable-shrink-wrap=false")
	}

	args = append(args, "-o", outPath, "-")
	return args, true
}

func (b *Backend) lookupLLCArgs(baseArgs []string, rt resolvedTarget, opts backend.Options, outPath string) ([]string, bool) {
	if b.llcPath == "" {
		return nil, false
	}
	var cc1 cc1Template
	probeOpts := opts
	probeOpts.DisableShrinkWrap = false
	if b.canUseDirectCC1(probeOpts) {
		probeBase := baseArgs
		if opts.DisableShrinkWrap {
			var err error
			probeBase, err = b.buildClangBaseArgs(rt, probeOpts)
			if err != nil {
				return nil, false
			}
		}
		if tmpl, ok := b.lookupOrProbeCC1WithSync(probeBase, false, false, true); ok && tmpl.Valid {
			cc1 = tmpl
		}
	}
	return buildLLCArgs(rt, opts, cc1, outPath)
}
