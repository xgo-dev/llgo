package linker

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

func collectScriptPathsFromFlags(flags []string) []string {
	var scripts []string
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		switch {
		case (f == "-T" || f == "--script") && i+1 < len(flags):
			scripts = append(scripts, flags[i+1])
			i++
		case strings.HasPrefix(f, "-T") && len(f) > 2:
			scripts = append(scripts, f[2:])
		case strings.HasPrefix(f, "--script="):
			scripts = append(scripts, strings.TrimPrefix(f, "--script="))
		}
	}
	return scripts
}

func flagsHaveDefsym(flags []string, sym string) bool {
	eqPrefix := "--defsym=" + sym + "="
	valPrefix := sym + "="
	for i := 0; i < len(flags); i++ {
		raw := strings.TrimSpace(flags[i])
		if raw == "--defsym" && i+1 < len(flags) {
			if strings.HasPrefix(strings.TrimSpace(flags[i+1]), valPrefix) {
				return true
			}
			i++
			continue
		}
		if strings.HasPrefix(raw, eqPrefix) {
			return true
		}
		if strings.HasPrefix(raw, "-Wl,") {
			parts := strings.Split(strings.TrimPrefix(raw, "-Wl,"), ",")
			for j := 0; j < len(parts); j++ {
				p := strings.TrimSpace(parts[j])
				if strings.HasPrefix(p, eqPrefix) {
					return true
				}
				if p == "--defsym" && j+1 < len(parts) && strings.HasPrefix(strings.TrimSpace(parts[j+1]), valPrefix) {
					return true
				}
			}
		}
	}
	return false
}

func hasDefsymFlag(cfg Config, sym string) bool {
	if cfg.Target != nil && flagsHaveDefsym(cfg.Target.LDFlags, sym) {
		return true
	}
	return flagsHaveDefsym(cfg.ExtraFlags, sym) || flagsHaveDefsym(cfg.ExtLDFlags, sym)
}

func isLinkerIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') || b == '_' || b == '.' || b == '$'
}

func stripLinkerScriptComments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	for i := 0; i < len(src); {
		if i+1 < len(src) && src[i] == '/' && src[i+1] == '*' {
			i += 2
			for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
				i++
			}
			if i+1 < len(src) {
				i += 2
			} else {
				i = len(src)
			}
			b.WriteByte(' ')
			continue
		}
		if i+1 < len(src) && src[i] == '/' && src[i+1] == '/' {
			i += 2
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		b.WriteByte(src[i])
		i++
	}
	return b.String()
}

func scriptSymRefAndDef(clean, sym string) (referenced, defined bool) {
	if sym == "" {
		return false, false
	}
	for pos := 0; pos < len(clean); {
		idx := strings.Index(clean[pos:], sym)
		if idx < 0 {
			break
		}
		start := pos + idx
		end := start + len(sym)
		pos = end
		if start > 0 && isLinkerIdentByte(clean[start-1]) {
			continue
		}
		if end < len(clean) && isLinkerIdentByte(clean[end]) {
			continue
		}
		referenced = true
		rest := strings.TrimSpace(clean[end:])
		if !strings.HasPrefix(rest, "=") || strings.HasPrefix(rest, "==") {
			continue
		}
		// Match top-level / block-level `sym = ...` and `PROVIDE(sym = ...)` /
		// `PROVIDE_HIDDEN(sym = ...)` anywhere on a line.
		before := strings.TrimRight(clean[:start], " \t\r\n")
		if before == "" {
			return true, true
		}
		last := before[len(before)-1]
		if last == ';' || last == '{' || last == '}' {
			return true, true
		}
		if last == '(' {
			kw := strings.TrimRight(before[:len(before)-1], " \t\r\n")
			if strings.HasSuffix(kw, "PROVIDE") || strings.HasSuffix(kw, "PROVIDE_HIDDEN") {
				return true, true
			}
		}
	}
	return referenced, false
}

func extractLinkerScriptIncludes(clean string) []string {
	var out []string
	for _, rawLine := range strings.Split(clean, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "INCLUDE") {
			continue
		}
		rest := line[len("INCLUDE"):]
		if len(rest) == 0 || (rest[0] != ' ' && rest[0] != '\t' && rest[0] != '"') {
			continue
		}
		rest = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), ";"))
		if len(rest) >= 2 && rest[0] == '"' {
			if end := strings.IndexByte(rest[1:], '"'); end > 0 {
				out = append(out, rest[1:1+end])
			}
			continue
		}
		if fields := strings.Fields(rest); len(fields) > 0 {
			out = append(out, strings.TrimSuffix(fields[0], ";"))
		}
	}
	return out
}

func effectiveScriptLLGORoot(spec *target.Spec) string {
	if root := strings.TrimSpace(spec.RootDir()); root != "" {
		return root
	}
	return target.ResolveLLGORoot()
}

func scriptNeedsSymbol(scripts []string, workDir, llgoRoot, sym string) bool {
	referenced := false
	visited := make(map[string]bool)
	queue := append([]string(nil), scripts...)
	for head := 0; head < len(queue); head++ {
		readPath := resolveEmbeddedScriptPathWithRoot(queue[head], workDir, llgoRoot)
		if !filepath.IsAbs(readPath) && workDir != "" {
			readPath = filepath.Join(workDir, readPath)
		}
		cleanPath := filepath.Clean(readPath)
		if visited[cleanPath] {
			continue
		}
		visited[cleanPath] = true
		raw, err := os.ReadFile(cleanPath)
		if err != nil {
			continue
		}
		clean := stripLinkerScriptComments(string(raw))
		ref, def := scriptSymRefAndDef(clean, sym)
		if def {
			return false
		}
		if ref {
			referenced = true
		}
		for _, inc := range extractLinkerScriptIncludes(clean) {
			queue = append(queue, inc)
		}
	}
	return referenced
}

func appendEmbeddedScriptSearchDirs(args []string, scripts []string, llgoRoot string) []string {
	if len(scripts) == 0 {
		return args
	}
	root := strings.TrimSpace(llgoRoot)
	if root == "" {
		root = target.ResolveLLGORoot()
	}
	if root == "" {
		return args
	}
	cleanRoot := filepath.Clean(root)
	prefix := cleanRoot + string(filepath.Separator)
	for _, s := range scripts {
		if strings.HasPrefix(filepath.Clean(s), prefix) {
			return append(args, "-L", cleanRoot)
		}
	}
	return args
}

func appendEmbeddedScriptDefaults(args []string, cfg Config, scripts []string, ldFlag func(string) string) []string {
	if len(scripts) == 0 || cfg.Target == nil {
		return args
	}
	llgoRoot := effectiveScriptLLGORoot(cfg.Target)
	if cfg.Target.DefaultStackSize > 0 && !hasDefsymFlag(cfg, "_stack_size") && scriptNeedsSymbol(scripts, cfg.WorkDir, llgoRoot, "_stack_size") {
		args = append(args, ldFlag(fmt.Sprintf("--defsym=_stack_size=%d", cfg.Target.DefaultStackSize)))
	}
	if !hasDefsymFlag(cfg, "_bootloader_size") && scriptNeedsSymbol(scripts, cfg.WorkDir, llgoRoot, "_bootloader_size") {
		args = append(args, ldFlag("--defsym=_bootloader_size=0"))
	}
	return args
}

func resolveEmbeddedScriptPath(script, workDir string) string {
	return resolveEmbeddedScriptPathWithRoot(script, workDir, "")
}

func resolveEmbeddedScriptPathWithRoot(script, workDir, llgoRoot string) string {
	script = strings.TrimSpace(script)
	if script == "" || filepath.IsAbs(script) {
		return script
	}
	local := script
	if workDir != "" {
		local = filepath.Join(workDir, script)
	}
	if _, err := os.Stat(local); err == nil {
		return script
	}
	root := strings.TrimSpace(llgoRoot)
	if root == "" {
		root = target.ResolveLLGORoot()
	}
	if root != "" {
		cand := filepath.Join(root, script)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return script
}

func resolveTargetLDFlagScripts(flags []string, workDir, llgoRoot string) []string {
	if len(flags) == 0 {
		return flags
	}
	var out []string
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		switch {
		case (f == "-T" || f == "--script") && i+1 < len(flags):
			resolved := resolveEmbeddedScriptPathWithRoot(flags[i+1], workDir, llgoRoot)
			if resolved != flags[i+1] {
				if out == nil {
					out = slices.Clone(flags)
				}
				out[i+1] = resolved
			}
			i++
		case strings.HasPrefix(f, "-T") && len(f) > 2:
			raw := f[2:]
			if resolved := resolveEmbeddedScriptPathWithRoot(raw, workDir, llgoRoot); resolved != raw {
				if out == nil {
					out = slices.Clone(flags)
				}
				out[i] = "-T" + resolved
			}
		case strings.HasPrefix(f, "--script="):
			raw := strings.TrimPrefix(f, "--script=")
			if resolved := resolveEmbeddedScriptPathWithRoot(raw, workDir, llgoRoot); resolved != raw {
				if out == nil {
					out = slices.Clone(flags)
				}
				out[i] = "--script=" + resolved
			}
		}
	}
	if out != nil {
		return out
	}
	return flags
}
