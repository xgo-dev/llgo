package bluedroid

import (
	"bytes"
	"debug/elf"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The BT-only S31 build links pkg/esp/internal/bluedroid without the WiFi
// stack, so every C symbol the bluedroid Go linknames and _wrap/*.c files
// reference must be provided by bluedroid itself (its C sources, Go exports,
// the bluedroid LLGoPackage archives), the shared runtime/target C, the
// pkg/esp/core1 core-1 runtime package bluedroid imports, the ROM or newlib.
// A reference that only the radio glue or a WiFi blob provides is a link
// error in a BT-only program, which host unit tests do not see. This test
// scans the sources and fails on any reference outside that provider set.

// bluedroidBlobArchives are the LLGoPackage archives bluedroid links.
var bluedroidBlobArchives = []string{
	"libbluedroid_btdm.a",
	"libbtdm_common.a",
	"libbtbb.a",
	"libbredr_app.a",
	"libble_app.a",
	"libphy.a",
	"libcoexist.a",
	// Extracted alongside the BT set by the blob scripts; absent in a fresh
	// checkout, and their symbols are treated as provided when present.
	"libidf_heap.a",
	"libidf_log.a",
	"libidf_libc.a",
	"libidf_soc.a",
}

// commonExternalSymbols are the newlib, ROM, IDF and linker symbols both the BT
// and WiFi links consume without defining them.
var commonExternalSymbols = map[string]bool{
	"__getreent":                true,
	"__osal_arena_end":          true, // linker-defined SRAM arena window
	"__osal_arena_start":        true, // linker-defined SRAM arena window
	"__real_phy_change_channel": true,
	"__sinit":                   true,
	"_fstat_r":                  true,
	"_impure_ptr":               true,
	"_sbrk_r":                   true,
	"calloc":                    true,
	"esp_log_set_default_level": true,
	"esp_log_set_vprintf":       true,
	"free":                      true,
	"malloc":                    true,
	"memcpy":                    true,
	"memmove":                   true,
	"memset":                    true,
	"printf":                    true,
	"realloc":                   true,
	"strlen":                    true,
}

// deadBTOnlyDebugRefs are WiFi-side symbols that bluedroid's diagnostic paths
// name in source but that --gc-sections drops from a BT-only link. They are
// listed explicitly so the check stays green while any new live reference
// still fails.
var deadBTOnlyDebugRefs = map[string]bool{
	"gScanStruct":            true, // osi_osal.c scan-context snapshot
	"llgo_wifi_txstate_dump": true, // osi_osal.c SRAM-exhaustion dump
	"s31_ana_dump":           true, // exported.go analog-block sweep
	"s31_miring_dump":        true, // exported.go mi-ring dump
}

var (
	attrRE     = regexp.MustCompile(`__attribute__\s*\(\(.*?\)\)+`)
	blockCmtRE = regexp.MustCompile(`(?s)/\*.*?\*/`)
	lineCmtRE  = regexp.MustCompile(`//[^\n]*`)
	funcDefRE  = regexp.MustCompile(`(?m)^\s*[A-Za-z_][A-Za-z0-9_\s\*]*?\b([A-Za-z_][A-Za-z0-9_]*)\s*\([^;{}]*\)\s*\{`)
	globalRE   = regexp.MustCompile(`^\s*(?:const\s+|volatile\s+|unsigned\s+|signed\s+|static\s+|struct\s+[A-Za-z_]\w*\s+)*[A-Za-z_]\w*\s*\**\s*([A-Za-z_]\w*)\s*(?:\[[^\]]*\])*\s*(?:[A-Za-z_]\w*\s*)?(?:=|;)`)
	externRE   = regexp.MustCompile(`(?m)^\s*extern\s+.*?\b([A-Za-z_]\w*)\s*(?:\(|\[|;)`)
	romSymRE   = regexp.MustCompile(`(?m)(?:PROVIDE\s*\(\s*)?([A-Za-z_]\w*)\s*=\s*0x[0-9a-fA-F]+`)
	linknameRE = regexp.MustCompile(`//go:linkname\s+(\w+)\s+C\.(\w+)`)
	exportRE   = regexp.MustCompile(`//export\s+(\w+)`)
)

func stripCComments(s string) string {
	s = blockCmtRE.ReplaceAllString(s, "")
	return lineCmtRE.ReplaceAllString(s, "")
}

// cSymbols returns the symbols defined by the C files and the extern symbols
// they reference beyond their own extern declarations.
func cSymbols(t *testing.T, files []string) (defined, usedExterns map[string]bool) {
	t.Helper()
	defined = make(map[string]bool)
	usedExterns = make(map[string]bool)
	externDecls := make(map[string]int)
	var all strings.Builder
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text := stripCComments(attrRE.ReplaceAllString(string(data), ""))
		all.WriteString(text)
		all.WriteByte('\n')
		for _, m := range funcDefRE.FindAllStringSubmatch(text, -1) {
			defined[m[1]] = true
		}
		for _, line := range strings.Split(text, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "extern") || strings.HasPrefix(trimmed, "typedef") ||
				strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "return") ||
				strings.HasPrefix(trimmed, "if") || strings.HasPrefix(trimmed, "for") ||
				strings.HasPrefix(trimmed, "while") || strings.HasPrefix(trimmed, "switch") ||
				strings.HasPrefix(trimmed, "else") {
				continue
			}
			if m := globalRE.FindStringSubmatch(line); m != nil {
				defined[m[1]] = true
			}
		}
		for _, m := range externRE.FindAllStringSubmatch(text, -1) {
			externDecls[m[1]]++
		}
	}
	allText := all.String()
	for name, decls := range externDecls {
		if len(regexp.MustCompile(`\b`+regexp.QuoteMeta(name)+`\b`).FindAllStringIndex(allText, -1)) > decls {
			usedExterns[name] = true
		}
	}
	return defined, usedExterns
}

// goSymbols parses the files selected for the esp32s31 baremetal build and
// returns the referenced //go:linkname C symbols and the //export names.
func goSymbols(t *testing.T, dir string, ctx build.Context) (linknames, exports map[string]bool) {
	t.Helper()
	pkg, err := ctx.ImportDir(dir, 0)
	if err != nil {
		t.Fatalf("import %s: %v", dir, err)
	}
	linknames = make(map[string]bool)
	exports = make(map[string]bool)
	type linknameDecl struct{ local, sym string }
	var decls []linknameDecl
	identUses := make(map[string]int)
	fset := token.NewFileSet()
	for _, name := range pkg.GoFiles {
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, group := range file.Comments {
			for _, cmt := range group.List {
				if m := linknameRE.FindStringSubmatch(cmt.Text); m != nil {
					decls = append(decls, linknameDecl{m[1], m[2]})
				}
				if m := exportRE.FindStringSubmatch(cmt.Text); m != nil {
					exports[m[1]] = true
				}
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				identUses[id.Name]++
			}
			return true
		})
	}
	for _, d := range decls {
		// The bodyless declaration itself is one use; anything more means a
		// selected Go file references the symbol.
		if identUses[d.local] > 1 {
			linknames[d.sym] = true
		}
	}
	return linknames, exports
}

// archiveSymbols returns the defined global symbols of an ar archive.
func archiveSymbols(t *testing.T, path string) map[string]bool {
	t.Helper()
	out := make(map[string]bool)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return out
	}
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(data, []byte("!<arch>\n")) {
		t.Fatalf("%s is not an ar archive", path)
	}
	for off := 8; off+60 <= len(data); {
		header := data[off : off+60]
		size, err := strconv.Atoi(strings.TrimSpace(string(header[48:58])))
		if err != nil || size < 0 || off+60+size > len(data) {
			break
		}
		name := strings.TrimSpace(string(header[0:16]))
		body := data[off+60 : off+60+size]
		off += 60 + size
		if off%2 == 1 {
			off++
		}
		if name == "/" || name == "//" || name == "/SYM64/" || strings.HasPrefix(name, "__.SYMDEF") {
			continue
		}
		if !bytes.HasPrefix(body, []byte{0x7f, 'E', 'L', 'F'}) {
			continue
		}
		f, err := elf.NewFile(bytes.NewReader(body))
		if err != nil {
			continue
		}
		syms, err := f.Symbols()
		if err == nil {
			for _, s := range syms {
				if s.Section != elf.SHN_UNDEF && elf.ST_BIND(s.Info) == elf.STB_GLOBAL &&
					elf.ST_TYPE(s.Info) != elf.STT_SECTION {
					out[s.Name] = true
				}
			}
		}
		f.Close()
	}
	return out
}

func TestBTOnlySymbolBoundary(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	ctx := build.Default
	ctx.GOOS = "linux"
	ctx.GOARCH = "arm"
	ctx.BuildTags = []string{"llgo", "baremetal", "esp32s31", "esp", "tinygo.riscv", "tinygo.riscv32"}

	wrapFiles, err := filepath.Glob("_wrap/*.c")
	if err != nil || len(wrapFiles) == 0 {
		t.Fatalf("no bluedroid _wrap C files: %v", err)
	}
	blDefs, blExterns := cSymbols(t, wrapFiles)
	blLinks, blExports := goSymbols(t, ".", ctx)

	provided := make(map[string]bool)
	for name := range blDefs {
		provided[name] = true
	}
	for name := range blExports {
		provided[name] = true
	}
	for name := range commonExternalSymbols {
		provided[name] = true
	}
	for name := range deadBTOnlyDebugRefs {
		provided[name] = true
	}

	blobDir := filepath.Join(root, "pkg", "esp", "internal", "blobs", "esp32s31", "_lib")
	for _, lib := range bluedroidBlobArchives {
		for name := range archiveSymbols(t, filepath.Join(blobDir, lib)) {
			provided[name] = true
		}
	}

	romScripts, err := filepath.Glob(filepath.Join(root, "pkg", "esp", "internal", "blobs", "esp32s31", "_rom", "*.ld"))
	if err != nil {
		t.Fatal(err)
	}
	for _, script := range romScripts {
		data, err := os.ReadFile(script)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range romSymRE.FindAllStringSubmatch(string(data), -1) {
			provided[m[1]] = true
		}
	}

	// Shared runtime and target device C define the low-level hooks the
	// bluedroid glue calls (clock, early console, GC hooks, PSRAM).
	var sharedC []string
	for _, pattern := range []string{
		filepath.Join(root, "runtime", "**", "*.c"),
		filepath.Join(root, "targets", "device", "esp", "*.c"),
	} {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		// filepath.Glob has no **; walk runtime for C files instead.
		if strings.Contains(pattern, "**") {
			matches = nil
			err = filepath.WalkDir(filepath.Join(root, "runtime"), func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !d.IsDir() && strings.HasSuffix(path, ".c") {
					matches = append(matches, path)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		sharedC = append(sharedC, matches...)
	}
	sharedDefs, _ := cSymbols(t, sharedC)
	for name := range sharedDefs {
		provided[name] = true
	}
	// Runtime Go exports (llgo_gc_*, llgo_early_*) and the HP-core-1 runtime
	// package bluedroid imports for its core-1 bring-up (llgo_core1_*).
	for _, pattern := range []string{
		filepath.Join(root, "runtime", "internal", "runtime", "*.go"),
		filepath.Join(root, "runtime", "internal", "runtime", "tinygogc", "*.go"),
		filepath.Join(root, "pkg", "esp", "core1", "*.go"),
	} {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		for _, file := range matches {
			f, err := parser.ParseFile(fset, file, nil, parser.ParseComments)
			if err != nil {
				continue
			}
			for _, group := range f.Comments {
				for _, cmt := range group.List {
					if m := exportRE.FindStringSubmatch(cmt.Text); m != nil {
						provided[m[1]] = true
					}
				}
			}
		}
	}

	refs := make(map[string]bool)
	for name := range blExterns {
		refs[name] = true
	}
	for name := range blLinks {
		refs[name] = true
	}
	var missing []string
	for name := range refs {
		if !provided[name] {
			missing = append(missing, name)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		t.Fatalf("bluedroid's BT-only S31 build references symbols no BT-side provider defines: %v", missing)
	}
}
