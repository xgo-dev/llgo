// Command regscheck cross-checks the hand-transcribed register tables in
// pkg/esp against the ESP-IDF SOC headers they cite.
//
// The Go tables (pkg/esp/*/*_regs_esp32<chip>.go) are transcriptions of
// values from components/soc/<chip>/register/soc/*_reg.h and *_struct.h.
// Their unit tests restate the same Go constants, so a mis-transcribed
// bit position (the ESP32-C3 RMT RX mem_size field was written as two bits
// at [25:24] instead of three at [25:23]) passes the tests. This tool reads
// the IDF headers directly and compares:
//
//   - register offsets: a Go constant whose name matches an IDF *_REG name
//     must hold that register's offset from its block base;
//   - field positions: a Go mask/shift/bit constant whose name shares tokens
//     with a header field must place it at that field's bit range.
//
// Matching is by name tokens because the Go side names things freely; a Go
// constant with no confident header candidate is listed as unmatched for
// manual review rather than treated as an error.
//
// Usage:
//
//	go run ./pkg/esp/internal/regscheck            # check, exit 1 on mismatch
//	go run ./pkg/esp/internal/regscheck -v         # also list unmatched facts
//	go run ./pkg/esp/internal/regscheck -idf DIR   # explicit ESP-IDF tree
//	go run ./pkg/esp/internal/regscheck FILE...    # check specific files
//
// The IDF tree is located from -idf, $ESP_IDF_DIR, $IDF_PATH, ~/esp/idf-v611
// and ~/esp/esp-idf, in that order. When none exists the tool prints a note
// and exits 0 unless -require is given.
package main

import (
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	flags := flag.NewFlagSet("regscheck", flag.ContinueOnError)
	idfDir := flags.String("idf", "", "ESP-IDF tree root")
	root := flags.String("root", "", "repo root (default: find pkg/esp upward)")
	verbose := flags.Bool("v", false, "list unmatched constants and resolved headers")
	require := flags.Bool("require", false, "fail when no ESP-IDF tree is found")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	repo := *root
	if repo == "" {
		repo = findRepoRoot()
	}
	if repo == "" {
		fmt.Fprintln(os.Stderr, "regscheck: cannot locate the repo root (no pkg/esp above the working directory)")
		return 2
	}
	idf := *idfDir
	if idf == "" {
		idf = findIDF()
	}
	if idf == "" {
		if *require {
			fmt.Fprintln(os.Stderr, "regscheck: no ESP-IDF tree found (set ESP_IDF_DIR or pass -idf)")
			return 1
		}
		fmt.Println("regscheck: no ESP-IDF tree found, skipping")
		return 0
	}
	files := flags.Args()
	if len(files) == 0 {
		all, err := findRegsFiles(filepath.Join(repo, "pkg", "esp"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "regscheck:", err)
			return 2
		}
		files = all
	}
	res := checkFiles(idf, files)
	bad := false
	for _, r := range res {
		fmt.Println(r.Summary())
		if r.Mismatches > 0 {
			bad = true
		}
		if *verbose {
			for _, u := range r.Unmatched {
				fmt.Println("  unmatched:", u)
			}
		}
	}
	total, mism, unmatch := 0, 0, 0
	for _, r := range res {
		total += r.Constants
		mism += r.Mismatches
		unmatch += len(r.Unmatched)
	}
	fmt.Printf("regscheck: %d files, %d constants, %d mismatches, %d unmatched for manual review\n",
		len(res), total, mism, unmatch)
	if bad {
		return 1
	}
	return 0
}

// findRepoRoot walks up from the working directory to the directory holding
// pkg/esp.
func findRepoRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		if st, err := os.Stat(filepath.Join(dir, "pkg", "esp", "check.sh")); err == nil && !st.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// findIDF locates an ESP-IDF tree the way the blob build scripts do.
func findIDF() string {
	var cands []string
	for _, env := range []string{"ESP_IDF_DIR", "IDF_PATH"} {
		if v := os.Getenv(env); v != "" {
			cands = append(cands, v)
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		cands = append(cands, filepath.Join(home, "esp", "idf-v611"), filepath.Join(home, "esp", "esp-idf"))
	}
	for _, c := range cands {
		if st, err := os.Stat(filepath.Join(c, "components", "soc")); err == nil && st.IsDir() {
			return c
		}
	}
	return ""
}

// findRegsFiles returns the chip register tables under pkg/esp, sorted.
func findRegsFiles(espDir string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(espDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		if !isRegsFile(name) {
			return nil
		}
		out = append(out, path)
		return nil
	})
	sort.Strings(out)
	return out, err
}

// isRegsFile reports whether name is a chip register table, i.e. a
// *_regs_esp32<chip>.go (or *_regs.go shared) file.
func isRegsFile(name string) bool {
	base := strings.TrimSuffix(name, ".go")
	if strings.HasSuffix(base, "_test") {
		return false
	}
	return strings.Contains(base, "_regs") && !strings.Contains(base, "test")
}
