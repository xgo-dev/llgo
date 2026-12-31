// Command dromcheck scans built ESP ELF images and verifies the placement of
// the Go tables that the build moves into the flash DROM window (the
// allow-list in internal/build/espdrom.go).
//
// The checks are structural readings of the finished image:
//
//   - the DROM output section (.rodata on both the ESP32-S3 and the ESP32-C3
//     flash profiles) must not have SHF_WRITE: a writable section lets a
//     stray write corrupt a flash table and loses the read-only fault;
//   - a Go table ("...$data") inside that section must be on the allow-list,
//     or the compiler-generated value array of a range table
//     ("unicode._X$data$value$N"). Pointer tables and the pointee records
//     ("unicode._C$data", "unicode.GraphicRanges$data",
//     "crypto/tls.cipherSuites$data", "time.longMonthNames$data", ...) live
//     in SRAM .data and must never show up in the DROM section.
//
// Usage:
//
//	go run ./dev/dromcheck <image.elf>...
package main

import (
	"debug/elf"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// espdromSource is the allow-list source, resolved relative to the repository
// root (the parent of the dev directory).
const espdromSource = "internal/build/espdrom.go"

func main() {
	root := repoRoot()
	if root == "" {
		fmt.Fprintln(os.Stderr, "dromcheck: cannot find the repository root")
		os.Exit(2)
	}
	allow, err := allowList(filepath.Join(root, espdromSource))
	if err != nil {
		fmt.Fprintf(os.Stderr, "dromcheck: %v\n", err)
		os.Exit(2)
	}
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: dromcheck <image.elf>...")
		os.Exit(2)
	}
	failed := false
	for _, path := range os.Args[1:] {
		report, err := check(path, allow)
		if err != nil {
			fmt.Printf("FAIL %s: %v\n", path, err)
			failed = true
			continue
		}
		fmt.Printf("%s\n", report)
		if strings.Contains(report, "FAIL") {
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
}

func repoRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// allowList parses the espDromDataSymbols map literal in espdrom.go and
// returns its keys.
func allowList(path string) (map[string]bool, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, err
	}
	allow := map[string]bool{}
	var parseErr error
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok || len(vs.Names) == 0 || vs.Names[0].Name != "espDromDataSymbols" {
			return true
		}
		lit, ok := vs.Values[0].(*ast.CompositeLit)
		if !ok {
			parseErr = errors.New("espDromDataSymbols is not a composite literal")
			return false
		}
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			basic, ok := kv.Key.(*ast.BasicLit)
			if !ok || basic.Kind != token.STRING {
				continue
			}
			name, err := strconv.Unquote(basic.Value)
			if err != nil {
				parseErr = err
				return false
			}
			allow[name] = true
		}
		return false
	})
	if parseErr != nil {
		return nil, parseErr
	}
	if len(allow) == 0 {
		return nil, fmt.Errorf("no allow-list entries found in %s", path)
	}
	return allow, nil
}

// allowedName mirrors espDromDataSafeName in internal/build/espdrom.go.
func allowedName(name string, allow map[string]bool) bool {
	if allow[name] {
		return true
	}
	return strings.HasPrefix(name, "unicode.") && strings.Contains(name, "$data$value$")
}

// check reads one ELF and returns a one-line-per-problem report.
func check(path string, allow map[string]bool) (string, error) {
	f, err := elf.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var rodata *elf.Section
	rodataIndex := elf.SectionIndex(0)
	for i, s := range f.Sections {
		if s.Name == ".rodata" {
			rodata, rodataIndex = s, elf.SectionIndex(i)
			break
		}
	}
	if rodata == nil {
		return "", errors.New("no .rodata section")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "== %s\n", path)
	moved, tables := 0, 0
	var problems []string
	if rodata.Flags&elf.SHF_WRITE != 0 {
		problems = append(problems, fmt.Sprintf(".rodata (DROM window at 0x%x) is writable (flags %v)", rodata.Addr, rodata.Flags))
	}
	syms, err := f.Symbols()
	if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
		return "", err
	}
	for _, s := range syms {
		if s.Section != rodataIndex || s.Value < rodata.Addr || s.Value >= rodata.Addr+rodata.Size {
			continue
		}
		// Only the Go table globals are ours to check; the other .rodata
		// content (strings, type descriptors, C constants) is unrelated.
		if !strings.Contains(s.Name, "$data") && !allow[s.Name] {
			continue
		}
		tables++
		if allowedName(s.Name, allow) {
			moved++
			continue
		}
		problems = append(problems, fmt.Sprintf("unexpected Go table in DROM: %s", s.Name))
	}
	fmt.Fprintf(&b, "DROM .rodata: %d Go tables, %d allow-listed\n", tables, moved)
	if len(problems) == 0 {
		b.WriteString("OK: DROM holds only value tables and is read-only\n")
		return b.String(), nil
	}
	for _, p := range problems {
		fmt.Fprintf(&b, "FAIL: %s\n", p)
	}
	return b.String(), nil
}
