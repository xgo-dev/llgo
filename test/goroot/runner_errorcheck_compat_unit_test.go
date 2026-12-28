package goroot

import (
	"path/filepath"
	"testing"
)

func TestClearedErrorcheckAndCompatExpectations(t *testing.T) {
	repo := repoRoot(t)
	xfails := loadXFailConfig(t, repo, filepath.Join("test", "goroot", "xfail.yaml"))
	na := loadNotApplicableConfig(t, repo, filepath.Join("test", "goroot", "notapplicable.yaml"))

	// All 52 cleared errorcheck cases must have neither xfail nor not-applicable entries.
	clearedErrorcheck := []string{
		"bombad.go",
		"directive.go",
		"directive2.go",
		"goto.go",
		"linkname3.go",
		"slice3err.go",
		"switch2.go",
		"fixedbugs/bug121.go",
		"fixedbugs/bug163.go",
		"fixedbugs/bug228.go",
		"fixedbugs/bug349.go",
		"fixedbugs/bug398.go",
		"fixedbugs/bug435.go",
		"fixedbugs/issue4405.go",
		"fixedbugs/issue11359.go",
		"fixedbugs/issue11610.go",
		"fixedbugs/issue13248.go",
		"fixedbugs/issue13273.go",
		"fixedbugs/issue13274.go",
		"fixedbugs/issue14520.go",
		"fixedbugs/issue15611.go",
		"fixedbugs/issue16369.go",
		"fixedbugs/issue17328.go",
		"fixedbugs/issue18092.go",
		"fixedbugs/issue18459.go",
		"fixedbugs/issue18747.go",
		"fixedbugs/issue18882.go",
		"fixedbugs/issue18915.go",
		"fixedbugs/issue19667.go",
		"fixedbugs/issue23587.go",
		"fixedbugs/issue50372.go",
		"fixedbugs/issue56103.go",
		"fixedbugs/issue63333.go",
		"fixedbugs/issue63489b.go",
		"fixedbugs/issue74626.go",
		"fixedbugs/issue78355.go",
		"fixedbugs/issue79258.go",
		"syntax/chan.go",
		"syntax/chan1.go",
		"syntax/composite.go",
		"syntax/ddd.go",
		"syntax/else.go",
		"syntax/initvar.go",
		"syntax/semi1.go",
		"syntax/semi3.go",
		"syntax/semi4.go",
		"syntax/semi5.go",
		"syntax/semi6.go",
		"syntax/semi7.go",
		"syntax/vareq.go",
		"syntax/vareq1.go",
		"typeparam/issue54765.go",
	}
	for _, rel := range clearedErrorcheck {
		tc := testCase{RelPath: rel, Directive: "errorcheck"}
		if match, reason := xfails.Match("go1.27.0", "darwin/arm64", tc); match {
			t.Errorf("%s unexpectedly matched xfail: %s", rel, reason)
		}
		if match, reason := na.Match("go1.27.0", "darwin/arm64", tc); match {
			t.Errorf("%s unexpectedly matched not-applicable: %s", rel, reason)
		}
	}

	// Remaining 10 stdlib go/parser recovery xfails must match globally.
	for _, rel := range []string{
		"fixedbugs/bug274.go",
		"fixedbugs/issue13319.go",
		"fixedbugs/issue14006.go",
		"fixedbugs/issue20789.go",
		"fixedbugs/issue22164.go",
		"fixedbugs/issue22581.go",
		"fixedbugs/issue23664.go",
		"fixedbugs/issue33386.go",
		"syntax/semi2.go",
		"syntax/topexpr.go",
	} {
		tc := testCase{RelPath: rel, Directive: "errorcheck"}
		if match, _ := xfails.Match("go1.27.0", "darwin/arm64", tc); !match {
			t.Errorf("%s missing expected go/parser recovery xfail", rel)
		}
	}

	// GC-only stack-frame-size errorchecks and 80 MiB stack -race case are global not-applicable.
	for _, tc := range []testCase{
		{RelPath: "fixedbugs/issue22200.go", Directive: "errorcheck"},
		{RelPath: "fixedbugs/issue22200b.go", Directive: "errorcheck"},
		{RelPath: "fixedbugs/issue25507.go", Directive: "errorcheck"},
		{RelPath: "fixedbugs/issue52697.go", Directive: "errorcheck"},
		{RelPath: "fixedbugs/issue20780b.go", Directive: "run"},
	} {
		if match, _ := na.Match("go1.27.0", "linux/amd64", tc); !match {
			t.Errorf("%s (%s) missing global not-applicable entry", tc.RelPath, tc.Directive)
		}
	}

	// SIGILL instruction-bytes xfail is scoped to amd64/386 platforms.
	sigill := testCase{RelPath: "fixedbugs/issue37513.go", Directive: "buildrundir"}
	for _, plat := range []string{"linux/amd64", "darwin/amd64", "linux/386"} {
		if match, _ := xfails.Match("go1.27.0", plat, sigill); !match {
			t.Errorf("issue37513.go missing xfail on %s", plat)
		}
	}
	if match, reason := xfails.Match("go1.27.0", "darwin/arm64", sigill); match {
		t.Errorf("issue37513.go unexpectedly matched xfail on darwin/arm64: %s", reason)
	}
}
