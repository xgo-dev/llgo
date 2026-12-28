package cgo

import (
	"context"
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
)

func validateInlinePkgConfigArgs(args []string, span diag.Span, bag *diag.Bag) ([]string, bool) {
	var safeFlags, safePkgs []string
	afterSep := false
	for _, a := range args {
		if a == "" {
			continue
		}
		if a == "--" && !afterSep {
			afterSep = true
			continue
		}
		if !afterSep && strings.HasPrefix(a, "-") {
			if !isSafeInlinePkgConfigFlag(a) {
				bag.Add(diag.Diagnostic{
					Code: "LLGO0150", Severity: diag.SeverityError,
					Span:    span,
					Message: fmt.Sprintf("disallowed ${pkg-config ...} flag %q", a),
				})
				return nil, false
			}
			safeFlags = append(safeFlags, a)
			continue
		}
		if !isSafePkgConfigName(a) {
			bag.Add(diag.Diagnostic{
				Code: "LLGO0150", Severity: diag.SeverityError,
				Span:    span,
				Message: fmt.Sprintf("invalid ${pkg-config ...} package name %q", a),
			})
			return nil, false
		}
		safePkgs = append(safePkgs, a)
	}
	if len(safePkgs) == 0 {
		bag.Add(diag.Diagnostic{
			Code: "LLGO0150", Severity: diag.SeverityError,
			Span:    span,
			Message: "empty package list in ${pkg-config ...} expansion",
		})
		return nil, false
	}
	out := make([]string, 0, len(safeFlags)+len(safePkgs)+1)
	out = append(out, safeFlags...)
	out = append(out, "--")
	out = append(out, safePkgs...)
	return out, true
}

func isSafeInlinePkgConfigFlag(flag string) bool {
	if isSafePkgConfigFlag(flag) {
		return true
	}
	switch flag {
	case "--cflags", "--libs", "--cflags-only-I", "--cflags-only-other",
		"--libs-only-L", "--libs-only-l", "--libs-only-other":
		return true
	}
	return false
}

func resolvePkgConfigList(ctx context.Context, resolver FlagToolResolver, raw []sourcedFlag, srcDir string, cppflagsOut, ldflagsOut *[]sourcedFlag, bag *diag.Bag) {
	var pcFlags, pcPkgs []string
	var firstSpan diag.Span
	seen := make(map[string]bool)
	for _, sf := range raw {
		tok := strings.TrimSpace(sf.tok)
		if tok == "" {
			continue
		}
		if !firstSpan.IsValid() && sf.span.IsValid() {
			firstSpan = sf.span
		}
		if strings.HasPrefix(tok, "-") {
			if !isSafePkgConfigFlag(tok) {
				bag.Add(diag.Diagnostic{Code: "LLGO0150", Severity: diag.SeverityError, Span: sf.span, Message: fmt.Sprintf("disallowed #cgo pkg-config flag %q", tok)})
				continue
			}
			pcFlags = append(pcFlags, tok)
			continue
		}
		if !isSafePkgConfigName(tok) {
			bag.Add(diag.Diagnostic{Code: "LLGO0150", Severity: diag.SeverityError, Span: sf.span, Message: fmt.Sprintf("invalid #cgo pkg-config package name %q", tok)})
			continue
		}
		if !seen[tok] {
			seen[tok] = true
			pcPkgs = append(pcPkgs, tok)
		}
	}
	if len(pcPkgs) == 0 {
		return
	}
	runMode := func(mode string, dst *[]sourcedFlag) {
		args := append(append(append([]string{mode}, pcFlags...), "--"), pcPkgs...)
		out, err := resolver.PkgConfig(ctx, args)
		if err != nil {
			bag.Add(diag.Diagnostic{Code: "LLGO0152", Severity: diag.SeverityError, Span: firstSpan, Message: fmt.Sprintf("#cgo pkg-config %s failed: %v", mode, err)})
			return
		}
		for _, f := range out {
			*dst = append(*dst, sourcedFlag{tok: strings.ReplaceAll(f, "${SRCDIR}", srcDir), span: firstSpan})
		}
	}
	runMode("--cflags", cppflagsOut)
	runMode("--libs", ldflagsOut)
}

func resolveLLVMConfigReq(ctx context.Context, resolver FlagToolResolver, req directive.LLVMConfigReq, isWin bool, span diag.Span, cflags, cppflags, cxxflags, fflags, ldflags *[]sourcedFlag, bag *diag.Bag) {
	addErr := func(label string, err error) {
		bag.Add(diag.Diagnostic{Code: "LLGO0153", Severity: diag.SeverityError, Span: span, Message: fmt.Sprintf("#cgo %s failed: %v", label, err)})
	}
	if req.FlagKind == "llvm-config" {
		if out, err := resolver.LLVMConfig(ctx, []string{"--cppflags"}); err != nil {
			addErr("llvm-config --cppflags", err)
		} else {
			appendSourcedFlags(cppflags, out, span)
		}
		if out, err := resolver.LLVMConfig(ctx, []string{"--cxxflags"}); err != nil {
			addErr("llvm-config --cxxflags", err)
		} else {
			appendSourcedFlags(cxxflags, out, span)
		}
		ldArgs := []string{"--ldflags"}
		if req.LinkMode != "" {
			ldArgs = append(ldArgs, req.LinkMode)
		}
		ldArgs = append(append(ldArgs, "--libs"), req.Args...)
		ldArgs = append(ldArgs, "--system-libs")
		if out, err := resolver.LLVMConfig(ctx, ldArgs); err != nil {
			addErr("llvm-config "+strings.Join(ldArgs, " "), err)
		} else {
			appendSourcedFlags(ldflags, normalizeWinLD(out, isWin), span)
		}
		return
	}
	out, err := resolver.LLVMConfig(ctx, req.Args)
	if err != nil {
		addErr(req.FlagKind+" llvm-config", err)
		return
	}
	switch req.FlagKind {
	case "CFLAGS":
		appendSourcedFlags(cflags, out, span)
	case "CPPFLAGS":
		appendSourcedFlags(cppflags, out, span)
	case "CXXFLAGS":
		appendSourcedFlags(cxxflags, out, span)
	case "FFLAGS":
		appendSourcedFlags(fflags, out, span)
	case "LDFLAGS":
		appendSourcedFlags(ldflags, normalizeWinLD(out, isWin), span)
	}
}

func normalizeWinLD(flags []string, isWin bool) []string {
	if !isWin {
		return flags
	}
	out := make([]string, len(flags))
	for i, f := range flags {
		if rest, ok := strings.CutPrefix(f, "/LIBPATH:"); ok {
			out[i] = "-LIBPATH:" + rest
		} else {
			out[i] = f
		}
	}
	return out
}

func unwrapPkgConfigExpansion(tok string) (string, bool) {
	if !strings.HasPrefix(tok, "${") || !strings.HasSuffix(tok, "}") {
		return "", false
	}
	inner := strings.TrimSpace(tok[2 : len(tok)-1])
	rest, ok := strings.CutPrefix(inner, "pkg-config")
	if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
		return "", false
	}
	return strings.TrimSpace(rest), true
}

func isSafePkgConfigFlag(flag string) bool {
	if strings.ContainsAny(flag, "\x00\r\n;|`$") {
		return false
	}
	switch flag {
	case "--static", "--msvc-syntax", "--silence-errors", "--errors-to-stdout":
		return true
	}
	return strings.HasPrefix(flag, "--define-variable=")
}

func isSafePkgConfigName(name string) bool {
	if name == "" || name[0] == '-' || name[0] == '@' {
		return false
	}
	for i := range len(name) {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			strings.IndexByte("_-.+/=<>", c) >= 0
		if !ok {
			return false
		}
	}
	return true
}

type flagItem struct {
	first, second string
	paired        bool
	span          diag.Span
}

var (
	pairedFlags = map[string]bool{
		"-I": true, "-L": true, "-F": true, "-isystem": true, "-iquote": true,
		"-isysroot": true, "-include": true, "-framework": true, "-weak_framework": true,
		"-rpath": true, "-x": true, "-target": true, "-D": true, "-U": true, "-u": true,
	}
	orderBracketLD = map[string]bool{
		"-Wl,--start-group": true, "-Wl,--end-group": true, "-Wl,-(": true, "-Wl,-)": true,
		"-Wl,-Bstatic": true, "-Wl,-Bdynamic": true, "-Wl,--push-state": true, "-Wl,--pop-state": true,
		"-Wl,--whole-archive": true, "-Wl,--no-whole-archive": true,
	}
	safeCompilerExact = map[string]bool{
		"-pthread": true, "-pedantic": true, "-pedantic-errors": true, "-pipe": true, "-ansi": true,
		"-nostdinc": true, "-nostdinc++": true, "-g": true, "-w": true, "-v": true, "-c": true,
		"-O": true, "-W": true, "-fPIC": true, "-fpic": true, "-fPIE": true, "-fpie": true,
		"-fno-common": true, "-fcommon": true, "-fno-omit-frame-pointer": true, "-fomit-frame-pointer": true,
		"-fexceptions": true, "-fno-exceptions": true, "-frtti": true, "-fno-rtti": true,
		"-fno-strict-aliasing": true, "-fstrict-aliasing": true, "-fwrapv": true,
		"-funwind-tables": true, "-fasynchronous-unwind-tables": true, "-fno-asynchronous-unwind-tables": true,
		"-fstack-protector": true, "-fstack-protector-strong": true, "-fstack-protector-all": true,
		"-fno-stack-protector": true, "-ffast-math": true, "-fno-math-errno": true,
		"-fsigned-char": true, "-funsigned-char": true, "-fblocks": true, "-fobjc-arc": true,
	}
	safeCompilerPaired = map[string]bool{
		"-I": true, "-F": true, "-isystem": true, "-iquote": true, "-isysroot": true,
		"-include": true, "-framework": true, "-x": true, "-target": true, "-D": true, "-U": true,
	}
	safeLDExact = map[string]bool{
		"-pthread": true, "-static": true, "-shared": true, "-rdynamic": true, "-s": true,
		"-w": true, "-g": true, "-pie": true, "-no-pie": true, "-nostdlib": true,
		"-nodefaultlibs": true, "-nolibc": true, "-all_load": true, "-ObjC": true, "-dead_strip": true,
	}
	safeLDPaired = map[string]bool{
		"-L": true, "-l": true, "-F": true, "-framework": true, "-weak_framework": true,
		"-rpath": true, "-isysroot": true, "-u": true, "-target": true,
	}
	forbiddenFlagPrefixes = []string{
		"-fplugin", "-wrapper", "-specs=", "--specs=", "-B",
		"-Xclang", "-mllvm", "--plugin", "-Wl,--plugin", "-Wl,-plugin",
		"-Wl,@", "-fsanitize-blacklist", "-fprofile-instr-use",
	}
	safeCompilerPrefixes = []string{
		"-I", "-D", "-U", "-F", "-O", "-g", "-W", "-std=", "-m", "--target=",
		"-isystem", "-iquote", "-isysroot", "-fvisibility=",
		"-fmacro-prefix-map=", "-ffile-prefix-map=", "-fdebug-prefix-map=", "-stdlib=",
	}
	safeLDPrefixes = []string{"-l", "-L", "-F", "-O", "-g", "-m", "--target=", "-LIBPATH:", "-libpath:"}
)

func finalizeFlagList(kind string, raw []sourcedFlag, isLD, allowUnsafe bool, bag *diag.Bag) []string {
	if len(raw) == 0 {
		return nil
	}
	var items []flagItem
	for i := 0; i < len(raw); i++ {
		tok := raw[i].tok
		if tok == "" {
			continue
		}
		if (pairedFlags[tok] || (isLD && tok == "-l")) && i+1 < len(raw) {
			items = append(items, flagItem{first: tok, second: raw[i+1].tok, paired: true, span: raw[i].span})
			i++
		} else {
			items = append(items, flagItem{first: tok, span: raw[i].span})
		}
	}

	seen := make(map[string]bool, len(items))
	var out []string
	for _, it := range items {
		if !allowUnsafe {
			if err := validateFlagItem(it, isLD); err != nil {
				bag.Add(diag.Diagnostic{Code: "LLGO0150", Severity: diag.SeverityError, Span: it.span, Message: fmt.Sprintf("invalid #cgo %s flag: %v", kind, err)})
				continue
			}
		}
		if !it.paired && isLD && orderBracketLD[it.first] {
			out = append(out, it.first)
			continue
		}
		key := it.first
		if it.paired {
			key += "\x00" + it.second
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, it.first)
		if it.paired {
			out = append(out, it.second)
		}
	}
	return out
}

func hasDisallowedShell(s string) bool {
	return strings.ContainsAny(s, "\x00\r\n;|`") || strings.Contains(s, "$(") || strings.Contains(s, "&&") || strings.Contains(s, "||")
}

func hasBothQuotes(s string) bool {
	return strings.ContainsRune(s, '\'') && strings.ContainsRune(s, '"')
}

func hasWhitespaceOrQuote(s string) bool {
	return strings.ContainsAny(s, " \t'\"")
}

func hasPathSmuggling(s string) bool {
	if strings.ContainsAny(s, "'\"") {
		return true
	}
	for i := 0; i < len(s)-1; i++ {
		if (s[i] == ' ' || s[i] == '\t') && (s[i+1] == '-' || s[i+1] == '@') {
			return true
		}
	}
	return false
}

func isValidDefineArg(arg string) bool {
	if arg == "" || hasBothQuotes(arg) {
		return false
	}
	name, _, _ := strings.Cut(arg, "=")
	return name != "" && !hasWhitespaceOrQuote(name)
}

func isPathPrefixedFlag(f string) bool {
	for _, p := range []string{"-I", "-L", "-F", "-isystem", "-iquote", "-isysroot", "-LIBPATH:", "-libpath:",
		"-fmacro-prefix-map=", "-ffile-prefix-map=", "-fdebug-prefix-map="} {
		if strings.HasPrefix(f, p) && len(f) > len(p) {
			return true
		}
	}
	return false
}

func validateFlagItem(it flagItem, isLD bool) error {
	if hasDisallowedShell(it.first) || hasBothQuotes(it.first) {
		return fmt.Errorf("disallowed characters in %q", it.first)
	}
	if it.paired {
		if hasDisallowedShell(it.second) || hasBothQuotes(it.second) {
			return fmt.Errorf("disallowed characters in argument %q of %q", it.second, it.first)
		}
		if strings.HasPrefix(it.second, "@") {
			return fmt.Errorf("response file %q is disallowed", it.second)
		}
		if it.first == "-D" {
			if !isValidDefineArg(it.second) {
				return fmt.Errorf("invalid macro definition %q", it.second)
			}
		} else if it.first == "-l" || it.first == "-U" || it.first == "-u" || it.first == "-framework" || it.first == "-weak_framework" || it.first == "-x" || it.first == "-target" {
			if hasWhitespaceOrQuote(it.second) {
				return fmt.Errorf("disallowed whitespace or quote in argument %q of %q", it.second, it.first)
			}
		} else if hasPathSmuggling(it.second) {
			return fmt.Errorf("disallowed flag smuggling in path argument %q of %q", it.second, it.first)
		}
	}
	f := it.first
	if strings.HasPrefix(f, "@") {
		return fmt.Errorf("response file %q is disallowed", f)
	}
	for _, bad := range forbiddenFlagPrefixes {
		if f == bad || strings.HasPrefix(f, bad) {
			return fmt.Errorf("unsafe flag %q is disallowed", f)
		}
	}
	if !it.paired {
		switch {
		case !isLD && strings.HasPrefix(f, "-D") && len(f) > 2:
			if !isValidDefineArg(f[2:]) {
				return fmt.Errorf("invalid macro definition %q", f)
			}
		case isPathPrefixedFlag(f):
			if hasPathSmuggling(f) {
				return fmt.Errorf("disallowed flag smuggling in path flag %q", f)
			}
		case isLD && !strings.HasPrefix(f, "-"):
			if hasPathSmuggling(f) {
				return fmt.Errorf("disallowed flag smuggling in library path %q", f)
			}
		default:
			if hasWhitespaceOrQuote(f) {
				return fmt.Errorf("disallowed whitespace or quote in flag %q", f)
			}
		}
	}
	if isLD {
		if it.paired {
			if safeLDPaired[f] {
				return nil
			}
			return fmt.Errorf("unsupported paired linker flag %q", f)
		}
		if safeLDExact[f] || hasPrefixWithArg(f, safeLDPrefixes) {
			return nil
		}
		if strings.HasPrefix(f, "-Wl,") {
			for _, p := range strings.Split(f[4:], ",") {
				if strings.HasPrefix(p, "@") || strings.HasPrefix(p, "--plugin") || strings.HasPrefix(p, "-plugin") ||
					strings.HasPrefix(p, "--dynamic-linker") || strings.HasPrefix(p, "-dynamic-linker") {
					return fmt.Errorf("disallowed linker passthrough %q", f)
				}
			}
			return nil
		}
		if !strings.HasPrefix(f, "-") {
			low := strings.ToLower(f)
			for _, ext := range []string{".a", ".so", ".dylib", ".lib", ".o", ".obj", ".dll"} {
				if strings.HasSuffix(low, ext) || strings.Contains(low, ".so.") {
					return nil
				}
			}
		}
		return fmt.Errorf("disallowed linker flag %q", f)
	}
	// Driver passthrough prefixes (-Wl,, -Wp,, -Wa,) must never pass via the
	// generic -W warning prefix in compiler flags.
	if strings.HasPrefix(f, "-Wl,") || strings.HasPrefix(f, "-Wp,") || strings.HasPrefix(f, "-Wa,") {
		return fmt.Errorf("driver passthrough flag %q is disallowed in compiler flags", f)
	}
	if it.paired {
		if safeCompilerPaired[f] {
			return nil
		}
		return fmt.Errorf("unsupported paired compiler flag %q", f)
	}
	if safeCompilerExact[f] || hasPrefixWithArg(f, safeCompilerPrefixes) {
		return nil
	}
	return fmt.Errorf("disallowed compiler flag %q", f)
}

func hasPrefixWithArg(f string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(f, p) && len(f) > len(p) {
			return true
		}
	}
	return false
}

func dedupSingleTokens(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
