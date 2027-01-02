//go:build ignore

// Command gen_embedded_targets packs ../targets and required ../LICENSES files
// into a deterministic pure-Go gzipped binary archive embedded by package
// target as a fallback when an on-disk LLGO_ROOT checkout is unavailable.
package main

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const archiveMagic = "LLGOTAR1"

var extraRootFiles = []string{
	"LICENSES/XGo-LLVM-Apache-2.0-WITH-LLVM-exception.txt",
}

func shouldIncludeTargetFile(rel string) bool {
	if strings.HasPrefix(rel, ".") || strings.Contains(rel, "/.") {
		return false
	}
	switch filepath.Ext(rel) {
	case ".json", ".ld", ".s", ".S", ".c", ".js", ".mjs":
		return true
	default:
		return false
	}
}

func normalizeLineEndings(data []byte) []byte {
	return bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
}

func main() {
	repoRoot := ".."
	targetsDir := filepath.Join(repoRoot, "targets")
	var rels []string
	err := filepath.WalkDir(targetsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(targetsDir, path)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if shouldIncludeTargetFile(rel) {
			rels = append(rels, "targets/"+rel)
		}
		return nil
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "gen_embedded_targets: walk %s: %v\n", targetsDir, err)
		os.Exit(1)
	}
	for _, extra := range extraRootFiles {
		full := filepath.Join(repoRoot, filepath.FromSlash(extra))
		if st, serr := os.Stat(full); serr != nil || st.IsDir() {
			fmt.Fprintf(os.Stderr, "gen_embedded_targets: missing required file %s: %v\n", full, serr)
			os.Exit(1)
		}
		rels = append(rels, extra)
	}
	slices.Sort(rels)
	if len(rels) == 0 {
		fmt.Fprintln(os.Stderr, "gen_embedded_targets: no target files found")
		os.Exit(1)
	}

	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gen_embedded_targets: gzip writer: %v\n", err)
		os.Exit(1)
	}
	if _, err := gz.Write([]byte(archiveMagic)); err != nil {
		fmt.Fprintf(os.Stderr, "gen_embedded_targets: write magic: %v\n", err)
		os.Exit(1)
	}
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(rels)))
	if _, err := gz.Write(lenBuf[:]); err != nil {
		fmt.Fprintf(os.Stderr, "gen_embedded_targets: write count: %v\n", err)
		os.Exit(1)
	}

	for _, rel := range rels {
		raw, rerr := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "gen_embedded_targets: read %s: %v\n", rel, rerr)
			os.Exit(1)
		}
		data := normalizeLineEndings(raw)
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(rel)))
		if _, werr := gz.Write(lenBuf[:]); werr != nil {
			fmt.Fprintf(os.Stderr, "gen_embedded_targets: write name len %s: %v\n", rel, werr)
			os.Exit(1)
		}
		if _, werr := gz.Write([]byte(rel)); werr != nil {
			fmt.Fprintf(os.Stderr, "gen_embedded_targets: write name %s: %v\n", rel, werr)
			os.Exit(1)
		}
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
		if _, werr := gz.Write(lenBuf[:]); werr != nil {
			fmt.Fprintf(os.Stderr, "gen_embedded_targets: write data len %s: %v\n", rel, werr)
			os.Exit(1)
		}
		if _, werr := gz.Write(data); werr != nil {
			fmt.Fprintf(os.Stderr, "gen_embedded_targets: write data %s: %v\n", rel, werr)
			os.Exit(1)
		}
	}
	if err := gz.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "gen_embedded_targets: close gzip: %v\n", err)
		os.Exit(1)
	}

	outPath := "embedded_targets.bin.gz"
	if err := os.WriteFile(outPath, buf.Bytes(), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "gen_embedded_targets: write %s: %v\n", outPath, err)
		os.Exit(1)
	}
	fmt.Printf("wrote %s (%d files, %d bytes)\n", outPath, len(rels), buf.Len())
}
