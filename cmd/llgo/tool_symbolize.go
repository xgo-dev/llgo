package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/objpcln"
)

type toolSymbolizeFlags struct {
	pclntab string
	slide   string
	anchor  string
}

func (f *toolSymbolizeFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.pclntab, "pclntab", "", "external .pclntab sidecar path")
	fs.StringVar(&f.slide, "slide", "", "runtime ASLR load slide to subtract from input PCs (hex or decimal)")
	fs.StringVar(&f.anchor, "anchor", "", "runtime address of runtime.rtPCLNAnchor to compute ASLR slide")
}

func parseUintArg(raw string) (uint64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("empty address")
	}
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		return strconv.ParseUint(s[2:], 16, 64)
	}
	return strconv.ParseUint(s, 0, 64)
}

func looksLikeHexPC(s string) bool {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "0x") && !strings.HasPrefix(s, "0X") {
		return false
	}
	_, err := strconv.ParseUint(s[2:], 16, 64)
	return err == nil
}

func runToolSymbolize(workDir string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("symbolize", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl toolSymbolizeFlags
	fl.bind(fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	pos := fs.Args()
	var targetPath string
	var pcArgs []string
	if fl.pclntab != "" {
		if len(pos) > 0 && !looksLikeHexPC(pos[0]) {
			targetPath = resolvePathFromDir(workDir, pos[0])
			pcArgs = pos[1:]
		} else {
			pcArgs = pos
		}
	} else {
		if len(pos) == 0 {
			fmt.Fprintln(stderr, "usage: llgo tool symbolize [-pclntab file] [-slide hex] [-anchor hex] <binary-or-pclntab> [pc ...]")
			return 2
		}
		targetPath = resolvePathFromDir(workDir, pos[0])
		pcArgs = pos[1:]
	}

	pclnPath := resolvePathFromDir(workDir, fl.pclntab)
	tbl, err := objpcln.LoadSymbolTable(targetPath, pclnPath)
	if err != nil {
		fmt.Fprintf(stderr, "llgo tool symbolize: %v\n", err)
		return 1
	}

	var slide uint64
	if strings.TrimSpace(fl.slide) != "" && strings.TrimSpace(fl.anchor) != "" {
		fmt.Fprintln(stderr, "llgo tool symbolize: cannot specify both -slide and -anchor")
		return 2
	}
	if strings.TrimSpace(fl.slide) != "" {
		slide, err = parseUintArg(fl.slide)
		if err != nil {
			fmt.Fprintf(stderr, "llgo tool symbolize: invalid -slide %q: %v\n", fl.slide, err)
			return 2
		}
	} else if strings.TrimSpace(fl.anchor) != "" {
		anchor, err := parseUintArg(fl.anchor)
		if err != nil {
			fmt.Fprintf(stderr, "llgo tool symbolize: invalid -anchor %q: %v\n", fl.anchor, err)
			return 2
		}
		if tbl.AnchorPC == 0 {
			fmt.Fprintln(stderr, "llgo tool symbolize: symbol table has no runtime.rtPCLNAnchor address for -anchor")
			return 1
		}
		if anchor < tbl.AnchorPC {
			fmt.Fprintf(stderr, "llgo tool symbolize: -anchor %#x is smaller than linked anchor %#x\n", anchor, tbl.AnchorPC)
			return 1
		}
		slide = anchor - tbl.AnchorPC
	}

	if len(pcArgs) > 0 {
		for _, rawPC := range pcArgs {
			pc, err := parseUintArg(rawPC)
			if err != nil {
				fmt.Fprintf(stderr, "llgo tool symbolize: invalid PC %q: %v\n", rawPC, err)
				return 2
			}
			var frames []objpcln.SymbolFrame
			if pc >= slide {
				adj := pc - slide
				frames = tbl.Resolve(adj)
				if len(frames) == 0 && adj > 0 {
					frames = tbl.Resolve(adj - 1)
				}
			}
			if len(frames) == 0 {
				fmt.Fprintf(stdout, "%#x ???\n", pc)
				continue
			}
			for _, f := range frames {
				file := f.File
				if file == "" {
					file = "???"
				}
				fmt.Fprintf(stdout, "%#x %s\n\t%s:%d\n", pc, f.Func, file, f.Line)
			}
		}
		return 0
	}

	if stdin == nil {
		return 0
	}
	if err := objpcln.SymbolizeStream(stdin, stdout, tbl, slide); err != nil {
		fmt.Fprintf(stderr, "llgo tool symbolize: %v\n", err)
		return 1
	}
	return 0
}
