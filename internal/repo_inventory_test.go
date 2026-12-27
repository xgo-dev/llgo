package arch_test

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

type inventoryGapEntry struct {
	id     string
	reason string
}

type inventoryCheckResult struct {
	id     string
	passed bool
	detail string
}

func enforceInventoryRatchet(t *testing.T, surface string, checks []inventoryCheckResult, gaps []inventoryGapEntry) {
	t.Helper()
	gapReason := make(map[string]string, len(gaps))
	var violations []string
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
	}
	seen := make(map[string]bool, len(checks))
	passed, tracked := 0, 0
	for _, c := range checks {
		if seen[c.id] {
			violations = append(violations, fmt.Sprintf("[%s] duplicate-check: %s", surface, c.id))
			continue
		}
		seen[c.id] = true
		if reason, isGap := gapReason[c.id]; isGap {
			if c.passed {
				violations = append(violations, fmt.Sprintf("[%s] unexpected-pass: %s (remove from gap manifest; old reason: %s)", surface, c.id, reason))
			} else {
				tracked++
			}
			continue
		}
		if c.passed {
			passed++
		} else {
			violations = append(violations, fmt.Sprintf("[%s] unexpected-fail: %s (%s)", surface, c.id, c.detail))
		}
	}
	for _, g := range gaps {
		id := strings.TrimSpace(g.id)
		if id != "" && !seen[id] {
			violations = append(violations, fmt.Sprintf("[%s] stale-gap: %s (never evaluated; reason: %s)", surface, id, g.reason))
		}
	}
	t.Logf("[%s] %d / %d passed, %d tracked gaps", surface, passed, len(checks), tracked)
	for _, v := range violations {
		t.Error(v)
	}
}

type gorootYAMLEntry struct {
	section   string
	version   string
	platform  string
	directive string
	caseName  string
	timeout   string
	reason    string
	line      int
}

func parseGorootYAMLFile(path string) ([]gorootYAMLEntry, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var entries []gorootYAMLEntry
	var curSection string
	var cur *gorootYAMLEntry

	flush := func() {
		if cur != nil {
			entries = append(entries, *cur)
			cur = nil
		}
	}
	applyKV := func(e *gorootYAMLEntry, kv string) {
		k, v, ok := strings.Cut(kv, ":")
		if !ok {
			return
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch k {
		case "version":
			e.version = v
		case "platform":
			e.platform = v
		case "directive":
			e.directive = v
		case "case":
			e.caseName = v
		case "timeout":
			e.timeout = v
		case "reason":
			e.reason = v
		}
	}

	for idx, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		lineNo := idx + 1
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") && strings.HasSuffix(trimmed, ":") {
			flush()
			curSection = strings.TrimSuffix(trimmed, ":")
			continue
		}
		if strings.HasPrefix(trimmed, "- ") {
			flush()
			cur = &gorootYAMLEntry{section: curSection, line: lineNo}
			applyKV(cur, strings.TrimSpace(strings.TrimPrefix(trimmed, "- ")))
			continue
		}
		if cur != nil {
			applyKV(cur, trimmed)
		}
	}
	flush()
	return entries, nil
}

func discoverTestPkgsUnder(testDir, sub string) ([]string, error) {
	base := filepath.Join(testDir, filepath.FromSlash(sub))
	found := make(map[string]bool)
	err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != base && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		rel, rerr := filepath.Rel(testDir, filepath.Dir(path))
		if rerr != nil {
			return rerr
		}
		found["./"+filepath.ToSlash(rel)] = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(found))
	for p := range found {
		out = append(out, p)
	}
	slices.Sort(out)
	return out, nil
}

var reCIScriptPkg = regexp.MustCompile(`\./[a-zA-Z0-9_./-]+`)

func parseCIStdExclusions(scriptPath string) (common []string, winOnly []string, err error) {
	raw, err := os.ReadFile(scriptPath)
	if err != nil {
		return nil, nil, err
	}
	text := string(raw)
	fnStart := strings.Index(text, "is_excluded_pkg()")
	if fnStart < 0 {
		return nil, nil, fmt.Errorf("is_excluded_pkg() missing in %s", scriptPath)
	}
	fnEnd := strings.Index(text[fnStart:], "\n}\n")
	if fnEnd < 0 {
		return nil, nil, fmt.Errorf("end of is_excluded_pkg() missing in %s", scriptPath)
	}
	inWin := false
	for _, line := range strings.Split(text[fnStart:fnStart+fnEnd], "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "#") {
			continue
		}
		if strings.Contains(t, `MODE" == "windows"`) {
			inWin = true
			continue
		}
		for _, m := range reCIScriptPkg.FindAllString(t, -1) {
			if inWin {
				winOnly = append(winOnly, m)
			} else {
				common = append(common, m)
			}
		}
	}
	slices.Sort(common)
	slices.Sort(winOnly)
	return slices.Compact(common), slices.Compact(winOnly), nil
}

// repoInventoryGapManifest tracks test suites currently excluded or deferred on
// dev. Re-enabling any suite triggers unexpected-pass to lock it green.
var repoInventoryGapManifest = []inventoryGapEntry{
	{id: "ci_std_enabled:./std/runtime/abicall", reason: "excluded in chore/ci_compat_std.sh: uses retired legacy LLGoFiles directive (LLGO0105)"},
	{id: "ci_std_enabled:./std/simd", reason: "excluded in chore/ci_compat_std.sh: gated on GOEXPERIMENT=simd and portable simd Midway"},
	{id: "ci_std_enabled:./go", reason: "excluded in chore/ci_compat_std.sh: builds cleanly; remaining runtime failures in caller/traceback/stack-all, escape-alloc, defer/recover/rangefunc, reflect empty-field/hosttail, nointerface, init-order, and uintptrescapes tests"},
	{id: "ci_std_enabled:./go/escape", reason: "excluded in chore/ci_compat_std.sh: uses retired public builtin link target llgo.noescape (LLGO0106)"},
	{id: "ci_std_enabled_windows:./std/runtime/pprof", reason: "excluded on windows in chore/ci_compat_std.sh: links C.llgo_cpu_profile_test_fault_recovery"},
	{id: "ci_suite_enabled:test/cgo_root", reason: "deferred in chore/ci_compat_extras.sh: narrow.go unresolved C.narrow_s8 and legacy LLGoFiles testdata"},
	{id: "ci_suite_enabled:test/std/simd", reason: "excluded in chore/ci_compat_std.sh without GOEXPERIMENT=simd (runs under GOEXPERIMENT=simd in chore/ci_compat_extras.sh)"},
}

func TestRepoSuiteInventoryRatchet(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	testDir := filepath.Join(root, "test")

	var checks []inventoryCheckResult

	// 1. Verify test/goroot/xfail.yaml and test/goroot/notapplicable.yaml integrity and disjointness.
	xfailEntries, err := parseGorootYAMLFile(filepath.Join(testDir, "goroot", "xfail.yaml"))
	if err != nil {
		t.Fatalf("parse xfail.yaml: %v", err)
	}
	naEntries, err := parseGorootYAMLFile(filepath.Join(testDir, "goroot", "notapplicable.yaml"))
	if err != nil {
		t.Fatalf("parse notapplicable.yaml: %v", err)
	}

	var yamlIssues, overlapIssues []string
	naKeys := make(map[string]int, len(naEntries))
	for _, e := range naEntries {
		if e.section != "not_applicable" {
			continue
		}
		if e.directive == "" || e.caseName == "" || e.reason == "" {
			yamlIssues = append(yamlIssues, fmt.Sprintf("notapplicable.yaml:%d missing directive/case/reason", e.line))
			continue
		}
		k := e.directive + ":" + e.caseName
		if prev, dup := naKeys[k]; dup {
			yamlIssues = append(yamlIssues, fmt.Sprintf("notapplicable.yaml:%d duplicate %s (first line %d)", e.line, k, prev))
		}
		naKeys[k] = e.line
	}
	xfailSeen := make(map[string]int, len(xfailEntries))
	for _, e := range xfailEntries {
		if e.directive == "" || e.caseName == "" || e.reason == "" {
			yamlIssues = append(yamlIssues, fmt.Sprintf("xfail.yaml:%d missing directive/case/reason", e.line))
			continue
		}
		dk := strings.Join([]string{e.section, e.version, e.platform, e.directive, e.caseName}, "|")
		if prev, dup := xfailSeen[dk]; dup {
			yamlIssues = append(yamlIssues, fmt.Sprintf("xfail.yaml:%d duplicate %s (first line %d)", e.line, dk, prev))
		}
		xfailSeen[dk] = e.line
		if e.section == "xfails" {
			k := e.directive + ":" + e.caseName
			if naLine, overlap := naKeys[k]; overlap {
				overlapIssues = append(overlapIssues, fmt.Sprintf("%s in both xfail.yaml:%d and notapplicable.yaml:%d", k, e.line, naLine))
			}
		}
	}
	checks = append(checks,
		inventoryCheckResult{id: "goroot:yaml_reasons_and_uniqueness", passed: len(yamlIssues) == 0, detail: strings.Join(yamlIssues, "; ")},
		inventoryCheckResult{id: "goroot:xfail_notapplicable_disjoint", passed: len(overlapIssues) == 0, detail: strings.Join(overlapIssues, "; ")},
	)

	// 2. Verify test/std, test/go (including escape, syncpool, concurrency, closure), and test/coverageprobe against chore/ci_compat_std.sh.
	commonExcl, winExcl, err := parseCIStdExclusions(filepath.Join(root, "chore", "ci_compat_std.sh"))
	if err != nil {
		t.Fatalf("parse ci_compat_std.sh: %v", err)
	}
	commonSet := make(map[string]bool, len(commonExcl))
	for _, p := range commonExcl {
		commonSet[p] = true
	}
	winSet := make(map[string]bool, len(winExcl))
	for _, p := range winExcl {
		winSet[p] = true
	}

	var staleExcl []string
	for _, p := range append(slices.Clone(commonExcl), winExcl...) {
		dir := filepath.Join(testDir, filepath.FromSlash(strings.TrimPrefix(p, "./")))
		if st, serr := os.Stat(dir); serr != nil || !st.IsDir() {
			staleExcl = append(staleExcl, p)
		}
	}
	checks = append(checks, inventoryCheckResult{
		id:     "ci_std:no_stale_exclusions",
		passed: len(staleExcl) == 0,
		detail: fmt.Sprintf("missing dirs: %v", staleExcl),
	})

	stdPkgs, err := discoverTestPkgsUnder(testDir, "std")
	if err != nil {
		t.Fatalf("discover test/std: %v", err)
	}
	goPkgs, err := discoverTestPkgsUnder(testDir, "go")
	if err != nil {
		t.Fatalf("discover test/go: %v", err)
	}
	covPkgs, err := discoverTestPkgsUnder(testDir, "coverageprobe")
	if err != nil {
		t.Fatalf("discover test/coverageprobe: %v", err)
	}

	allStdGo := append(append(stdPkgs, goPkgs...), covPkgs...)
	slices.Sort(allStdGo)
	checks = append(checks,
		inventoryCheckResult{id: "ci_std:discovered_packages_nonempty", passed: len(allStdGo) > 50, detail: fmt.Sprintf("count=%d", len(allStdGo))},
		inventoryCheckResult{id: "ci_std:syntax_suite_discovered", passed: slices.Contains(goPkgs, "./go/syntax") && !commonSet["./go/syntax"], detail: "test/go/syntax must be active in ci_compat_std.sh"},
		inventoryCheckResult{id: "ci_std:consolidated_go_domains_active", passed: slices.Contains(goPkgs, "./go/syncpool") && slices.Contains(goPkgs, "./go/escape/allocs") && slices.Contains(goPkgs, "./go/escape/noescape_alloc") && slices.Contains(goPkgs, "./go/concurrency") && slices.Contains(goPkgs, "./go/closure"), detail: "consolidated test/go domains must be discovered under test/go"},
	)

	for _, pkg := range allStdGo {
		if commonSet[pkg] {
			checks = append(checks, inventoryCheckResult{id: "ci_std_enabled:" + pkg, passed: false, detail: "excluded in ci_compat_std.sh"})
		} else if winSet[pkg] {
			checks = append(checks, inventoryCheckResult{id: "ci_std_enabled_windows:" + pkg, passed: false, detail: "excluded on windows in ci_compat_std.sh"})
		}
	}

	// 3. Verify extra top-level suites against chore/ci_compat_extras.sh.
	ciExtrasRaw, err := os.ReadFile(filepath.Join(root, "chore", "ci_compat_extras.sh"))
	if err != nil {
		t.Fatalf("read ci_compat_extras.sh: %v", err)
	}
	ciExtras := string(ciExtrasRaw)

	simdPkgs, _ := discoverTestPkgsUnder(testDir, "simd")
	cgoPkgs, _ := discoverTestPkgsUnder(testDir, "cgo")
	e2ePkgs, _ := discoverTestPkgsUnder(testDir, "e2e")
	debugPkgs, _ := discoverTestPkgsUnder(testDir, "debug")
	checks = append(checks,
		inventoryCheckResult{id: "ci_suite_enabled:test/e2e", passed: len(e2ePkgs) > 0 && strings.Contains(ciExtras, "./e2e/..."), detail: "test/e2e must be enabled"},
		inventoryCheckResult{id: "ci_suite_enabled:test/cgo/c11", passed: slices.Contains(cgoPkgs, "./cgo/c11") && strings.Contains(ciExtras, "./cgo/c11"), detail: "test/cgo/c11 must be enabled"},
		inventoryCheckResult{id: "ci_suite_enabled:test/cgo_root", passed: !strings.Contains(ciExtras, "- test/cgo (root pkg)"), detail: "deferred in ci_compat_extras.sh"},
		inventoryCheckResult{id: "ci_suite_enabled:test/debug", passed: len(debugPkgs) > 0 && strings.Contains(ciExtras, "./debug") && !strings.Contains(ciExtras, "- test/debug/*"), detail: "test/debug must be enabled in ci_compat_extras.sh"},
		inventoryCheckResult{id: "ci_suite_enabled:test/simd", passed: len(simdPkgs) > 0 && slices.Contains(simdPkgs, "./simd/archsimd") && !strings.Contains(ciExtras, "- test/simd & test/std/simd"), detail: "test/simd including archsimd must be enabled in ci_compat_extras.sh"},
		inventoryCheckResult{id: "ci_suite_enabled:test/std/simd", passed: !commonSet["./std/simd"] && !strings.Contains(ciExtras, "- test/simd & test/std/simd"), detail: "excluded/deferred in CI scripts"},
	)

	t.Logf("repo suite inventory: test/std=%d test/go=%d test/simd=%d test/cgo=%d test/e2e=%d test/debug=%d goroot_xfails=%d goroot_na=%d",
		len(stdPkgs), len(goPkgs), len(simdPkgs), len(cgoPkgs), len(e2ePkgs), len(debugPkgs), len(xfailEntries), len(naEntries))
	enforceInventoryRatchet(t, "Repo Suite Inventory", checks, repoInventoryGapManifest)
}
