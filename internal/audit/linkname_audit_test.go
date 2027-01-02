package audit_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// allowedCGoExports lists C.-prefixed //go:linkname targets that resolve to a
// Go function exported with //export. A C. prefix turns the call into an
// opaque foreign call, so the stackless coroutine transform does not see the
// callee as may-suspend: a suspension inside the callee returns a coroutine
// frame pointer to the caller instead of the result. Only glue that can never
// suspend stacklessly may keep the C-symbol path; everything else must be a
// plain Go linkname (//go:linkname local symbol) or a direct Go call.
var allowedCGoExports = map[string]string{
	"vTaskDelay":                 "vendortask sleeps switch stacks through the stackful vendor callback path (rtVendorCallbackSuspend); the rtCgoCallbackSleep fallback busy-polls",
	"llgo_current_task":          "returns the current goroutine id (runtime.rtCurrentGoid); calls nothing",
	"llgo_osal_sig_hist_go_dump": "prints event counters; calls nothing",
}

var cFuncDefRe = regexp.MustCompile(`(?m)\b(\w+)\s*\([^;{}]*\)\s*\{`)

func exportDirectiveSymbols(fileText string) map[string]bool {
	syms := map[string]bool{}
	for _, line := range strings.Split(fileText, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "//export ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 2 {
			syms[fields[1]] = true
		}
	}
	return syms
}

func linknameDirectives(fileText string) [][2]string {
	var out [][2]string
	for _, line := range strings.Split(fileText, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "//go:linkname ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 3 {
			out = append(out, [2]string{fields[1], fields[2]})
		}
	}
	return out
}

// TestLinknameTargetMatchesDefinition verifies that //go:linkname targets use
// the right calling convention for what they resolve to:
//   - "C.sym" targets must be C symbols; if sym is a Go //export function the
//     call bypasses the stackless coroutine resume chain.
//   - bare "sym" targets must resolve to a Go symbol; a C function defined in
//     the repo needs the C. prefix.
func TestLinknameTargetMatchesDefinition(t *testing.T) {
	repoRoot := findAuditRepoRoot(t)
	goExports := map[string]string{} // symbol -> rel file (//export defined in Go)
	cDefs := map[string]string{}     // symbol -> rel file (defined in C/asm)

	var goFiles, cFiles []string
	err := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "testdata" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(repoRoot, path)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		switch {
		case strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go"):
			goFiles = append(goFiles, rel)
		case strings.HasSuffix(rel, ".c"), strings.HasSuffix(rel, ".cc"),
			strings.HasSuffix(rel, ".cpp"), strings.HasSuffix(rel, ".S"), strings.HasSuffix(rel, ".s"):
			cFiles = append(cFiles, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}

	goSources := make(map[string]string, len(goFiles))
	for _, rel := range goFiles {
		src, rerr := os.ReadFile(filepath.Join(repoRoot, rel))
		if rerr != nil {
			t.Fatalf("read %s: %v", rel, rerr)
		}
		goSources[rel] = string(src)
		for sym := range exportDirectiveSymbols(string(src)) {
			if _, dup := goExports[sym]; !dup {
				goExports[sym] = rel
			}
		}
	}
	for _, rel := range cFiles {
		src, rerr := os.ReadFile(filepath.Join(repoRoot, rel))
		if rerr != nil {
			t.Fatalf("read %s: %v", rel, rerr)
		}
		for _, m := range cFuncDefRe.FindAllStringSubmatch(string(src), -1) {
			if _, dup := cDefs[m[1]]; !dup {
				cDefs[m[1]] = rel
			}
		}
	}

	usedAllow := map[string]bool{}
	var violations []string
	for rel, src := range goSources {
		for _, ln := range linknameDirectives(src) {
			target := ln[1]
			if strings.HasPrefix(target, "C.") {
				sym := target[2:]
				if _, ok := allowedCGoExports[sym]; ok {
					usedAllow[sym] = true
					continue
				}
				if where, ok := goExports[sym]; ok {
					if cDef, isC := cDefs[sym]; isC {
						violations = append(violations, rel+": linkname "+ln[0]+" "+target+" resolves to both Go //export ("+where+") and C ("+cDef+")")
						continue
					}
					violations = append(violations, rel+": linkname "+ln[0]+" "+target+" targets Go //export function in "+where+"; drop the C. prefix so the call is coroutine-aware")
				}
				continue
			}
			if strings.ContainsAny(target, "./") {
				continue // package-qualified Go symbol path
			}
			if _, isGo := goExports[target]; isGo {
				continue
			}
			if where, isC := cDefs[target]; isC {
				violations = append(violations, rel+": linkname "+ln[0]+" "+target+" targets C function in "+where+"; use the C. prefix")
			}
		}
	}

	// Enforce stale-allowlist hygiene so fixed entries are removed promptly.
	for sym := range allowedCGoExports {
		if !usedAllow[sym] {
			violations = append(violations, "stale allowlist entry: "+sym)
		}
	}

	slices.Sort(violations)
	if len(violations) > 0 {
		t.Fatalf("linkname audit violations (%d):\n  %s", len(violations), strings.Join(violations, "\n  "))
	}
}
