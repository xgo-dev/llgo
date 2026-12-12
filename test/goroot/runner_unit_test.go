package goroot

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestPrepareCaseWorkspaceUsesRepositoryModulePath(t *testing.T) {
	guardTestTimeout(t)
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/owner/project\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := prepareCaseWorkspace(repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ws.cleanup)

	linkPath := filepath.Join(ws.gopath, "src", "example.com", "owner", "project")
	linkInfo, err := os.Stat(linkPath)
	if err != nil {
		t.Fatalf("stat module workspace link: %v", err)
	}
	repoInfo, err := os.Stat(repo)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(linkInfo, repoInfo) {
		t.Fatalf("workspace path %q does not link to repository %q", linkPath, repo)
	}
}

func TestParseDirective(t *testing.T) {
	guardTestTimeout(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "case.go")
	if err := os.WriteFile(file, []byte("// run\n\npackage main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	directive, args, ok := parseDirective(file)
	if !ok {
		t.Fatal("expected directive to be found")
	}
	if directive != "run" {
		t.Fatalf("directive=%q, want run", directive)
	}
	if len(args) != 0 {
		t.Fatalf("args=%v, want none", args)
	}
}

func TestParseDirectiveWithArgs(t *testing.T) {
	guardTestTimeout(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "case.go")
	if err := os.WriteFile(file, []byte("// errorcheckandrundir -1\n\npackage ignored\n"), 0644); err != nil {
		t.Fatal(err)
	}
	directive, args, ok := parseDirective(file)
	if !ok {
		t.Fatal("expected directive to be found")
	}
	if directive != "errorcheckandrundir" {
		t.Fatalf("directive=%q, want errorcheckandrundir", directive)
	}
	if !reflect.DeepEqual(args, []string{"-1"}) {
		t.Fatalf("args=%v, want [-1]", args)
	}
}

func TestParseDirectiveQuotedArgs(t *testing.T) {
	guardTestTimeout(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "case.go")
	src := `// runindir -gomodversion "1.23" -gcflags='all=-N -l'

package ignored
`
	if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	directive, args, ok := parseDirective(file)
	if !ok {
		t.Fatal("expected directive to be found")
	}
	if directive != "runindir" {
		t.Fatalf("directive=%q, want runindir", directive)
	}
	want := []string{"-gomodversion", "1.23", "-gcflags=all=-N -l"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args=%v, want %v", args, want)
	}
}

func TestReleaseTagsFor(t *testing.T) {
	guardTestTimeout(t)
	got := releaseTagsFor("go1.24.11")
	want := []string{
		"go1.1", "go1.2", "go1.3", "go1.4", "go1.5", "go1.6", "go1.7", "go1.8",
		"go1.9", "go1.10", "go1.11", "go1.12", "go1.13", "go1.14", "go1.15", "go1.16",
		"go1.17", "go1.18", "go1.19", "go1.20", "go1.21", "go1.22", "go1.23", "go1.24",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("releaseTagsFor()=%v, want %v", got, want)
	}
}

func TestWriteStdlibImportCfgIgnoresRepositoryModule(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake go tool uses a shell script")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "pwd.log")
	goTool := filepath.Join(dir, "go")
	envPath := filepath.Join(dir, "env.log")
	script := fmt.Sprintf("#!/bin/sh\npwd > %q\nprintf '%%s' \"$CGO_ENABLED\" > %q\nprintf 'diagnostic from go list\\n' >&2\nprintf 'packagefile runtime=/tmp/runtime.a\\n'\n", logPath, envPath)
	if err := os.WriteFile(goTool, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	configPath := writeStdlibImportCfg(t, goTool)
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(config), "packagefile runtime=/tmp/runtime.a\n"; got != want {
		t.Fatalf("import config=%q, want %q", got, want)
	}
	commandDir, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(commandDir)) == wd {
		t.Fatalf("go list std ran inside repository package directory %q", wd)
	}
	configDirInfo, err := os.Stat(filepath.Dir(configPath))
	if err != nil {
		t.Fatal(err)
	}
	commandDirInfo, err := os.Stat(strings.TrimSpace(string(commandDir)))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(configDirInfo, commandDirInfo) {
		t.Fatalf("import config directory %q differs from command directory %q", filepath.Dir(configPath), strings.TrimSpace(string(commandDir)))
	}
	cgoEnabled, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(cgoEnabled); got != "0" {
		t.Fatalf("stdlib export CGO_ENABLED=%q, want 0", got)
	}
}

func TestBaselineEnvironmentsForceLocalToolchain(t *testing.T) {
	t.Setenv("GOTOOLCHAIN", "auto")
	for name, env := range map[string][]string{
		"direct": baselineGoEnv(),
		"runner": runnerEnv("/repo", "/goroot", "/gopath", nil),
	} {
		values := make(map[string]string)
		for _, item := range env {
			key, value, ok := strings.Cut(item, "=")
			if ok {
				values[key] = value
			}
		}
		if got := values["GOTOOLCHAIN"]; got != "local" {
			t.Errorf("%s environment GOTOOLCHAIN=%q, want local", name, got)
		}
	}
}

func TestXFailMatch(t *testing.T) {
	guardTestTimeout(t)
	cfg := xfailConfig{
		Entries: []xfailEntry{{
			Version:   "go1.24",
			Platform:  "darwin/arm64",
			Directive: "run",
			Case:      "fixedbugs/*",
			Reason:    "known issue",
		}},
	}
	tc := testCase{RelPath: "fixedbugs/bug123.go", Directive: "run"}
	match, reason := cfg.Match("go1.24.11", "darwin/arm64", tc)
	if !match {
		t.Fatal("expected xfail match")
	}
	if reason != "known issue" {
		t.Fatalf("reason=%q, want known issue", reason)
	}
}

func TestNotApplicableMatch(t *testing.T) {
	guardTestTimeout(t)
	cfg := notApplicableConfig{
		Entries: []xfailEntry{{
			Directive: "errorcheck",
			Case:      "writebarrier.go",
			Reason:    "not applicable: this case checks gc write barriers; LLGo uses a collector without those barriers, so reproducing them is not an LLGo compatibility goal",
		}},
	}
	tc := testCase{RelPath: "writebarrier.go", Directive: "errorcheck"}
	match, reason := cfg.Match("go1.27.0", "darwin/arm64", tc)
	if !match {
		t.Fatal("expected global not-applicable match")
	}
	if reason != "not applicable: this case checks gc write barriers; LLGo uses a collector without those barriers, so reproducing them is not an LLGo compatibility goal" {
		t.Fatalf("reason=%q, want not-applicable reason", reason)
	}
}

func TestClassifyCaseResult(t *testing.T) {
	tests := []struct {
		name  string
		err   error
		xfail bool
		flaky bool
		want  caseResult
	}{
		{name: "pass", want: caseResultPass},
		{name: "unexpected pass", xfail: true, want: caseResultUnexpectedPass},
		{name: "flaky pass", flaky: true, want: caseResultFlakyPass},
		{name: "unexpected failure", err: errors.New("failed"), want: caseResultUnexpectedFail},
		{name: "expected failure", err: errors.New("failed"), xfail: true, want: caseResultExpectedFail},
		{name: "flaky failure", err: errors.New("failed"), flaky: true, want: caseResultFlakyFail},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyCaseResult(tt.err, tt.xfail, tt.flaky); got != tt.want {
				t.Fatalf("classifyCaseResult() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWriteCaseResult(t *testing.T) {
	var out bytes.Buffer
	writeCaseResult(&out, testCase{RelPath: "fixedbugs/issue123.go", Directive: "run"}, caseResultUnexpectedFail)
	const want = "GOROOT_CASE_RESULT\tfixedbugs/issue123.go\trun\tunexpected-fail\n"
	if got := out.String(); got != want {
		t.Fatalf("writeCaseResult() = %q, want %q", got, want)
	}
}

func TestRepositoryExpectationsAreSeparated(t *testing.T) {
	guardTestTimeout(t)
	repo := repoRoot(t)
	xfails := loadXFailConfig(t, repo, filepath.Join("test", "goroot", "xfail.yaml"))
	notApplicable := loadNotApplicableConfig(t, repo, filepath.Join("test", "goroot", "notapplicable.yaml"))
	if len(notApplicable.Entries) == 0 {
		t.Fatal("not-applicable expectation file is empty")
	}
	checkSelector := func(kind, directive, casePath string) {
		t.Helper()
		if directive == "" || casePath == "" {
			t.Fatalf("%s expectation has an empty directive or case: directive=%q case=%q", kind, directive, casePath)
		}
		if strings.ContainsAny(casePath, "*?[\\") {
			t.Fatalf("%s expectation case %q is not a literal path", kind, casePath)
		}
	}
	for kind, entries := range map[string][]xfailEntry{
		"xfail":          xfails.Entries,
		"flake":          xfails.Flakes,
		"host skip":      xfails.HostSkips,
		"not applicable": notApplicable.Entries,
	} {
		for _, entry := range entries {
			checkSelector(kind, entry.Directive, entry.Case)
		}
	}
	for _, entry := range xfails.Timeouts {
		checkSelector("timeout", entry.Directive, entry.Case)
	}

	type selector struct {
		directive string
		casePath  string
	}
	xfailSelectors := make(map[selector]struct{}, len(xfails.Entries))
	for _, entry := range xfails.Entries {
		if strings.HasPrefix(entry.Reason, "not applicable:") {
			t.Fatalf("xfail entry %q has a not-applicable reason", entry.Case)
		}
		xfailSelectors[selector{entry.Directive, entry.Case}] = struct{}{}
	}
	notApplicableSelectors := make(map[selector]struct{}, len(notApplicable.Entries))
	for _, entry := range notApplicable.Entries {
		if entry.Version != "" || entry.Platform != "" {
			t.Fatalf("not-applicable entry %q must be global, got version=%q platform=%q", entry.Case, entry.Version, entry.Platform)
		}
		if !strings.HasPrefix(entry.Reason, "not applicable:") {
			t.Fatalf("not-applicable entry %q has reason %q without the shared prefix", entry.Case, entry.Reason)
		}
		if !strings.Contains(entry.Reason, "LLGo") {
			t.Fatalf("not-applicable entry %q has reason %q without the LLGo design rationale", entry.Case, entry.Reason)
		}
		if !strings.Contains(entry.Reason, "compatibility goal") {
			t.Fatalf("not-applicable entry %q has reason %q without explaining why support is not planned", entry.Case, entry.Reason)
		}
		key := selector{entry.Directive, entry.Case}
		if _, ok := xfailSelectors[key]; ok {
			t.Fatalf("expectation selector appears in both files: %+v", key)
		}
		if _, ok := notApplicableSelectors[key]; ok {
			t.Fatalf("duplicate global not-applicable selector: %+v", key)
		}
		notApplicableSelectors[key] = struct{}{}
	}
}

func TestStackIsGloballyNotApplicable(t *testing.T) {
	repo := repoRoot(t)
	cfg := loadNotApplicableConfig(t, repo, filepath.Join("test", "goroot", "notapplicable.yaml"))
	tc := testCase{RelPath: "stack.go", Directive: "run"}

	for _, target := range []struct {
		version  string
		platform string
	}{
		{version: "go1.26.7", platform: "linux/amd64"},
		{version: "go1.27.0", platform: "darwin/arm64"},
	} {
		if match, _ := cfg.Match(target.version, target.platform, tc); !match {
			t.Errorf("stack.go did not match not-applicable for %s/%s", target.version, target.platform)
		}
	}
}

func TestNilPointerSemanticsRemainApplicable(t *testing.T) {
	repo := repoRoot(t)
	cfg := loadNotApplicableConfig(t, repo, filepath.Join("test", "goroot", "notapplicable.yaml"))
	for _, path := range []string{"nilptr.go", "nilptr2.go"} {
		for _, platform := range []string{"darwin/amd64", "linux/amd64", "windows-msvc/386", "js/wasm", "wasip1/wasm"} {
			tc := testCase{RelPath: path, Directive: "run"}
			if match, reason := cfg.Match("go1.27.0", platform, tc); match {
				t.Errorf("%s on %s incorrectly excludes language semantics: %s", path, platform, reason)
			}
			want := path == "nilptr.go" && platform == "darwin/amd64"
			if match := targetLayoutSkip(platform, tc) != ""; match != want {
				t.Errorf("%s on %s host skip = %v, want %v", path, platform, match, want)
			}
		}
	}
}

func TestObservedNotApplicableCasesAreGlobal(t *testing.T) {
	repo := repoRoot(t)
	cfg := loadNotApplicableConfig(t, repo, filepath.Join("test", "goroot", "notapplicable.yaml"))
	cases := []testCase{
		{RelPath: "fixedbugs/issue5493.go", Directive: "run"},
		{RelPath: "fixedbugs/issue75764.go", Directive: "run"},
		{RelPath: "deferfin.go", Directive: "run"},
		{RelPath: "finprofiled.go", Directive: "run"},
		{RelPath: "fixedbugs/issue24491b.go", Directive: "run"},
		{RelPath: "fixedbugs/issue29362.go", Directive: "run"},
		{RelPath: "fixedbugs/issue45045.go", Directive: "run"},
		{RelPath: "fixedbugs/issue54343.go", Directive: "run"},
		{RelPath: "maymorestack.go", Directive: "run"},
		{RelPath: "stack.go", Directive: "run"},
		{RelPath: "nilptr5_wasm.go", Directive: "errorcheck"},
		{RelPath: "wasmmemsize.go", Directive: "runindir"},
	}
	for _, tc := range cases {
		for _, target := range []struct {
			version  string
			platform string
		}{
			{version: "go1.26.7", platform: "linux/amd64"},
			{version: "go1.27.0", platform: "darwin/arm64"},
		} {
			if match, _ := cfg.Match(target.version, target.platform, tc); !match {
				t.Errorf("%s did not match not-applicable for %s/%s", tc.RelPath, target.version, target.platform)
			}
		}
	}
}

func TestObservedFailuresHaveXFailClassifications(t *testing.T) {
	repo := repoRoot(t)
	cfg := loadXFailConfig(t, repo, filepath.Join("test", "goroot", "xfail.yaml"))
	tests := []struct {
		version  string
		platform string
		tc       testCase
	}{
		{version: "go1.27.0", platform: "windows-msvc/386", tc: testCase{RelPath: "gcgort.go", Directive: "run"}},
	}
	for _, tt := range tests {
		if match, _ := cfg.Match(tt.version, tt.platform, tt.tc); !match {
			t.Errorf("%s did not match xfail for %s/%s", tt.tc.RelPath, tt.version, tt.platform)
		}
	}
}

func TestObservedPassesDoNotHaveXFailClassifications(t *testing.T) {
	repo := repoRoot(t)
	cfg := loadXFailConfig(t, repo, filepath.Join("test", "goroot", "xfail.yaml"))
	tests := []struct {
		version  string
		platform string
		tc       testCase
	}{
		{version: "go1.27.0", platform: "linux/amd64", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "linux/arm64", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "darwin/amd64", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "darwin/arm64", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "windows-mingw/amd64", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "windows-mingw/arm64", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "windows-msvc/arm64", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "windows-msvc/amd64", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "windows-msvc/386", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "windows-mingw/386", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "J32-GoJS", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "J32-Emscripten", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "J64-Emscripten", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "W32-WASI", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.26.7", platform: "windows-msvc/amd64", tc: testCase{RelPath: "linkmain_run.go", Directive: "run"}},
		{version: "go1.26.7", platform: "windows-msvc/386", tc: testCase{RelPath: "fixedbugs/issue23305.go", Directive: "run"}},
		{version: "go1.26.7", platform: "windows-msvc/386", tc: testCase{RelPath: "fixedbugs/issue42032.go", Directive: "run"}},
		{version: "go1.27.0", platform: "js/wasm", tc: testCase{RelPath: "fixedbugs/issue5089.go", Directive: "errorcheck"}},
		{version: "go1.27.0", platform: "js/wasm", tc: testCase{RelPath: "fixedbugs/issue14646.go", Directive: "run"}},
		{version: "go1.27.0", platform: "js/wasm", tc: testCase{RelPath: "fixedbugs/issue4618.go", Directive: "run"}},
		{version: "go1.27.0", platform: "darwin/arm64", tc: testCase{RelPath: "index0.go", Directive: "runoutput"}},
		{version: "go1.27.0", platform: "windows-mingw/386", tc: testCase{RelPath: "index0.go", Directive: "runoutput"}},
		{version: "go1.27.0", platform: "windows-msvc/386", tc: testCase{RelPath: "rangegen.go", Directive: "runoutput"}},
		{version: "go1.26.7", platform: "darwin/arm64", tc: testCase{RelPath: "rangegen.go", Directive: "runoutput"}},
		{version: "go1.27.0", platform: "darwin/arm64", tc: testCase{RelPath: "rangegen.go", Directive: "runoutput"}},
		{version: "go1.26.7", platform: "windows-msvc/amd64", tc: testCase{RelPath: "rangegen.go", Directive: "runoutput"}},
		{version: "go1.27.0", platform: "windows-msvc/arm64", tc: testCase{RelPath: "rangegen.go", Directive: "runoutput"}},
		{version: "go1.26.0", platform: "linux/amd64", tc: testCase{RelPath: "rangegen.go", Directive: "runoutput"}},
		{version: "go1.27.0", platform: "linux/amd64", tc: testCase{RelPath: "rangegen.go", Directive: "runoutput"}},
		{version: "go1.27.0", platform: "windows-msvc/arm64", tc: testCase{RelPath: "fixedbugs/issue40954.go", Directive: "run"}},
		{version: "go1.27.0", platform: "darwin/arm64", tc: testCase{RelPath: "fixedbugs/issue34123.go", Directive: "run"}},
		{version: "go1.27.0", platform: "linux/amd64", tc: testCase{RelPath: "fixedbugs/issue34123.go", Directive: "run"}},
		{version: "go1.27.0", platform: "windows-msvc/amd64", tc: testCase{RelPath: "fixedbugs/issue34123.go", Directive: "run"}},
		{version: "go1.26.7", platform: "linux/amd64", tc: testCase{RelPath: "convert5.go", Directive: "run"}},
		{version: "go1.27.0", platform: "windows-msvc/amd64", tc: testCase{RelPath: "convert5.go", Directive: "run"}},
		{version: "go1.27.0", platform: "windows-mingw/amd64", tc: testCase{RelPath: "convert5.go", Directive: "run"}},
		{version: "go1.27.0", platform: "windows-msvc/386", tc: testCase{RelPath: "fixedbugs/bug356.go", Directive: "run"}},
		{version: "go1.27.0", platform: "windows-mingw/386", tc: testCase{RelPath: "fixedbugs/bug356.go", Directive: "run"}},
		{version: "go1.27.0", platform: "darwin/arm64", tc: testCase{RelPath: "fixedbugs/issue52612.go", Directive: "run"}},
		{version: "go1.27.0", platform: "js/wasm", tc: testCase{RelPath: "typeparam/dictionaryCapture-noinline.go", Directive: "run"}},
		{version: "go1.27.0", platform: "js/wasm", tc: testCase{RelPath: "fixedbugs/issue68525.go", Directive: "run"}},
		{version: "go1.27.0", platform: "js/wasm", tc: testCase{RelPath: "fixedbugs/issue58300.go", Directive: "run"}},
		{version: "go1.27.0", platform: "js/wasm", tc: testCase{RelPath: "fixedbugs/issue58300b.go", Directive: "run"}},
		{version: "go1.27.0", platform: "js/wasm", tc: testCase{RelPath: "fixedbugs/issue22662.go", Directive: "run"}},
		{version: "go1.27.0", platform: "js/wasm", tc: testCase{RelPath: "fixedbugs/issue5856.go", Directive: "run"}},
		{version: "go1.27.0", platform: "js/wasm", tc: testCase{RelPath: "inline_literal.go", Directive: "run"}},
		{version: "go1.27.0", platform: "js/wasm", tc: testCase{RelPath: "winbatch.go", Directive: "run"}},
		{version: "go1.27.0", platform: "js/wasm", tc: testCase{RelPath: "fixedbugs/issue78081.go", Directive: "run"}},
		{version: "go1.27.0", platform: "js/wasm", tc: testCase{RelPath: "fixedbugs/issue79186.go", Directive: "run"}},
		{version: "go1.27.0", platform: "js/wasm", tc: testCase{RelPath: "fixedbugs/issue5162.go", Directive: "runoutput"}},
	}
	for _, version := range []string{"go1.26.7", "go1.27.0"} {
		for _, platform := range []string{"windows-msvc/amd64", "windows-mingw/amd64"} {
			tests = append(tests, struct {
				version, platform string
				tc                testCase
			}{version, platform, testCase{RelPath: "fixedbugs/issue58300.go", Directive: "run"}})
		}
	}

	for _, tt := range tests {
		if match, reason := cfg.Match(tt.version, tt.platform, tt.tc); match {
			t.Errorf("%s unexpectedly matched xfail for %s/%s: %s", tt.tc.RelPath, tt.version, tt.platform, reason)
		}
	}
}

func TestWasmObservedResourceExceptions(t *testing.T) {
	repo := repoRoot(t)
	cfg := loadXFailConfig(t, repo, filepath.Join("test", "goroot", "xfail.yaml"))
	notApplicable := loadNotApplicableConfig(t, repo, filepath.Join("test", "goroot", "notapplicable.yaml"))
	rangegen := testCase{RelPath: "rangegen.go", Directive: "runoutput"}
	for _, version := range []string{"go1.26.7", "go1.27.0"} {
		if match, _ := cfg.MatchHostSkip(version, "linux/amd64", rangegen); match {
			t.Errorf("%s linux/amd64 rangegen still matches its obsolete host resource skip", version)
		}
		if timeout, _, match := cfg.MatchTimeout(version, "darwin/arm64", rangegen); !match || timeout != 20*time.Minute {
			t.Errorf("%s darwin/arm64 rangegen timeout = %s, %v; want 20m, true", version, timeout, match)
		}
		for _, platform := range []string{"js/wasm", "wasip1/wasm"} {
			if timeout, _, match := cfg.MatchTimeout(version, platform, rangegen); !match || timeout != 15*time.Minute {
				t.Errorf("%s %s rangegen timeout = %s, %v; want 15m, true", version, platform, timeout, match)
			}
		}
		for _, platform := range []string{"darwin/amd64", "linux/amd64", "linux/arm64", "windows-mingw/amd64", "windows-msvc/arm64", "windows-mingw/arm64"} {
			if timeout, _, match := cfg.MatchTimeout(version, platform, rangegen); !match || timeout != 10*time.Minute {
				t.Errorf("%s %s rangegen timeout = %s, %v; want 10m, true", version, platform, timeout, match)
			}
		}
	}
	for _, tt := range []struct {
		tc            testCase
		timeout       time.Duration
		nativeTimeout time.Duration
	}{
		{testCase{RelPath: "winbatch.go", Directive: "run"}, 6 * time.Minute, 0},
		{testCase{RelPath: "fixedbugs/issue78081.go", Directive: "run"}, 6 * time.Minute, 0},
		{testCase{RelPath: "fixedbugs/issue79186.go", Directive: "run"}, 4 * time.Minute, 90 * time.Second},
		{testCase{RelPath: "fixedbugs/issue5162.go", Directive: "runoutput"}, 7 * time.Minute, 0},
	} {
		tc := tt.tc
		timeout, _, match := cfg.MatchTimeout("go1.27.0", "js/wasm", tc)
		if !match || timeout != tt.timeout {
			t.Errorf("timeout for %s = %s, %v; want %s, true", tc.RelPath, timeout, match, tt.timeout)
		}
		if match, reason := cfg.MatchFlaky("go1.27.0", "js/wasm", tc); match {
			t.Errorf("%s unexpectedly matched a wasm flake: %s", tc.RelPath, reason)
		}
		if match, reason := notApplicable.Match("go1.27.0", "js/wasm", tc); match {
			t.Errorf("%s unexpectedly matched wasm not-applicable: %s", tc.RelPath, reason)
		}
		for _, platform := range []string{"linux/amd64", "darwin/arm64", "windows-msvc/arm64", "wasip1/wasm"} {
			want := tt.nativeTimeout
			if platform == "wasip1/wasm" {
				want = 0
				if tc.RelPath == "fixedbugs/issue78081.go" {
					want = 6 * time.Minute
				}
			}
			if timeout, _, match := cfg.MatchTimeout("go1.27.0", platform, tc); timeout != want || match != (want != 0) {
				t.Errorf("timeout for %s/%s = %s, %v; want %s, %v", platform, tc.RelPath, timeout, match, want, want != 0)
			}
		}
	}
	for _, tc := range []testCase{
		{RelPath: "finprofiled.go", Directive: "run"},
		{RelPath: "typeparam/chansimp.go", Directive: "rundir"},
	} {
		if _, reason, match := cfg.MatchTimeout("go1.27.0", "js/wasm", tc); match {
			t.Errorf("%s retained an ineffective wasm timeout override: %s", tc.RelPath, reason)
		}
	}
}

func TestIssue16037Windows386Timeout(t *testing.T) {
	cfg := loadXFailConfig(t, repoRoot(t), filepath.Join("test", "goroot", "xfail.yaml"))
	tc := testCase{RelPath: "fixedbugs/issue16037_run.go", Directive: "run"}
	for _, test := range []struct {
		version  string
		platform string
		want     time.Duration
	}{
		{"go1.26.7", "windows-msvc/386", 3 * time.Minute},
		{"go1.27.0", "windows-msvc/386", 0},
		{"go1.26.7", "windows-mingw/386", 3 * time.Minute},
		{"go1.27.0", "windows-mingw/386", 0},
		{"go1.26.7", "windows-msvc/amd64", 0},
	} {
		got, _, matched := cfg.MatchTimeout(test.version, test.platform, tc)
		if got != test.want || matched != (test.want != 0) {
			t.Errorf("%s/%s timeout = %s, matched=%v; want %s, matched=%v", test.version, test.platform, got, matched, test.want, test.want != 0)
		}
	}
}

func TestBoundedCaseEnv(t *testing.T) {
	rangegen := testCase{RelPath: "rangegen.go", Directive: "runoutput"}
	for _, tt := range []struct {
		goos, goarch string
		tc           testCase
		initial      []string
		want         []string
	}{
		{"linux", "amd64", rangegen, nil, []string{"GOMEMLIMIT=3GiB"}},
		{"linux", "amd64", rangegen, []string{"GOMEMLIMIT=1GiB"}, []string{"GOMEMLIMIT=3GiB"}},
		{"windows", "arm64", rangegen, nil, []string{"GOMEMLIMIT=1GiB"}},
		{"windows", "arm64", rangegen, []string{"GOMEMLIMIT=4GiB"}, []string{"GOMEMLIMIT=1GiB"}},
		{"linux", "arm64", rangegen, nil, []string{"GOMEMLIMIT=1GiB"}},
		{"darwin", "arm64", rangegen, nil, []string{"GOMEMLIMIT=2GiB"}},
		{"darwin", "arm64", rangegen, []string{"GOMEMLIMIT=4GiB"}, []string{"GOMEMLIMIT=2GiB"}},
		{"linux", "amd64", testCase{RelPath: "other.go", Directive: "runoutput"}, nil, nil},
	} {
		if got := boundedCaseEnv(tt.goos, tt.goarch, tt.tc, tt.initial); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s/%s %s: env=%v, want %v", tt.goos, tt.goarch, tt.tc.RelPath, got, tt.want)
		}
	}
}

func TestWindows386StressRequiresSuccessWithTimeout(t *testing.T) {
	repo := repoRoot(t)
	cfg := loadXFailConfig(t, repo, filepath.Join("test", "goroot", "xfail.yaml"))
	for _, tc := range []testCase{{RelPath: "index0.go", Directive: "runoutput"}, {RelPath: "fixedbugs/issue39541.go", Directive: "run"}} {
		for _, version := range []string{"go1.26.7", "go1.27.0"} {
			for _, platform := range []string{"windows-msvc/386", "windows-mingw/386"} {
				if match, _ := cfg.MatchFlaky(version, platform, tc); match {
					t.Errorf("%s still permits flaky failure for %s/%s", tc.RelPath, version, platform)
				}
				if match, _ := cfg.Match(version, platform, tc); match {
					t.Errorf("%s still permits expected failure for %s/%s", tc.RelPath, version, platform)
				}
				if timeout, _, match := cfg.MatchTimeout(version, platform, tc); !match || timeout != 2*time.Minute {
					t.Errorf("timeout for %s/%s/%s = %s, %v; want 2m0s, true", tc.RelPath, version, platform, timeout, match)
				}
			}
		}
	}
}

func TestWindows386UglyfibRequiresSuccessWithTimeout(t *testing.T) {
	repo := repoRoot(t)
	cfg := loadXFailConfig(t, repo, filepath.Join("test", "goroot", "xfail.yaml"))
	tc := testCase{RelPath: "abi/uglyfib.go", Directive: "run"}
	for _, platform := range []string{"windows-msvc/386", "windows-mingw/386"} {
		if match, _ := cfg.MatchFlaky("go1.27.0", platform, tc); match {
			t.Errorf("%s still permits flaky failure for %s", tc.RelPath, platform)
		}
		if timeout, _, match := cfg.MatchTimeout("go1.27.0", platform, tc); !match || timeout != 90*time.Second {
			t.Errorf("timeout for %s/%s = %s, %v; want 1m30s, true", tc.RelPath, platform, timeout, match)
		}
	}
}

func TestWindowsIssue25897aUsesTimeoutWithoutFlakyAllowance(t *testing.T) {
	repo := repoRoot(t)
	cfg := loadXFailConfig(t, repo, filepath.Join("test", "goroot", "xfail.yaml"))
	tc := testCase{RelPath: "fixedbugs/issue25897a.go", Directive: "run"}
	for _, version := range []string{"go1.26.7", "go1.27.0"} {
		for _, platform := range []string{"windows-msvc/386", "windows-mingw/386", "windows-msvc/amd64", "windows-mingw/amd64", "windows-msvc/arm64", "windows-mingw/arm64"} {
			if match, _ := cfg.MatchFlaky(version, platform, tc); match {
				t.Errorf("%s is still allowed to flake for %s/%s", tc.RelPath, version, platform)
			}
			if timeout, _, match := cfg.MatchTimeout(version, platform, tc); !match || timeout != 90*time.Second {
				t.Errorf("timeout for %s/%s/%s = %s, %v; want 1m30s, true", tc.RelPath, version, platform, timeout, match)
			}
		}
	}
}

func TestHostUnsafeCasesAreGloballySkipped(t *testing.T) {
	repo := repoRoot(t)
	cfg := loadXFailConfig(t, repo, filepath.Join("test", "goroot", "xfail.yaml"))
	for _, casePath := range []string{"fixedbugs/issue16016.go", "chan/goroutines.go", "chanlinear.go"} {
		tc := testCase{RelPath: casePath, Directive: "run"}
		for _, target := range []struct {
			version  string
			platform string
		}{
			{version: "go1.26.7", platform: "linux/amd64"},
			{version: "go1.27.0", platform: "darwin/arm64"},
		} {
			if match, _ := cfg.MatchHostSkip(target.version, target.platform, tc); !match {
				t.Errorf("%s did not match host skip for %s/%s", casePath, target.version, target.platform)
			}
			if _, reason, match := cfg.MatchTimeout(target.version, target.platform, tc); match {
				t.Errorf("%s also matched timeout for %s/%s: %s", casePath, target.version, target.platform, reason)
			}
			if match, reason := cfg.MatchFlaky(target.version, target.platform, tc); match {
				t.Errorf("%s also matched flake for %s/%s: %s", casePath, target.version, target.platform, reason)
			}
		}
	}
}

func TestRangerCasesAreGloballyNotApplicable(t *testing.T) {
	repo := repoRoot(t)
	cfg := loadNotApplicableConfig(t, repo, filepath.Join("test", "goroot", "notapplicable.yaml"))
	xfails := loadXFailConfig(t, repo, filepath.Join("test", "goroot", "xfail.yaml"))
	for _, tc := range []testCase{
		{RelPath: "typeparam/chans.go", Directive: "run"},
		{RelPath: "typeparam/chansimp.go", Directive: "rundir"},
	} {
		for _, version := range []string{"go1.26.7", "go1.27.0"} {
			for _, platform := range []string{"linux/amd64", "darwin/arm64", "windows-msvc/386", "J32-GoJS", "J32-Emscripten", "J64-Emscripten", "W32-WASI"} {
				if match, _ := cfg.Match(version, platform, tc); !match {
					t.Errorf("%s did not match not-applicable for %s/%s", tc.RelPath, version, platform)
				}
				if match, _ := xfails.Match(version, platform, tc); match {
					t.Errorf("%s still matches xfail for %s/%s", tc.RelPath, version, platform)
				}
				if match, _ := xfails.MatchFlaky(version, platform, tc); match {
					t.Errorf("%s still matches flake for %s/%s", tc.RelPath, version, platform)
				}
			}
		}
	}
}

func TestWasmInitCollectionDoesNotHaveXFail(t *testing.T) {
	cfg := loadXFailConfig(t, repoRoot(t), filepath.Join("test", "goroot", "xfail.yaml"))
	for _, profile := range []string{"J32-GoJS", "J32-Emscripten", "J64-Emscripten", "W32-WASI"} {
		for _, version := range []string{"go1.26.7", "go1.27.0"} {
			want := false
			got, _ := cfg.Match(version, profile, testCase{RelPath: "init1.go", Directive: "run"})
			if got != want {
				t.Errorf("init1.go %s %s: xfail = %v, want %v", profile, version, got, want)
			}
		}
	}
}

func TestFlakyMatch(t *testing.T) {
	guardTestTimeout(t)
	cfg := xfailConfig{
		Flakes: []xfailEntry{{
			Version:   "go1.27",
			Platform:  "linux/amd64",
			Directive: "run",
			Case:      "fixedbugs/issue11256.go",
			Reason:    "flaky issue",
		}},
	}
	tc := testCase{RelPath: "fixedbugs/issue11256.go", Directive: "run"}
	match, reason := cfg.MatchFlaky("go1.27.0", "linux/amd64", tc)
	if !match {
		t.Fatal("expected flaky match")
	}
	if reason != "flaky issue" {
		t.Fatalf("reason=%q, want flaky issue", reason)
	}
}

func TestMatchGoVersion(t *testing.T) {
	guardTestTimeout(t)
	tests := []struct {
		version   string
		goVersion string
		want      bool
	}{
		{version: "go1.24", goVersion: "go1.24", want: true},
		{version: "go1.24", goVersion: "go1.24.11", want: true},
		{version: "go1.24", goVersion: "go1.24rc1", want: true},
		{version: "go1.24", goVersion: "go1.24beta1", want: true},
		{version: "go1.2", goVersion: "go1.24.11", want: false},
		{version: "go1.27", goVersion: "go1.24.11", want: false},
	}
	for _, tt := range tests {
		if got := matchGoVersion(tt.version, tt.goVersion); got != tt.want {
			t.Fatalf("matchGoVersion(%q, %q)=%v, want %v", tt.version, tt.goVersion, got, tt.want)
		}
	}
}

func TestWindowsExpectationPlatform(t *testing.T) {
	for _, tt := range []struct {
		goos string
		abi  string
		want string
	}{
		{goos: "windows", abi: "msvc", want: "windows-msvc/amd64"},
		{goos: "windows", abi: "mingw", want: "windows-mingw/amd64"},
		{goos: "windows", want: "windows/amd64"},
		{goos: "linux", abi: "msvc", want: "linux/amd64"},
	} {
		if got := expectationPlatform(tt.goos, "amd64", tt.abi); got != tt.want {
			t.Errorf("expectationPlatform(%q, %q) = %q, want %q", tt.goos, tt.abi, got, tt.want)
		}
	}
}

func TestMatchWindowsPlatform(t *testing.T) {
	for _, tt := range []struct {
		want  string
		got   string
		match bool
	}{
		{want: "windows/amd64", got: "windows-msvc/amd64", match: true},
		{want: "windows/amd64", got: "windows-mingw/amd64", match: true},
		{want: "windows-msvc/amd64", got: "windows-msvc/amd64", match: true},
		{want: "windows-msvc/amd64", got: "windows-mingw/amd64", match: false},
		{want: "windows/arm64", got: "windows-msvc/amd64", match: false},
		{want: "linux/amd64", got: "linux/amd64", match: true},
	} {
		if got := matchPlatform(tt.want, tt.got); got != tt.match {
			t.Errorf("matchPlatform(%q, %q) = %v, want %v", tt.want, tt.got, got, tt.match)
		}
	}
}

func TestHostSkipMatch(t *testing.T) {
	guardTestTimeout(t)
	cfg := xfailConfig{
		HostSkips: []xfailEntry{{
			Version:   "go1.24",
			Platform:  "darwin/arm64",
			Directive: "run",
			Case:      "fixedbugs/*",
			Reason:    "host-unsafe",
		}},
	}
	tc := testCase{RelPath: "fixedbugs/bug123.go", Directive: "run"}
	match, reason := cfg.MatchHostSkip("go1.24.11", "darwin/arm64", tc)
	if !match {
		t.Fatal("expected host skip match")
	}
	if reason != "host-unsafe" {
		t.Fatalf("reason=%q, want host-unsafe", reason)
	}
}

func TestHostedThreadResourceSkip(t *testing.T) {
	for _, tc := range []struct {
		name, host, target, runner, directive, path string
		want                                        bool
	}{
		{"hosted ARM64", "darwin/arm64", "darwin/arm64", "github-hosted", "run", "gcgort.go", true},
		{"hosted Intel", "darwin/amd64", "darwin/amd64", "github-hosted", "run", "gcgort.go", true},
		{"local", "darwin/arm64", "darwin/arm64", "", "run", "gcgort.go", false},
		{"self-hosted", "darwin/arm64", "darwin/arm64", "self-hosted", "run", "gcgort.go", false},
		{"Linux", "linux/amd64", "linux/amd64", "github-hosted", "run", "gcgort.go", false},
		{"Windows", "windows-msvc/amd64", "windows-msvc/amd64", "github-hosted", "run", "gcgort.go", false},
		{"cross architecture", "darwin/arm64", "darwin/amd64", "github-hosted", "run", "gcgort.go", false},
		{"cross OS", "linux/amd64", "darwin/arm64", "github-hosted", "run", "gcgort.go", false},
		{"GoJS", "darwin/arm64", "J32-GoJS", "github-hosted", "run", "gcgort.go", false},
		{"Emscripten32", "darwin/arm64", "J32-Emscripten", "github-hosted", "run", "gcgort.go", false},
		{"Emscripten64", "darwin/arm64", "J64-Emscripten", "github-hosted", "run", "gcgort.go", false},
		{"WASI", "darwin/arm64", "W32-WASI", "github-hosted", "run", "gcgort.go", false},
		{"hosted WASI amd64", "linux/amd64", "W32-WASI", "github-hosted", "run", "gcgort.go", true},
		{"hosted WASI arm64", "linux/arm64", "W32-WASI", "github-hosted", "run", "gcgort.go", true},
		{"local WASI", "linux/amd64", "W32-WASI", "", "run", "gcgort.go", false},
		{"self-hosted WASI", "linux/amd64", "W32-WASI", "self-hosted", "run", "gcgort.go", false},
		{"another WASI case", "linux/amd64", "W32-WASI", "github-hosted", "run", "gcstring.go", false},
		{"compile WASI", "linux/amd64", "W32-WASI", "github-hosted", "compile", "gcgort.go", false},
		{"another case", "darwin/arm64", "darwin/arm64", "github-hosted", "run", "gcstring.go", false},
		{"same basename", "darwin/arm64", "darwin/arm64", "github-hosted", "run", "fixedbugs/gcgort.go", false},
		{"compile only", "darwin/arm64", "darwin/arm64", "github-hosted", "compile", "gcgort.go", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason := hostedThreadResourceSkip(tc.host, tc.target, tc.runner, testCase{RelPath: tc.path, Directive: tc.directive})
			if (reason != "") != tc.want {
				t.Fatalf("hostedThreadResourceSkip() = %q, want skip=%v", reason, tc.want)
			}
			if tc.want && !strings.Contains(reason, "TestGCConcurrentTypedMutation") {
				t.Fatalf("skip reason omits bounded GC coverage: %s", reason)
			}
		})
	}
}

func TestTimeoutMatch(t *testing.T) {
	guardTestTimeout(t)
	cfg := xfailConfig{
		Timeouts: []timeoutEntry{{
			Version:   "go1.24",
			Platform:  "darwin/arm64",
			Directive: "run",
			Case:      "fixedbugs/*",
			Timeout:   "90s",
			Reason:    "slow case",
		}},
	}
	tc := testCase{RelPath: "fixedbugs/bug123.go", Directive: "run"}
	timeout, reason, ok := cfg.MatchTimeout("go1.24.11", "darwin/arm64", tc)
	if !ok {
		t.Fatal("expected timeout match")
	}
	if timeout != 90*time.Second {
		t.Fatalf("timeout=%s, want 90s", timeout)
	}
	if reason != "slow case" {
		t.Fatalf("reason=%q, want slow case", reason)
	}
}

func TestEffectiveBuildTimeout(t *testing.T) {
	guardTestTimeout(t)
	if got := effectiveBuildTimeout(3*time.Minute, 20*time.Second); got != 3*time.Minute {
		t.Fatalf("effectiveBuildTimeout()=%s, want 3m", got)
	}
	if got := effectiveBuildTimeout(3*time.Minute, 4*time.Minute); got != 4*time.Minute {
		t.Fatalf("effectiveBuildTimeout()=%s, want 4m", got)
	}
}

func TestRunProgramTimeout(t *testing.T) {
	guardTestTimeout(t)
	if os.Getenv("LLGO_GOROOT_HELPER") == "sleep" {
		// Leave ample margin for a loaded CI worker to service the 50ms timer.
		time.Sleep(5 * time.Second)
		return
	}
	disableSystemMemoryLimits(t)

	stdout, stderr, exitCode, elapsed, err := runProgram(
		t.TempDir(),
		os.Args[0],
		append(os.Environ(), "LLGO_GOROOT_HELPER=sleep"),
		50*time.Millisecond,
		"-test.run=TestRunProgramTimeout",
	)
	if err == nil {
		t.Fatal("expected timeout")
	}
	if exitCode == 0 {
		t.Fatalf("exitCode=%d, want non-zero on timeout", exitCode)
	}
	if len(stdout) != 0 {
		t.Fatalf("stdout=%q, want empty", stdout)
	}
	if len(stderr) != 0 {
		t.Fatalf("stderr=%q, want empty", stderr)
	}
	if !strings.Contains(err.Error(), "timed out after") {
		t.Fatalf("err=%v, want timeout", err)
	}
	if elapsed < 50*time.Millisecond {
		t.Fatalf("elapsed=%s, want >= 50ms", elapsed)
	}
}

func TestRunProgramRSSLimit(t *testing.T) {
	guardTestTimeout(t)
	if !resourceMonitoringSupported() {
		t.Skip("process-group RSS monitoring is unavailable")
	}
	if os.Getenv("LLGO_GOROOT_HELPER") == "allocate" {
		memory := make([]byte, 64<<20)
		for i := 0; i < len(memory); i += 4096 {
			memory[i] = 1
		}
		time.Sleep(5 * time.Second)
		runtime.KeepAlive(memory)
		return
	}
	if os.Getenv("LLGO_GOROOT_HELPER") == "allocate-descendant" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRunProgramRSSLimit$")
		cmd.Env = upsertEnv(os.Environ(), "LLGO_GOROOT_HELPER=allocate")
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		return
	}
	disableSystemMemoryLimits(t)

	oldLimit := *flagMaxRSSMiB
	oldPoll := *flagRSSPoll
	*flagMaxRSSMiB = 24
	*flagRSSPoll = 10 * time.Millisecond
	defer func() {
		*flagMaxRSSMiB = oldLimit
		*flagRSSPoll = oldPoll
	}()

	for _, helper := range []string{"allocate", "allocate-descendant"} {
		t.Run(helper, func(t *testing.T) {
			_, _, _, elapsed, err := runProgram(
				t.TempDir(),
				os.Args[0],
				upsertEnv(os.Environ(), "LLGO_GOROOT_HELPER="+helper),
				5*time.Second,
				"-test.run=^TestRunProgramRSSLimit$",
			)
			if err == nil || !strings.Contains(err.Error(), "RSS") {
				t.Fatalf("err=%v, want RSS limit error", err)
			}
			if elapsed >= 5*time.Second {
				t.Fatalf("elapsed=%s, memory limit did not terminate before timeout", elapsed)
			}
		})
	}
}

func TestValidateSystemMemoryState(t *testing.T) {
	guardTestTimeout(t)
	oldMemory := *flagMinMemPct
	oldSwap := *flagMinSwapMiB
	*flagMinMemPct = 15
	*flagMinSwapMiB = 512
	defer func() {
		*flagMinMemPct = oldMemory
		*flagMinSwapMiB = oldSwap
	}()

	if err := validateSystemMemoryState(systemMemoryState{freePercent: 20, swapFree: 1 << 30, swapPresent: true}); err != nil {
		t.Fatalf("healthy state rejected: %v", err)
	}
	if err := validateSystemMemoryState(systemMemoryState{freePercent: 10, swapFree: 1 << 30, swapPresent: true}); err == nil || !strings.Contains(err.Error(), "free memory") {
		t.Fatalf("low-memory err=%v", err)
	}
	if err := validateSystemMemoryState(systemMemoryState{freePercent: 20, swapFree: 128 << 20, swapPresent: true}); err == nil || !strings.Contains(err.Error(), "free swap") {
		t.Fatalf("low-swap err=%v", err)
	}
	if err := validateSystemMemoryState(systemMemoryState{freePercent: 20, swapPresent: false}); err != nil {
		t.Fatalf("swapless state rejected: %v", err)
	}
}

func TestRunGeneratedProgramUsesProvidedTimeout(t *testing.T) {
	guardTestTimeout(t)
	disableSystemMemoryLimits(t)
	dir := t.TempDir()
	tool := fakeToolPath(dir, "fake-timeout-tool")
	writeTimeoutFakeTool(t, tool)
	if err := os.WriteFile(filepath.Join(dir, "generated.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws := caseWorkspace{rootDir: dir, workDir: dir}
	// The build helper is intentionally trivial, but process startup can be
	// heavily delayed on a loaded CI host. Keep that setup budget independent
	// from the 50ms generated-program timeout this test actually verifies.
	_, _, exitCode, _, elapsed, err := runGeneratedProgram(ws, tool, os.Environ(), "generated.go", "fake", 30*time.Second, 50*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout")
	}
	if !strings.Contains(err.Error(), "timed out after 50ms") {
		t.Fatalf("err=%v, exitCode=%d, want timeout mentioning 50ms", err, exitCode)
	}
	if elapsed < 50*time.Millisecond {
		t.Fatalf("elapsed=%s, want >= 50ms", elapsed)
	}
}

func TestNormalizeOutputStripsLogTimestamp(t *testing.T) {
	guardTestTimeout(t)
	in := []byte("2026/03/13 00:56:11 listing stdlib export files: open : no such file or directory\n")
	got := string(normalizeOutput(in))
	want := "listing stdlib export files: open : no such file or directory\n"
	if got != want {
		t.Fatalf("normalizeOutput()=%q, want %q", got, want)
	}
}

func TestShardCases(t *testing.T) {
	guardTestTimeout(t)
	cases := []testCase{
		{RelPath: "a.go"},
		{RelPath: "b.go"},
		{RelPath: "c.go"},
		{RelPath: "d.go"},
		{RelPath: "e.go"},
	}
	got := shardCases(t, cases, 1, 3)
	want := []testCase{
		{RelPath: "b.go"},
		{RelPath: "e.go"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("shardCases()=%v, want %v", got, want)
	}
}

func TestDiscoverCasesSkipsMissingDir(t *testing.T) {
	guardTestTimeout(t)
	testRoot := t.TempDir()
	existingDir := filepath.Join(testRoot, "fixedbugs")
	if err := os.MkdirAll(existingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(existingDir, "case.go")
	if err := os.WriteFile(file, []byte("// run\n\npackage main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := discoverCases(t, testRoot, toolchainEnv{
		GOOS:       runtime.GOOS,
		GOARCH:     runtime.GOARCH,
		CGOEnabled: "1",
	}, []string{"fixedbugs", "internal/runtime/sys"}, nil, 0, loadDirectiveMode(t, "legacy"))
	want := []testCase{{
		RelPath:      "fixedbugs/case.go",
		Dir:          existingDir,
		FileName:     "case.go",
		Directive:    "run",
		DirectiveArg: []string{},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("discoverCases()=%v, want %v", got, want)
	}
}

func TestDiscoverCasesRunLikeModeIncludesDirectiveArgs(t *testing.T) {
	guardTestTimeout(t)
	testRoot := t.TempDir()
	dir := filepath.Join(testRoot, "fixedbugs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"run.go":       "// run -gcflags=-d=checkptr\n\npackage main\n",
		"runoutput.go": "// runoutput ./rotate.go\n\npackage main\n",
		"rundir.go":    "// rundir\n\npackage ignored\n",
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	got := discoverCases(t, testRoot, toolchainEnv{
		GOOS:       runtime.GOOS,
		GOARCH:     runtime.GOARCH,
		CGOEnabled: "1",
	}, []string{"fixedbugs"}, nil, 0, loadDirectiveMode(t, "runlike"))
	if len(got) != 3 {
		t.Fatalf("len(discoverCases())=%d, want 3", len(got))
	}
	if got[0].Directive != "rundir" && got[1].Directive != "rundir" && got[2].Directive != "rundir" {
		t.Fatalf("discoverCases()=%v, want rundir to be included", got)
	}
}

func TestDiscoverCasesCIModeExcludesBuildrundir(t *testing.T) {
	guardTestTimeout(t)
	testRoot := t.TempDir()
	dir := filepath.Join(testRoot, "fixedbugs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"run.go":        "// run arg1\n\npackage main\n",
		"race.go":       "// run -race\n\npackage main\n",
		"runoutput.go":  "// runoutput\n\npackage main\n",
		"rundir.go":     "// rundir\n\npackage ignored\n",
		"runindir.go":   "// runindir\n\npackage ignored\n",
		"buildrun.go":   "// buildrun\n\npackage main\n",
		"builddir.go":   "// buildrundir\n\npackage ignored\n",
		"errorcheck.go": "// errorcheckandrundir -1\n\npackage ignored\n",
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	got := discoverCases(t, testRoot, toolchainEnv{
		GOOS:       runtime.GOOS,
		GOARCH:     runtime.GOARCH,
		CGOEnabled: "1",
	}, []string{"fixedbugs"}, nil, 0, loadDirectiveMode(t, "ci"))

	if len(got) != 3 {
		t.Fatalf("len(discoverCases())=%d, want 3", len(got))
	}
	for _, tc := range got {
		switch tc.Directive {
		case "run", "runoutput", "buildrun":
		default:
			t.Fatalf("unexpected directive in ci mode: %q", tc.Directive)
		}
		if tc.FileName == "race.go" {
			t.Fatalf("ci mode unexpectedly included -race case: %+v", tc)
		}
	}
}

func TestParseDirectiveOptions(t *testing.T) {
	guardTestTimeout(t)
	opts, err := parseDirectiveOptions("runindir", []string{"-gomodversion", "1.23", "-goexperiment", "fieldtrack", "-ldflags", "-strictdups=2", "-w=0", "arg1"}, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if opts.GoModVersion != "1.23" {
		t.Fatalf("GoModVersion=%q, want 1.23", opts.GoModVersion)
	}
	if !reflect.DeepEqual(opts.ProgramArgs, []string{"arg1"}) {
		t.Fatalf("ProgramArgs=%v, want [arg1]", opts.ProgramArgs)
	}
	if !reflect.DeepEqual(opts.BuildFlags, []string{"-ldflags", "-strictdups=2 -w=0"}) {
		t.Fatalf("BuildFlags=%v", opts.BuildFlags)
	}
	if !reflect.DeepEqual(opts.ExtraEnv, []string{"GOEXPERIMENT=fieldtrack"}) {
		t.Fatalf("ExtraEnv=%v", opts.ExtraEnv)
	}
}

func TestParseCompilerDirectiveOptions(t *testing.T) {
	guardTestTimeout(t)
	opts, err := parseDirectiveOptions("errorcheck", []string{
		"-0", "-lang=go1.17", "-N", "-goexperiment", "fieldtrack",
	}, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if opts.WantError {
		t.Fatal("WantError=true, want false after -0")
	}
	if !reflect.DeepEqual(opts.CompilerFlags, []string{"-lang=go1.17", "-N"}) {
		t.Fatalf("CompilerFlags=%v", opts.CompilerFlags)
	}
	if len(opts.BuildFlags) != 0 {
		t.Fatalf("BuildFlags=%v, want none", opts.BuildFlags)
	}
	if !reflect.DeepEqual(opts.ExtraEnv, []string{"GOEXPERIMENT=fieldtrack"}) {
		t.Fatalf("ExtraEnv=%v", opts.ExtraEnv)
	}
}

func TestParseRundirCompilerAndLinkerFlags(t *testing.T) {
	guardTestTimeout(t)
	opts, err := parseDirectiveOptions("rundir", []string{"-N", "-ldflags", "-w", "-strictdups=2"}, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(opts.CompilerFlags, []string{"-N"}) {
		t.Fatalf("CompilerFlags=%v", opts.CompilerFlags)
	}
	if !reflect.DeepEqual(opts.LinkerFlags, []string{"-w", "-strictdups=2"}) {
		t.Fatalf("LinkerFlags=%v", opts.LinkerFlags)
	}
}

func TestDirectoryBuildFlagsMatchGoFlagShape(t *testing.T) {
	guardTestTimeout(t)
	goFlags, llgoFlags := directoryBuildFlags(directiveOptions{
		CompilerFlags: []string{"-N", "-l=4"},
		LinkerFlags:   []string{"-strictdups=2", "-w=0"},
	})
	want := []string{"-gcflags=-N -l=4", "-ldflags=-strictdups=2 -w=0"}
	if !reflect.DeepEqual(goFlags, want) {
		t.Fatalf("goFlags=%v, want %v", goFlags, want)
	}
	if !reflect.DeepEqual(llgoFlags, want) {
		t.Fatalf("llgoFlags=%v, want %v", llgoFlags, want)
	}
}

func TestCheckExpectedErrors(t *testing.T) {
	guardTestTimeout(t)
	file := filepath.Join(t.TempDir(), "case.go")
	src := `package p
var _ = missing // ERROR "undefined: missing"
`
	if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	output := file + ":2:9: undefined: missing\n"
	if err := checkExpectedErrors(output, file, "case.go"); err != nil {
		t.Fatal(err)
	}
}

func TestCheckExpectedErrorsReportsMissingDiagnostic(t *testing.T) {
	guardTestTimeout(t)
	file := filepath.Join(t.TempDir(), "case.go")
	src := `package p
var _ = missing // ERROR "undefined: missing"
`
	if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	err := checkExpectedErrors("", file, "case.go")
	if err == nil || !strings.Contains(err.Error(), "missing error") {
		t.Fatalf("err=%v, want missing error", err)
	}
}

func TestCheckExpectedErrorsPreservesFrontendWording(t *testing.T) {
	guardTestTimeout(t)
	tests := []struct {
		name, message, pattern string
	}{
		{"raw field suggestion", "unknown field DoneChan in struct literal of type http.Server, but does have unexported doneChan", `^unknown field DoneChan in struct literal of type http.Server, but does have unexported doneChan$`},
		{"raw unexported selector", "s.doneChan undefined (cannot refer to unexported field doneChan)", `^s.doneChan undefined [(]cannot refer to unexported field doneChan[)]$`},
		{"raw nearby field", "i1.floats undefined (type it has no field or method floats, but does have field Floats)", `^i1.floats undefined [(]type it has no field or method floats, but does have field Floats[)]$`},
		{"raw label", "label L declared and not used", `^label L declared and not used$`},
		{"quoted field fallback", "unknown field 'foo' in struct literal of type struct{}", `^unknown field foo in struct literal of type struct[{][}]$`},
		{"quoted unicode field fallback", "unknown field '字段' in struct literal of type T", `^unknown field 字段 in struct literal of type T$`},
		{"normalized field fallback", "unknown field foo in struct literal of type T", `^unknown field 'foo' in struct literal of type T$`},
		{"normalized selector fallback", "s.doneChan undefined (cannot refer to unexported field doneChan)", `^s.doneChan undefined [(]cannot refer to unexported field or method doneChan[)]$`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "case.go")
			source := fmt.Sprintf("package p\nvar _ = 0 // ERROR \"%s\"\n", tt.pattern)
			if err := os.WriteFile(file, []byte(source), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := checkExpectedErrors(file+":2: "+tt.message, file, "case.go"); err != nil {
				t.Fatal(err)
			}
			if err := checkExpectedErrors(file+":2: unrelated diagnostic", file, "case.go"); err == nil {
				t.Fatal("unrelated diagnostic satisfied ERROR")
			}
			if err := checkExpectedErrors(file+":3: "+tt.message, file, "case.go"); err == nil {
				t.Fatal("diagnostic on a different line satisfied ERROR")
			}
		})
	}
}

func TestCheckExpectedErrorsNormalizesLexicalDiagnostics(t *testing.T) {
	guardTestTimeout(t)
	file := filepath.Join(t.TempDir(), "case.go")
	src := `package p
var _ = 0 // ERROR "newline in string"
var _ = 0 // ERROR "newline in rune literal"
var _ = 0 // ERROR "string not terminated"
var _ = 0 // ERROR "invalid character .* in identifier"
var _ = 0 // ERROR "identifier cannot begin with digit"
var _ = 0 // ERROR "oct|char"
var _ = 0 // ERROR "hexadecimal literal has no digits"
var _ = 0 // ERROR "empty rune literal"
var _ = 0 // ERROR "mantissa requires a 'p' exponent"
`
	if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	output := strings.Join([]string{
		file + ":2: string literal not terminated",
		file + ":2: invalid import path (invalid syntax)",
		file + ":2: malformed constant: \"",
		file + ":3: rune literal not terminated",
		file + ":3: malformed constant: '",
		file + ":4: raw string literal not terminated",
		file + ":4: expected '}', found 'EOF'",
		file + ":4: malformed constant: `",
		file + ":5: invalid character U+229B '⊛' in identifier",
		file + ":5: expected type, found 'ILLEGAL'",
		file + ":5: illegal character U+229B '⊛'",
		file + ":6: identifier cannot begin with digit U+06F6 '۶'",
		file + ":6: expected 'IDENT', found 'ILLEGAL'",
		file + ":6: illegal character U+06F6 '۶'",
		file + ":7: invalid character '\\'' in octal escape",
		file + ":7: malformed constant: '\\0'",
		file + ":8: hexadecimal literal has no digits",
		file + ":8: malformed constant: 0x",
		file + ":9: empty rune literal or unescaped '",
		file + ":9: syntax error: unexpected literal after top level declaration",
		file + ":9: illegal rune literal",
		file + ":10: hexadecimal mantissa requires a 'p' exponent",
		file + ":10: 0x1.0 (untyped float constant 1) is not used",
	}, "\n")
	if err := checkExpectedErrors(output, file, "case.go"); err != nil {
		t.Fatal(err)
	}
}

func TestCheckExpectedErrorsDiscardsPairedMissingCommaDiagnostics(t *testing.T) {
	guardTestTimeout(t)
	tests := []struct {
		name      string
		source    string
		line      int
		primary   string
		secondary string
	}{
		{
			name: "composite literal",
			source: `package p
var _ = []int{
	3 // ERROR "need trailing comma before newline in composite literal|possibly missing comma or }"
}
`,
			line:      3,
			primary:   "syntax error: unexpected newline in composite literal; possibly missing comma or }",
			secondary: "missing ',' before newline in composite literal",
		},
		{
			name: "parameter list",
			source: `package p
func f(x int /* // GC_ERROR "unexpected newline"

*/) // GCCGO_ERROR "expected .*\).*|expected declaration"
`,
			line:      2,
			primary:   "syntax error: unexpected newline in parameter list; possibly missing comma or )",
			secondary: "missing ',' before newline in parameter list",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "case.go")
			if err := os.WriteFile(file, []byte(tt.source), 0o644); err != nil {
				t.Fatal(err)
			}
			output := fmt.Sprintf("%s:%d: %s\n%s:%d: %s\n", file, tt.line, tt.primary, file, tt.line, tt.secondary)
			if err := checkExpectedErrors(output, file, "case.go"); err != nil {
				t.Fatal(err)
			}
			if err := checkExpectedErrors(fmt.Sprintf("%s:%d: %s\n", file, tt.line, tt.secondary), file, "case.go"); err == nil {
				t.Fatal("secondary diagnostic passed without its primary")
			}
			wrongLine := fmt.Sprintf("%s:%d: %s\n%s:%d: %s\n", file, tt.line, tt.primary, file, tt.line+1, tt.secondary)
			if err := checkExpectedErrors(wrongLine, file, "case.go"); err == nil || !strings.Contains(err.Error(), tt.secondary) {
				t.Fatalf("secondary diagnostic on another line was discarded: %v", err)
			}
			if got := parserRecoverySecondaries(tt.primary + "."); got != nil {
				t.Fatalf("near-match primary activated parser recovery: %v", got)
			}
		})
	}
}

func TestCheckExpectedErrorsKeepsUnrelatedDiagnostics(t *testing.T) {
	guardTestTimeout(t)
	tests := []struct {
		name   string
		src    string
		output func(string) string
	}{
		{
			name: "same line non-recovery",
			src:  "package p\nvar _ = 0 // ERROR \"unknown escape\"\n",
			output: func(file string) string {
				return file + ":2: unknown escape\n" + file + ":2: undefined: still_reported\n"
			},
		},
		{
			name: "different line recovery",
			src:  "package p\nvar _ = 0 // ERROR \"unknown escape\"\nvar _ = 0\n",
			output: func(file string) string {
				return file + ":2: unknown escape\n" + file + ":3: malformed constant: 0x\n"
			},
		},
		{
			name: "unscoped invalid character",
			src:  "package p\nvar _ = 0 // ERROR \"invalid character U\\+003F\"\n",
			output: func(file string) string {
				return file + ":2: invalid character U+003F '?'\n" +
					file + ":2: expected 'IDENT', found 'ILLEGAL'\n" +
					file + ":2: illegal character U+003F '?'\n"
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "case.go")
			if err := os.WriteFile(file, []byte(tt.src), 0o644); err != nil {
				t.Fatal(err)
			}
			err := checkExpectedErrors(tt.output(file), file, "case.go")
			if err == nil || !strings.Contains(err.Error(), "unmatched errors") {
				t.Fatalf("err=%v, want unmatched errors", err)
			}
		})
	}
}

func TestCheckExpectedErrorsDiscardsExactParserPair(t *testing.T) {
	guardTestTimeout(t)
	file := filepath.Join(t.TempDir(), "case.go")
	src := "package p\nfunc f() {\n\tif a := 10 { // ERROR \"cannot use a := 10 as value\"\n\t}\n}\n"
	if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	primary := file + ":3: syntax error: cannot use a := 10 as value"
	secondary := file + ":3: expected boolean expression, found assignment (missing parentheses around composite literal?)"
	if err := checkExpectedErrors(primary+"\n"+secondary, file, "case.go"); err != nil {
		t.Fatal(err)
	}
	if err := checkExpectedErrors(primary+"\n"+secondary+"\n"+file+":4: undefined: extra", file, "case.go"); err == nil || !strings.Contains(err.Error(), "undefined: extra") {
		t.Fatalf("err=%v, want unrelated diagnostic to remain", err)
	}
	for _, nearMatch := range []string{
		"syntax error: cannot use a := 10 as value.",
		"syntax error: cannot use d := 10 as value",
	} {
		if got := parserRecoverySecondaries(nearMatch); got != nil {
			t.Fatalf("near-match %q activated parser recovery: %v", nearMatch, got)
		}
	}
}

func TestCheckExpectedErrorsScopesImportAlias(t *testing.T) {
	guardTestTimeout(t)
	tests := []struct {
		name, src string
		wantOK    bool
	}{
		{"parenthesized import", "package p\nimport (\n\t\"io\", // ERROR \"unexpected comma\"\n)\n", true},
		{"outside import", "package p\n\nvar _ = 0 // ERROR \"unexpected comma\"\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "case.go")
			if err := os.WriteFile(file, []byte(tt.src), 0o644); err != nil {
				t.Fatal(err)
			}
			err := checkExpectedErrors(file+":3: expected ';', found ','", file, "case.go")
			if tt.wantOK && err != nil || !tt.wantOK && (err == nil || !strings.Contains(err.Error(), "no match")) {
				t.Fatalf("err=%v, wantOK=%v", err, tt.wantOK)
			}
		})
	}
}

func TestDiscardPairedParserDiagnosticsIsExactMultiset(t *testing.T) {
	guardTestTimeout(t)
	dir := t.TempDir()
	fileA := filepath.Join(dir, "a", "case.go")
	fileB := filepath.Join(dir, "b", "case.go")
	resolver := newDiagnosticPathResolver([]diagnosticSource{
		{full: fileA, short: "a.go"}, {full: fileB, short: "b.go"},
	})
	secondary := "expected boolean expression, found assignment (missing parentheses around composite literal?)"
	exact := fileA + ":2: " + secondary
	wrongLine := fileA + ":3: " + secondary
	wrongFile := fileB + ":2: " + secondary
	similar := exact + " extra"
	pairs := []parserRecoveryPair{{
		file: canonicalDiagnosticPath(fileA), line: 2, secondaries: []string{secondary},
	}}
	got := discardPairedParserDiagnostics([]string{exact, exact, wrongLine, wrongFile, similar}, resolver, pairs)
	want := []string{exact, wrongLine, wrongFile, similar}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("discardPairedParserDiagnostics()=%v, want %v", got, want)
	}
}

func TestPreferSpecificDiagnostics(t *testing.T) {
	guardTestTimeout(t)
	got := preferSpecificDiagnostics([]string{
		"case.go:18:16: requires go1.22 or later (file declares go1.21)",
		"/tmp/case.go:18: requires go1.22 or later",
		"case.go:19: a different error",
		"/tmp/left/case.go:20: same text",
		"/tmp/right/case.go:20: same text",
	})
	want := []string{
		"case.go:18:16: requires go1.22 or later (file declares go1.21)",
		"case.go:19: a different error",
		"/tmp/left/case.go:20: same text",
		"/tmp/right/case.go:20: same text",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("preferSpecificDiagnostics()=%v, want %v", got, want)
	}
}

func TestNormalizeCompilerDiagnosticMessage(t *testing.T) {
	guardTestTimeout(t)
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "continue", in: "continue not in for statement", want: "continue is not in a loop"},
		{name: "break", in: "break not in for, switch, or select statement", want: "break is not in a loop, switch, or select"},
		{name: "range count", in: "expected at most 2 expressions", want: "range clause permits at most two iteration variables"},
		{name: "type switch", in: "invalid syntax tree: incorrect form of type switch guard", want: "invalid variable name in type switch guard"},
		{
			name: "non-canonical import",
			in:   `non-canonical import path "unicode//utf8": should be "unicode/utf8"`,
			want: `non-canonical import path "unicode//utf8" (should be "unicode/utf8")`,
		},
		{
			name: "unexported struct field",
			in:   "cannot refer to unexported field doneChan in struct literal of type f1.Foo",
			want: "cannot refer to unexported field 'doneChan' in struct literal of type f1.Foo",
		},
		{
			name: "unknown struct field",
			in:   "unknown field DoneChan in struct literal of type f1.Foo, but does have unexported doneChan",
			want: "unknown field 'DoneChan' in struct literal of type f1.Foo (but does have unexported doneChan)",
		},
		{
			name: "unexported selector",
			in:   "f.doneChan undefined (cannot refer to unexported field doneChan)",
			want: "f.doneChan undefined (cannot refer to unexported field or method doneChan)",
		},
		{
			name: "nearby selector",
			in:   "f.name undefined (type f1.Foo has no field or method name, but does have field Name)",
			want: "f.name undefined (type f1.Foo has no field or method name, but does have Name)",
		},
		{name: "initialization", in: "initialization cycle for a", want: "initialization cycle for a"},
		{name: "goto position", in: "goto L jumps over variable declaration at line 43", want: "goto jumps over declaration"},
		{name: "unused label", in: "label L declared and not used", want: "label L defined and not used"},
		{name: "duplicate label", in: "label L already declared", want: "label L already defined"},
		{name: "missing label", in: "label L not declared", want: "label L not defined"},
		{
			name: "assignment type",
			in:   "cannot use complex(1, 2) (value of type complex128) as int value in variable declaration",
			want: "cannot use complex(1, 2) (value of type complex128) as type int in variable declaration",
		},
		{name: "different range count", in: "expected at most 3 expressions", want: "expected at most 3 expressions"},
		{name: "goto without position", in: "goto L jumps over variable declaration", want: "goto L jumps over variable declaration"},
		{name: "non-declaration assignment", in: "cannot use x as int value in argument", want: "cannot use x as int value in argument"},
		{name: "invalid import quote", in: `non-canonical import path "\x": should be "good"`, want: `non-canonical import path "\x": should be "good"`},
		{name: "non-struct field", in: "unknown field value in map literal", want: "unknown field value in map literal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeCompilerDiagnosticMessage(tt.in); got != tt.want {
				t.Fatalf("normalizeCompilerDiagnosticMessage(%q)=%q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestMatchesExpectedDiagnosticGoTypesAliases(t *testing.T) {
	guardTestTimeout(t)
	tests := []struct {
		name     string
		expected string
		message  string
	}{
		{
			name:     "unquoted blank struct field",
			expected: `unknown field _ in struct literal of type T`,
			message:  `unknown field '_' in struct literal of type T`,
		},
		{
			name:     "qualified nearby field",
			expected: `type it .* field or method floats, but does have field Floats`,
			message:  `i1.floats undefined (type it has no field or method floats, but does have Floats)`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !matchesExpectedDiagnostic(regexp.MustCompile(tt.expected), tt.message) {
				t.Fatalf("matchesExpectedDiagnostic(%q, %q)=false, want true", tt.expected, tt.message)
			}
		})
	}
}

func TestCheckExpectedErrorsFiltersDeterministicSecondaryDiagnostics(t *testing.T) {
	guardTestTimeout(t)
	tests := []struct {
		name   string
		source string
		output string
	}{
		{
			name: "initialization summary",
			source: `package p
var a = b // ERROR "a refers to b\n.*b refers to a|initialization loop"
var b = a
`,
			output: "case.go:2: initialization cycle for a\ncase.go:2: a refers to b\n\tcase.go:3: b refers to a\n",
		},
		{
			name: "unused invalid label",
			source: `package p
func f() {
L:
	break L // ERROR "invalid break label L"
}
`,
			output: "case.go:4: invalid break label L\ncase.go:3: label L declared and not used\n",
		},
		{
			name: "invalid type expression",
			source: `package p
var _ = Missing // ERROR "undefined: Missing"
`,
			output: "case.go:2: undefined: Missing\ncase.go:2: Missing (type) is not an expression\n",
		},
		{
			name: "inferred array after parenthesized type",
			source: `package p
var _ = ([...]int){} // ERROR "parenthesize"
`,
			output: "case.go:2: cannot parenthesize type in composite literal\ncase.go:2: invalid use of [...] array (outside a composite literal)\n",
		},
		{
			name: "channel range arity",
			source: `package p
var _ = 0 // ERROR "range over .* permits only one iteration variable"
`,
			output: "case.go:2: range over ch (variable of type chan int) permits only one iteration variable\ncase.go:2: expected at most 2 expressions\n",
		},
		{
			name: "recursive type summary",
			source: `package p
type I interface{} // ERROR "invalid recursive type I\n\tcase.go:2:.*I refers to I"
`,
			output: "case.go:2: invalid recursive type I\ncase.go:2: invalid recursive type I\n\tcase.go:2: I refers to I\n",
		},
		{
			name: "error limit",
			source: `package p
var _ = a // ERROR "undefined: a" "too many errors"
var _ = b
`,
			output: "case.go:2: undefined: a\ncase.go:2: too many errors\ncase.go:3: undefined: b\n",
		},
		{
			name: "unused names in invalid go statement",
			source: `package p
import "fmt"
func f() {
	go func() { fmt.Println() } // ERROR "must be function call"
}
`,
			output: "case.go:4: expression in go must be function call\ncase.go:2: \"fmt\" imported and not used\n",
		},
		{
			name: "unused local in invalid go statement",
			source: `package p
func f() {
	var i int
	go func() { _ = i } // ERROR "must be function call"
}
`,
			output: "case.go:4: expression in go must be function call\ncase.go:3: declared and not used: i\n",
		},
		{
			name: "contextual integer shift",
			source: `package p
var x int
var _ = missing // ERROR "undefined: missing"
func f(s uint) {
	x = (1. << s) << (1 << s)
}
`,
			output: "case.go:3: undefined: missing\ncase.go:5: invalid operation: shifted operand (1. << s) (untyped float value) must be integer\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "case.go")
			if err := os.WriteFile(file, []byte(tt.source), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := checkExpectedErrors(tt.output, file, "case.go"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCheckExpectedErrorsKeepsUnrelatedTypeDiagnostics(t *testing.T) {
	guardTestTimeout(t)
	tests := []struct {
		name   string
		source string
		output string
	}{
		{
			name: "unrelated",
			source: `package p
var _ = missing // ERROR "undefined: missing"
var _ = other
`,
			output: "case.go:2: undefined: missing\ncase.go:3: unrelated diagnostic\n",
		},
		{
			name: "unused import not referenced by primary",
			source: `package p
import "math"
func f() {
	go func() { fmt.Println() } // ERROR "must be function call"
}
`,
			output: "case.go:4: expression in go must be function call\ncase.go:2: \"math\" imported and not used\n",
		},
		{
			name: "same label in different functions",
			source: `package p
func first() {
L:
	break L // ERROR "invalid break label L"
}
func second() {
L:
}
`,
			output: "case.go:4: invalid break label L\ncase.go:7: label L declared and not used\n",
		},
		{
			name: "same local name in different functions",
			source: `package p
var i int
func first() {
	go func() { _ = i } // ERROR "must be function call"
}
func second() {
	var i int
}
`,
			output: "case.go:4: expression in go must be function call\ncase.go:7: declared and not used: i\n",
		},
		{
			name: "shift without integer context",
			source: `package p
var x float64
var _ = missing // ERROR "undefined: missing"
func f(s uint) {
	x = (1. << s) << (1 << s)
}
`,
			output: "case.go:3: undefined: missing\ncase.go:5: invalid operation: shifted operand (1. << s) (untyped float value) must be integer\n",
		},
		{
			name: "shift with integer in different function",
			source: `package p
var _ = missing // ERROR "undefined: missing"
func first() {
	var x int
	_ = x
}
func second(s uint) {
	x = (1. << s) << (1 << s)
}
`,
			output: "case.go:2: undefined: missing\ncase.go:8: invalid operation: shifted operand (1. << s) (untyped float value) must be integer\n",
		},
		{
			name: "shift with integer in sibling block",
			source: `package p
var _ = missing // ERROR "undefined: missing"
func f(s uint) {
	{
		var x int
		_ = x
	}
	x = (1. << s) << (1 << s)
}
`,
			output: "case.go:2: undefined: missing\ncase.go:8: invalid operation: shifted operand (1. << s) (untyped float value) must be integer\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "case.go")
			if err := os.WriteFile(file, []byte(tt.source), 0o644); err != nil {
				t.Fatal(err)
			}
			err := checkExpectedErrors(tt.output, file, "case.go")
			if err == nil || !strings.Contains(err.Error(), "unmatched errors") {
				t.Fatalf("err=%v, want unmatched error", err)
			}
		})
	}
}

func TestCheckExpectedErrorsSeparatesSameBasenameSources(t *testing.T) {
	guardTestTimeout(t)
	root := t.TempDir()
	leftDir := filepath.Join(root, "left")
	rightDir := filepath.Join(root, "right")
	if err := os.MkdirAll(leftDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rightDir, 0o755); err != nil {
		t.Fatal(err)
	}
	left := filepath.Join(leftDir, "case.go")
	right := filepath.Join(rightDir, "case.go")
	if err := os.WriteFile(left, []byte("package p\nvar _ = left // ERROR \"undefined: left\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(right, []byte("package p\nvar _ = right // ERROR \"undefined: right\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	output := left + ":2: undefined: left\n" + right + ":2: undefined: right\n"
	err := checkExpectedErrorsForFiles(output, []diagnosticSource{
		{full: left, short: "left/case.go"},
		{full: right, short: "right/case.go"},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSecondaryDiagnosticsDoNotCrossSameBasenameSources(t *testing.T) {
	guardTestTimeout(t)
	root := t.TempDir()
	left := filepath.Join(root, "left", "case.go")
	right := filepath.Join(root, "right", "case.go")
	for _, file := range []string{left, right} {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	leftSource := `package p
func first() {
L:
	break L // ERROR "invalid break label L"
}
`
	rightSource := `package p
func second() {
L:
	_ = 0
}
var _ = missing // ERROR "undefined: missing"
`
	if err := os.WriteFile(left, []byte(leftSource), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(right, []byte(rightSource), 0o644); err != nil {
		t.Fatal(err)
	}
	output := left + ":4: invalid break label L\n" +
		right + ":6: undefined: missing\n" +
		right + ":3: label L declared and not used\n"
	err := checkExpectedErrorsForFiles(output, []diagnosticSource{
		{full: left, short: "left/case.go"},
		{full: right, short: "right/case.go"},
	})
	if err == nil || !strings.Contains(err.Error(), "right/case.go:3") {
		t.Fatalf("err=%v, want unmatched right/case.go diagnostic", err)
	}
}

func TestSplitSourceFiles(t *testing.T) {
	guardTestTimeout(t)
	files, args := splitSourceFiles("index0.go", []string{"./index.go", "arg1", "arg2"})
	if !reflect.DeepEqual(files, []string{"index0.go", "index.go"}) {
		t.Fatalf("files=%v, want [index0.go index.go]", files)
	}
	if !reflect.DeepEqual(args, []string{"arg1", "arg2"}) {
		t.Fatalf("args=%v, want [arg1 arg2]", args)
	}
}

func TestToolchainGoCommand(t *testing.T) {
	guardTestTimeout(t)
	goroot := filepath.Join("toolchains", "go1.26.5")
	for _, tc := range []struct {
		goos string
		name string
	}{
		{goos: "linux", name: "go"},
		{goos: "darwin", name: "go"},
		{goos: "windows", name: "go.exe"},
	} {
		got := toolchainGoCommand(goroot, tc.goos)
		want := filepath.Join(goroot, "bin", tc.name)
		if got != want {
			t.Errorf("toolchainGoCommand(%q, %q) = %q, want %q", goroot, tc.goos, got, want)
		}
	}
}

func TestNeedsExternalCgoBaseline(t *testing.T) {
	guardTestTimeout(t)
	dir := t.TempDir()
	cgoFile := filepath.Join(dir, "cgo.go")
	if err := os.WriteFile(cgoFile, []byte("package main\nimport _ \"runtime/cgo\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	plainFile := filepath.Join(dir, "plain.go")
	if err := os.WriteFile(plainFile, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	invalidFile := filepath.Join(dir, "invalid.go")
	if err := os.WriteFile(invalidFile, []byte("package main\nimport (\"fmt\", \"os\")\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		goos   string
		goarch string
		file   string
		want   bool
	}{
		{name: "windows arm64 cgo", goos: "windows", goarch: "arm64", file: "cgo.go", want: true},
		{name: "windows amd64 cgo", goos: "windows", goarch: "amd64", file: "cgo.go"},
		{name: "linux arm64 cgo", goos: "linux", goarch: "arm64", file: "cgo.go"},
		{name: "windows arm64 plain", goos: "windows", goarch: "arm64", file: "plain.go"},
		{name: "windows arm64 invalid syntax", goos: "windows", goarch: "arm64", file: "invalid.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := needsExternalCgoBaseline(tc.goos, tc.goarch, testCase{
				RelPath:  tc.file,
				Dir:      dir,
				FileName: tc.file,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("needsExternalCgoBaseline() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRunSingleFileCaseExcludesUnlistedSiblings(t *testing.T) {
	guardTestTimeout(t)
	disableSystemMemoryLimits(t)
	repoRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoRoot, "go.mod"), []byte("module example.com/llgo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "case.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "generator.c"), []byte("this is not valid C\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	llgoTool := fakeToolPath(t.TempDir(), "fake-llgo")
	writeSiblingScanningFakeTool(t, llgoTool)
	goTool := filepath.Join(runtime.GOROOT(), "bin", "go")
	if runtime.GOOS == "windows" {
		goTool += ".exe"
	}
	// buildrun exercises the same named-file staging without depending on a
	// GOROOT/test directory, which downloaded toolchain modules may omit.
	tc := testCase{RelPath: "case.go", Dir: srcDir, FileName: "case.go", Directive: "buildrun"}
	opts := directiveOptions{Timeout: 30 * time.Second}
	if err := runSingleFileCase(t, repoRoot, runtime.GOROOT(), goTool, llgoTool, tc, opts, 30*time.Second); err != nil {
		t.Fatal(err)
	}
}

func writeSiblingScanningFakeTool(t *testing.T, path string) {
	t.Helper()
	sourcePath := path + ".go"
	source := `package main

import "os"

func main() {
	if len(os.Args) == 1 {
		return
	}
	if _, err := os.Stat("generator.c"); err == nil {
		os.Exit(21)
	}
	out := ""
	for i := 1; i+1 < len(os.Args); i++ {
		if os.Args[i] == "-o" {
			out = os.Args[i+1]
			break
		}
	}
	if out == "" {
		os.Exit(22)
	}
	data, err := os.ReadFile(os.Args[0])
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(out, data, 0755); err != nil {
		panic(err)
	}
}
`
	if err := os.WriteFile(sourcePath, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", path, sourcePath)
	// The helper is a standalone file. Build it outside the repository module
	// so older target toolchains do not parse the compiler's newer go.mod.
	cmd.Dir = filepath.Dir(sourcePath)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build sibling-scanning fake tool: %v\n%s", err, output)
	}
}

func TestEnsureModuleWorkspace(t *testing.T) {
	guardTestTimeout(t)
	dir := t.TempDir()
	if err := ensureModuleWorkspace(dir, "llgo-goroot-runoutput", "1.14"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	want := "module llgo-goroot-runoutput\ngo 1.14\n"
	if string(data) != want {
		t.Fatalf("go.mod=%q, want %q", data, want)
	}
}

func TestRunOutputCaseGeneratesWithBaselineGoOnly(t *testing.T) {
	guardTestTimeout(t)
	disableSystemMemoryLimits(t)
	dir := t.TempDir()
	repoRoot := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repoRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "go.mod"), []byte("module example.com/llgo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	goroot := filepath.Join(dir, "goroot")
	if err := os.MkdirAll(goroot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goroot, "VERSION"), []byte("go1.24.11\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srcDir := filepath.Join(dir, "test", "fixedbugs")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "case.go"), []byte("// runoutput\n\npackage main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(dir, "tools.log")
	goTool := fakeToolPath(dir, "fake-go")
	llgoTool := fakeToolPath(dir, "fake-llgo")
	writeRunOutputFakeTool(t, goTool, logPath, true)
	writeRunOutputFakeTool(t, llgoTool, logPath, false)

	tc := testCase{
		RelPath:   "fixedbugs/case.go",
		Dir:       srcDir,
		FileName:  "case.go",
		Directive: "runoutput",
	}
	opts := directiveOptions{Timeout: 30 * time.Second}
	if err := runOutputCase(t, repoRoot, goroot, goTool, llgoTool, tc, opts, 30*time.Second); err != nil {
		t.Fatal(err)
	}

	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	log := string(logData)
	if !strings.Contains(log, goTool+" run case.go") {
		t.Fatalf("fake go generator was not run; log:\n%s", log)
	}
	if strings.Contains(log, llgoTool+" run") {
		t.Fatalf("fake llgo should not run the runoutput generator; log:\n%s", log)
	}
	if !strings.Contains(log, goTool+" build -o") || !strings.Contains(log, llgoTool+" build -o") {
		t.Fatalf("generated source was not built by both tools; log:\n%s", log)
	}
}

func fakeToolPath(dir, name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(dir, name)
}

func disableSystemMemoryLimits(t *testing.T) {
	t.Helper()
	oldMemory := *flagMinMemPct
	oldSwap := *flagMinSwapMiB
	*flagMinMemPct = 0
	*flagMinSwapMiB = 0
	t.Cleanup(func() {
		*flagMinMemPct = oldMemory
		*flagMinSwapMiB = oldSwap
	})
}

func TestToolchainGoModVersion(t *testing.T) {
	guardTestTimeout(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "VERSION"), []byte("go1.24.11\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := toolchainGoModVersion(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != "1.24" {
		t.Fatalf("toolchainGoModVersion()=%q, want 1.24", got)
	}
}

func TestStageRundirLayoutRewritesRelativeImports(t *testing.T) {
	guardTestTimeout(t)
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "a.go"), []byte("package a\nconst X = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "b.go"), []byte("package b\nimport \"./a\"\nconst Y = a.X\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte("package main\nimport \"./b\"\nfunc main(){_ = b.Y}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "helper_test.go"), []byte("package main\nfunc helper() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "external.go"), []byte("package external\nfunc Missing()\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dstDir := t.TempDir()
	if err := stageRundirLayout(dstDir, srcDir, false); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "b", "b.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "\"test/a\"") {
		t.Fatalf("rewritten file=%q, want import test/a", got)
	}
	got, err = os.ReadFile(filepath.Join(dstDir, "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "\"test/b\"") {
		t.Fatalf("rewritten file=%q, want import test/b", got)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "helper_testdir.go")); err != nil {
		t.Fatalf("stage _test.go as ordinary source: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "testdir_empty.s")); err != nil {
		t.Fatalf("stage empty assembly source for missing function body: %v", err)
	}
}
