package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/internal/ipa"
)

type stringListFlag []string

func (f *stringListFlag) String() string { return strings.Join(*f, ";") }

func (f *stringListFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}

type irCLIFlags struct {
	cliFlags
	attrs      bool
	attrsAll   bool
	checkAttrs stringListFlag
}

func (f *irCLIFlags) bind(fs *flag.FlagSet) {
	f.cliFlags.bind(fs)
	fs.BoolVar(&f.attrs, "attrs", false, "print compiler-proven function attributes (NoSuspend, NoAlloc, NoEscape, NoPanic, NoSafepoint, PureLeaf) instead of LLVM IR")
	fs.BoolVar(&f.attrsAll, "attrs-all", false, "with -attrs, include all reachable packages instead of only the entry package")
	fs.Var(&f.checkAttrs, "check-attrs", "assert function attributes as <sym>=<attr1>,<attr2> or @<file> (repeatable; skips LLVM codegen)")
}

func parseCheckAttrSpecs(wd string, specs []string) ([]ipa.FuncAttrExpectation, error) {
	var out []ipa.FuncAttrExpectation
	for _, raw := range specs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if strings.HasPrefix(raw, "@") {
			path := resolvePathFromDir(wd, strings.TrimSpace(raw[1:]))
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("read -check-attrs file %s: %w", path, err)
			}
			for lineNo, line := range strings.Split(string(data), "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				exp, err := ipa.ParseAttrExpectation(line)
				if err != nil {
					return nil, fmt.Errorf("%s:%d: %w", path, lineNo+1, err)
				}
				out = append(out, exp)
			}
			continue
		}
		exp, err := ipa.ParseAttrExpectation(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, exp)
	}
	return out, nil
}

func runIRAttrs(
	wd string,
	fl *irCLIFlags,
	cfg build.Config,
	drv *dag.Driver,
	patterns []string,
	stdout, stderr io.Writer,
) int {
	expectations, err := parseCheckAttrSpecs(wd, fl.checkAttrs)
	if err != nil {
		fmt.Fprintf(stderr, "llgo ir: %v\n", err)
		return 2
	}
	report, entryPkg, metrics, err := drv.InspectPackageAttrs(context.Background(), cfg, patterns...)
	if err != nil {
		fmt.Fprintf(stderr, "llgo ir: %v\n", err)
		return 1
	}
	if fl.verbose {
		printMetrics(stderr, metrics)
	}
	if fl.attrs {
		var pkgFilter map[string]bool
		if !fl.attrsAll && entryPkg != "" {
			pkgFilter = map[string]bool{entryPkg: true}
		}
		out := report.Format(pkgFilter, fl.verbose)
		if fl.output != "" {
			outPath := resolvePathFromDir(wd, fl.output)
			if err := os.WriteFile(outPath, []byte(out), 0o644); err != nil {
				fmt.Fprintf(stderr, "llgo ir: write %s: %v\n", outPath, err)
				return 1
			}
		} else {
			_, _ = io.WriteString(stdout, out)
		}
	}
	if len(expectations) > 0 {
		if err := report.Assert(expectations); err != nil {
			fmt.Fprintf(stderr, "llgo ir: %v\n", err)
			return 1
		}
	}
	return 0
}
