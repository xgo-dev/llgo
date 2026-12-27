package goroot

import (
	"bytes"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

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
	const wantReason = "not applicable: this case asserts cmd/compile write-barrier insertion and elimination diagnostics; LLGo uses LLVM with its own shadow-stack GC lowering and does not reproduce cmd/compile write-barrier diagnostic messages, so reproducing those diagnostics is not an LLGo compatibility goal"
	cfg := notApplicableConfig{
		Entries: []xfailEntry{{
			Directive: "errorcheck",
			Case:      "writebarrier.go",
			Reason:    wantReason,
		}},
	}
	tc := testCase{RelPath: "writebarrier.go", Directive: "errorcheck"}
	match, reason := cfg.Match("go1.27.0", "darwin/arm64", tc)
	if !match {
		t.Fatal("expected global not-applicable match")
	}
	if reason != wantReason {
		t.Fatalf("reason=%q, want %q", reason, wantReason)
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
		{RelPath: "fixedbugs/issue75764.go", Directive: "run"},
		{RelPath: "finprofiled.go", Directive: "run"},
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
		{version: "go1.27.0", platform: "js/wasm", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "wasip1/wasm", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "windows-msvc/amd64", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "windows-mingw/amd64", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "windows-msvc/arm64", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "windows-msvc/386", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "darwin/arm64", tc: testCase{RelPath: "fixedbugs/issue15281.go", Directive: "run"}},
		{version: "go1.27.0", platform: "darwin/arm64", tc: testCase{RelPath: "fixedbugs/issue27518b.go", Directive: "run"}},
		{version: "go1.27.0", platform: "darwin/arm64", tc: testCase{RelPath: "fixedbugs/issue32477.go", Directive: "run"}},
		{version: "go1.27.0", platform: "darwin/arm64", tc: testCase{RelPath: "fixedbugs/issue46725.go", Directive: "run"}},
		{version: "go1.27.0", platform: "darwin/arm64", tc: testCase{RelPath: "fixedbugs/issue57823.go", Directive: "run"}},
		{version: "go1.27.0", platform: "darwin/arm64", tc: testCase{RelPath: "stackobj.go", Directive: "run"}},
		{version: "go1.27.0", platform: "darwin/arm64", tc: testCase{RelPath: "stackobj3.go", Directive: "run"}},
		{version: "go1.27.0", platform: "darwin/arm64", tc: testCase{RelPath: "fixedbugs/issue45045.go", Directive: "run"}},
		{version: "go1.27.0", platform: "darwin/arm64", tc: testCase{RelPath: "fixedbugs/issue54343.go", Directive: "run"}},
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
		{version: "go1.27.0", platform: "darwin/arm64", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
		{version: "go1.27.0", platform: "darwin/amd64", tc: testCase{RelPath: "heapsampling.go", Directive: "run"}},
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

func TestFormerHostSkipGoroutineCasesAreEnabled(t *testing.T) {
	repo := repoRoot(t)
	cfg := loadXFailConfig(t, repo, filepath.Join("test", "goroot", "xfail.yaml"))
	notApplicable := loadNotApplicableConfig(t, repo, filepath.Join("test", "goroot", "notapplicable.yaml"))
	for _, casePath := range []string{"fixedbugs/issue16016.go", "chan/goroutines.go", "chanlinear.go"} {
		tc := testCase{RelPath: casePath, Directive: "run"}
		for _, target := range []struct {
			version  string
			platform string
		}{
			{version: "go1.26.7", platform: "linux/amd64"},
			{version: "go1.27.0", platform: "darwin/arm64"},
			{version: "go1.27.0", platform: "windows-msvc/386"},
		} {
			if match, reason := cfg.MatchHostSkip(target.version, target.platform, tc); match {
				t.Errorf("%s still matches host skip for %s/%s: %s", casePath, target.version, target.platform, reason)
			}
			if match, reason := cfg.Match(target.version, target.platform, tc); match {
				t.Errorf("%s still matches xfail for %s/%s: %s", casePath, target.version, target.platform, reason)
			}
			if match, reason := notApplicable.Match(target.version, target.platform, tc); match {
				t.Errorf("%s still matches not-applicable for %s/%s: %s", casePath, target.version, target.platform, reason)
			}
		}
	}
}

func TestGcgortHasNoYAMLXFail(t *testing.T) {
	// gcgort.go was previously a windows/386 xfail rather than a YAML host_skips entry.
	// Removing that YAML xfail leaves hostedThreadResourceSkip in runner_test.go
	// active in CI for GitHub-hosted macOS and Linux/Wasmer WASI runners.
	repo := repoRoot(t)
	cfg := loadXFailConfig(t, repo, filepath.Join("test", "goroot", "xfail.yaml"))
	notApplicable := loadNotApplicableConfig(t, repo, filepath.Join("test", "goroot", "notapplicable.yaml"))
	tc := testCase{RelPath: "gcgort.go", Directive: "run"}
	for _, target := range []struct {
		version  string
		platform string
	}{
		{version: "go1.26.7", platform: "linux/amd64"},
		{version: "go1.27.0", platform: "darwin/arm64"},
		{version: "go1.27.0", platform: "windows-msvc/386"},
		{version: "go1.27.0", platform: "windows-mingw/386"},
	} {
		if match, reason := cfg.Match(target.version, target.platform, tc); match {
			t.Errorf("gcgort.go still matches xfail for %s/%s: %s", target.version, target.platform, reason)
		}
		if match, reason := notApplicable.Match(target.version, target.platform, tc); match {
			t.Errorf("gcgort.go still matches not-applicable for %s/%s: %s", target.version, target.platform, reason)
		}
	}
}

func TestPreciseGCRunCasesAreEnabled(t *testing.T) {
	repo := repoRoot(t)
	cfg := loadNotApplicableConfig(t, repo, filepath.Join("test", "goroot", "notapplicable.yaml"))
	xfails := loadXFailConfig(t, repo, filepath.Join("test", "goroot", "xfail.yaml"))
	for _, tc := range []testCase{
		{RelPath: "typeparam/chans.go", Directive: "run"},
		{RelPath: "typeparam/chansimp.go", Directive: "rundir"},
		{RelPath: "fixedbugs/issue5493.go", Directive: "run"},
		{RelPath: "fixedbugs/issue15277.go", Directive: "run"},
		{RelPath: "fixedbugs/issue24491b.go", Directive: "run"},
		{RelPath: "deferfin.go", Directive: "run"},
		{RelPath: "fixedbugs/issue29362.go", Directive: "run"},
	} {
		for _, version := range []string{"go1.26.7", "go1.27.0"} {
			for _, platform := range []string{"linux/amd64", "darwin/arm64", "windows-msvc/386", "J32-GoJS", "J32-Emscripten", "J64-Emscripten", "W32-WASI"} {
				if match, reason := cfg.Match(version, platform, tc); match {
					t.Errorf("%s still matches not-applicable for %s/%s: %s", tc.RelPath, version, platform, reason)
				}
				if match, reason := xfails.Match(version, platform, tc); match {
					t.Errorf("%s still matches xfail for %s/%s: %s", tc.RelPath, version, platform, reason)
				}
				if match, reason := xfails.MatchFlaky(version, platform, tc); match {
					t.Errorf("%s still matches flake for %s/%s: %s", tc.RelPath, version, platform, reason)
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
