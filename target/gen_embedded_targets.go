//go:build ignore

// Command gen_embedded_targets packs ../targets into the deterministic
// gzip-compressed tar archive embedded by package target as a fallback when
// an on-disk LLGO_ROOT/targets directory is unavailable.
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func shouldIncludeTargetFile(rel string) bool {
	if strings.HasPrefix(rel, ".") || strings.Contains(rel, "/.") {
		return false
	}
	ext := filepath.Ext(rel)
	switch ext {
	case ".json", ".ld", ".s", ".S", ".c", ".js", ".mjs":
		return true
	default:
		return false
	}
}

func main() {
	srcRoot := filepath.Join("..", "targets")
	var rels []string
	err := filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(srcRoot, path)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if shouldIncludeTargetFile(rel) {
			rels = append(rels, rel)
		}
		return nil
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "gen_embedded_targets: walk %s: %v\n", srcRoot, err)
		os.Exit(1)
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
	tw := tar.NewWriter(gz)
	for _, rel := range rels {
		data, rerr := os.ReadFile(filepath.Join(srcRoot, filepath.FromSlash(rel)))
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "gen_embedded_targets: read %s: %v\n", rel, rerr)
			os.Exit(1)
		}
		hdr := &tar.Header{
			Name:     rel,
			Mode:     0o644,
			Size:     int64(len(data)),
			Typeflag: tar.TypeReg,
		}
		if werr := tw.WriteHeader(hdr); werr != nil {
			fmt.Fprintf(os.Stderr, "gen_embedded_targets: tar header %s: %v\n", rel, werr)
			os.Exit(1)
		}
		if _, werr := tw.Write(data); werr != nil {
			fmt.Fprintf(os.Stderr, "gen_embedded_targets: tar write %s: %v\n", rel, werr)
			os.Exit(1)
		}
	}
	if err := tw.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "gen_embedded_targets: close tar: %v\n", err)
		os.Exit(1)
	}
	if err := gz.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "gen_embedded_targets: close gzip: %v\n", err)
		os.Exit(1)
	}

	outPath := "embedded_targets.tar.gz"
	if err := os.WriteFile(outPath, buf.Bytes(), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "gen_embedded_targets: write %s: %v\n", outPath, err)
		os.Exit(1)
	}
	fmt.Printf("wrote %s (%d files, %d bytes)\n", outPath, len(rels), buf.Len())
}
