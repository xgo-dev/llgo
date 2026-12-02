// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	preloadExeMagic   = "LLPX\x00\x00\x00\x01"
	preloadGraphMagic = "LLPG\x00\x00\x00\x01"
)

var errInvalidPreloadCodec = errors.New("invalid preload binary format")

type preloadFileHash struct {
	Path string
	Hash string
}

func resolvePreloadLocalRoot(dir string, cmdEnv commandEnv, buildFlags []string, sourceGo sourceGoConfig) string {
	if work := effectiveGoWorkWithSourceGo(dir, cmdEnv, buildFlags, sourceGo); work != "" && work != "off" {
		if !filepath.IsAbs(work) && dir != "" {
			work = filepath.Join(dir, work)
		}
		return filepath.Clean(filepath.Dir(work))
	}
	if mainGoMod := findUpwardFilePath(dir, "go.mod"); mainGoMod != "" {
		return filepath.Clean(filepath.Dir(mainGoMod))
	}
	if modFile := effectiveModFileFlag(dir, cmdEnv, buildFlags); modFile != "" {
		return filepath.Clean(filepath.Dir(modFile))
	}
	if dir != "" {
		return filepath.Clean(dir)
	}
	return ""
}

func isUnderLocalRoot(path, localRoot string) bool {
	if localRoot == "" {
		return true
	}
	clean := filepath.Clean(path)
	if clean == localRoot {
		return true
	}
	sep := string(filepath.Separator)
	if strings.HasSuffix(localRoot, sep) {
		return strings.HasPrefix(clean, localRoot)
	}
	return strings.HasPrefix(clean, localRoot+sep)
}

func partitionFileHashMap(m map[string]string, localRoot string) (local, external []preloadFileHash) {
	if len(m) == 0 {
		return nil, nil
	}
	for p, h := range m {
		entry := preloadFileHash{Path: p, Hash: h}
		if isUnderLocalRoot(p, localRoot) {
			local = append(local, entry)
		} else {
			external = append(external, entry)
		}
	}
	sort.Slice(local, func(i, j int) bool { return local[i].Path < local[j].Path })
	sort.Slice(external, func(i, j int) bool { return external[i].Path < external[j].Path })
	return local, external
}

func fileHashMapToSortedSlice(m map[string]string) []preloadFileHash {
	if len(m) == 0 {
		return nil
	}
	out := make([]preloadFileHash, 0, len(m))
	for p, h := range m {
		out = append(out, preloadFileHash{Path: p, Hash: h})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func partitionWatchedDirs(dirs []depfileDirStat, localRoot string) (local, external []depfileDirStat) {
	if len(dirs) == 0 {
		return nil, nil
	}
	for _, d := range dirs {
		if isUnderLocalRoot(d.Path, localRoot) {
			local = append(local, d)
		} else {
			external = append(external, d)
		}
	}
	sort.Slice(local, func(i, j int) bool { return local[i].Path < local[j].Path })
	sort.Slice(external, func(i, j int) bool { return external[i].Path < external[j].Path })
	return local, external
}

func partitionGoFiles(files []cachedGoFileMeta, localRoot string) (local, external []cachedGoFileMeta) {
	if len(files) == 0 {
		return nil, nil
	}
	for _, gf := range files {
		if isUnderLocalRoot(gf.Path, localRoot) {
			local = append(local, gf)
		} else {
			external = append(external, gf)
		}
	}
	sort.Slice(local, func(i, j int) bool { return local[i].Path < local[j].Path })
	sort.Slice(external, func(i, j int) bool { return external[i].Path < external[j].Path })
	return local, external
}

func partitionTestFiles(files []cachedTestFileMeta, localRoot string) (local, external []cachedTestFileMeta) {
	if len(files) == 0 {
		return nil, nil
	}
	for _, tf := range files {
		if isUnderLocalRoot(tf.Path, localRoot) {
			local = append(local, tf)
		} else {
			external = append(external, tf)
		}
	}
	sort.Slice(local, func(i, j int) bool { return local[i].Path < local[j].Path })
	sort.Slice(external, func(i, j int) bool { return external[i].Path < external[j].Path })
	return local, external
}

type preloadBinWriter struct {
	buf []byte
}

func (w *preloadBinWriter) uvarint(v uint64) {
	w.buf = binary.AppendUvarint(w.buf, v)
}

func (w *preloadBinWriter) bool(b bool) {
	if b {
		w.buf = append(w.buf, 1)
	} else {
		w.buf = append(w.buf, 0)
	}
}

func (w *preloadBinWriter) str(s string) {
	w.uvarint(uint64(len(s)))
	w.buf = append(w.buf, s...)
}

func (w *preloadBinWriter) bytes(b []byte) {
	w.uvarint(uint64(len(b)))
	w.buf = append(w.buf, b...)
}

func (w *preloadBinWriter) strSlice(xs []string) {
	w.uvarint(uint64(len(xs)))
	for _, s := range xs {
		w.str(s)
	}
}

func (w *preloadBinWriter) fileHashes(xs []preloadFileHash) {
	w.uvarint(uint64(len(xs)))
	for _, x := range xs {
		w.str(x.Path)
		w.str(x.Hash)
	}
}

func (w *preloadBinWriter) dirStats(xs []depfileDirStat) {
	w.uvarint(uint64(len(xs)))
	for _, d := range xs {
		w.str(d.Path)
		w.bool(d.Exists)
		w.str(d.Hash)
	}
}

func (w *preloadBinWriter) goFiles(xs []cachedGoFileMeta) {
	w.uvarint(uint64(len(xs)))
	for _, gf := range xs {
		w.str(gf.Path)
		w.str(gf.ContentHash)
		w.str(gf.HeaderSig)
		w.bool(gf.Sensitive)
	}
}

func (w *preloadBinWriter) testFiles(xs []cachedTestFileMeta) {
	w.uvarint(uint64(len(xs)))
	for _, tf := range xs {
		w.str(tf.Path)
		w.str(tf.ContentHash)
		w.bool(tf.Matched)
		w.str(tf.HeaderSig)
	}
}

type preloadBinReader struct {
	buf []byte
	pos int
}

func (r *preloadBinReader) remaining() int {
	return len(r.buf) - r.pos
}

func (r *preloadBinReader) uvarint() (uint64, error) {
	if r.pos >= len(r.buf) {
		return 0, errInvalidPreloadCodec
	}
	v, n := binary.Uvarint(r.buf[r.pos:])
	if n <= 0 {
		return 0, errInvalidPreloadCodec
	}
	r.pos += n
	return v, nil
}

func (r *preloadBinReader) count() (int, error) {
	v, err := r.uvarint()
	if err != nil || v > uint64(r.remaining()) {
		return 0, errInvalidPreloadCodec
	}
	return int(v), nil
}

func (r *preloadBinReader) bool() (bool, error) {
	if r.pos >= len(r.buf) {
		return false, errInvalidPreloadCodec
	}
	b := r.buf[r.pos]
	r.pos++
	if b > 1 {
		return false, errInvalidPreloadCodec
	}
	return b == 1, nil
}

func (r *preloadBinReader) str() (string, error) {
	n, err := r.count()
	if err != nil {
		return "", err
	}
	s := string(r.buf[r.pos : r.pos+n])
	r.pos += n
	return s, nil
}

func (r *preloadBinReader) bytesCopy() ([]byte, error) {
	n, err := r.count()
	if err != nil {
		return nil, err
	}
	out := make([]byte, n)
	copy(out, r.buf[r.pos:r.pos+n])
	r.pos += n
	return out, nil
}

func (r *preloadBinReader) strSlice() ([]string, error) {
	n, err := r.count()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]string, n)
	for i := range n {
		s, err := r.str()
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}

func (r *preloadBinReader) fileHashes() ([]preloadFileHash, error) {
	n, err := r.count()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]preloadFileHash, n)
	for i := range n {
		p, err := r.str()
		if err != nil {
			return nil, err
		}
		h, err := r.str()
		if err != nil {
			return nil, err
		}
		out[i] = preloadFileHash{Path: p, Hash: h}
	}
	return out, nil
}

func (r *preloadBinReader) dirStats() ([]depfileDirStat, error) {
	n, err := r.count()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]depfileDirStat, n)
	for i := range n {
		p, err := r.str()
		if err != nil {
			return nil, err
		}
		exists, err := r.bool()
		if err != nil {
			return nil, err
		}
		h, err := r.str()
		if err != nil {
			return nil, err
		}
		out[i] = depfileDirStat{Path: p, Exists: exists, Hash: h}
	}
	return out, nil
}

func (r *preloadBinReader) goFiles() ([]cachedGoFileMeta, error) {
	n, err := r.count()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]cachedGoFileMeta, n)
	for i := range n {
		p, err := r.str()
		if err != nil {
			return nil, err
		}
		ch, err := r.str()
		if err != nil {
			return nil, err
		}
		hs, err := r.str()
		if err != nil {
			return nil, err
		}
		sens, err := r.bool()
		if err != nil {
			return nil, err
		}
		out[i] = cachedGoFileMeta{
			Path:        p,
			ContentHash: ch,
			HeaderSig:   hs,
			Sensitive:   sens,
		}
	}
	return out, nil
}

func (r *preloadBinReader) testFiles() ([]cachedTestFileMeta, error) {
	n, err := r.count()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]cachedTestFileMeta, n)
	for i := range n {
		p, err := r.str()
		if err != nil {
			return nil, err
		}
		ch, err := r.str()
		if err != nil {
			return nil, err
		}
		matched, err := r.bool()
		if err != nil {
			return nil, err
		}
		hs, err := r.str()
		if err != nil {
			return nil, err
		}
		out[i] = cachedTestFileMeta{
			Path:        p,
			ContentHash: ch,
			Matched:     matched,
			HeaderSig:   hs,
		}
	}
	return out, nil
}

func marshalPreloadExecutableReceipt(rec *preloadExecutableReceipt) []byte {
	est := 512 +
		(len(rec.LocalFiles)+len(rec.ExternalFiles)+len(rec.LinkFiles))*160 +
		(len(rec.LocalDirs)+len(rec.ExternalDirs))*140 +
		(len(rec.WatchedMiss)+len(rec.LinkMissing))*80
	w := preloadBinWriter{buf: make([]byte, 0, est)}
	w.buf = append(w.buf, preloadExeMagic...)
	w.uvarint(uint64(rec.Version))
	w.str(rec.InvocationKey)
	w.str(rec.OutputPath)
	w.str(rec.ExcludeOutputPath)
	w.str(rec.Action)
	w.str(rec.OutputHash)
	w.uvarint(uint64(rec.OutputMode))
	w.str(rec.DriverJob)
	w.strSlice(rec.Args)
	w.fileHashes(rec.LinkFiles)
	w.strSlice(rec.LinkMissing)
	w.uvarint(uint64(len(rec.ExternLinks)))
	for _, ext := range rec.ExternLinks {
		w.str(ext.Spec)
		w.strSlice(ext.Args)
	}
	w.fileHashes(rec.LocalFiles)
	w.fileHashes(rec.ExternalFiles)
	w.testFiles(rec.LocalTestFiles)
	w.testFiles(rec.ExternalTestFiles)
	w.dirStats(rec.LocalDirs)
	w.dirStats(rec.ExternalDirs)
	w.strSlice(rec.WatchedMiss)
	return w.buf
}

func peekPreloadExecutableHeader(raw []byte) (version int, invKey, outputPath string, ok bool) {
	if len(raw) < len(preloadExeMagic) || string(raw[:len(preloadExeMagic)]) != preloadExeMagic {
		return 0, "", "", false
	}
	r := preloadBinReader{buf: raw, pos: len(preloadExeMagic)}
	ver, err := r.uvarint()
	if err != nil {
		return 0, "", "", false
	}
	invKey, err = r.str()
	if err != nil {
		return 0, "", "", false
	}
	outputPath, err = r.str()
	if err != nil {
		return 0, "", "", false
	}
	return int(ver), invKey, outputPath, true
}

func unmarshalPreloadExecutableReceipt(raw []byte, rec *preloadExecutableReceipt) error {
	if len(raw) < len(preloadExeMagic) || string(raw[:len(preloadExeMagic)]) != preloadExeMagic {
		return errInvalidPreloadCodec
	}
	r := preloadBinReader{buf: raw, pos: len(preloadExeMagic)}
	ver, err := r.uvarint()
	if err != nil {
		return err
	}
	rec.Version = int(ver)
	if rec.InvocationKey, err = r.str(); err != nil {
		return err
	}
	if rec.OutputPath, err = r.str(); err != nil {
		return err
	}
	if rec.ExcludeOutputPath, err = r.str(); err != nil {
		return err
	}
	if rec.Action, err = r.str(); err != nil {
		return err
	}
	if rec.OutputHash, err = r.str(); err != nil {
		return err
	}
	mode, err := r.uvarint()
	if err != nil {
		return err
	}
	rec.OutputMode = os.FileMode(mode)
	if rec.DriverJob, err = r.str(); err != nil {
		return err
	}
	if rec.Args, err = r.strSlice(); err != nil {
		return err
	}
	if rec.LinkFiles, err = r.fileHashes(); err != nil {
		return err
	}
	if rec.LinkMissing, err = r.strSlice(); err != nil {
		return err
	}
	nExt, err := r.count()
	if err != nil {
		return err
	}
	if nExt > 0 {
		rec.ExternLinks = make([]preloadExternLink, nExt)
		for i := range nExt {
			spec, err := r.str()
			if err != nil {
				return err
			}
			args, err := r.strSlice()
			if err != nil {
				return err
			}
			rec.ExternLinks[i] = preloadExternLink{Spec: spec, Args: args}
		}
	}
	if rec.LocalFiles, err = r.fileHashes(); err != nil {
		return err
	}
	if rec.ExternalFiles, err = r.fileHashes(); err != nil {
		return err
	}
	if rec.LocalTestFiles, err = r.testFiles(); err != nil {
		return err
	}
	if rec.ExternalTestFiles, err = r.testFiles(); err != nil {
		return err
	}
	if rec.LocalDirs, err = r.dirStats(); err != nil {
		return err
	}
	if rec.ExternalDirs, err = r.dirStats(); err != nil {
		return err
	}
	if rec.WatchedMiss, err = r.strSlice(); err != nil {
		return err
	}
	if r.remaining() != 0 {
		return errInvalidPreloadCodec
	}
	return nil
}

func marshalCachedPkgGraph(rec *cachedPkgGraph) []byte {
	est := 512 + len(rec.GraphJSON) +
		(len(rec.LocalGoFiles)+len(rec.ExternalGoFiles))*220 +
		(len(rec.LocalStrictFiles)+len(rec.ExternalStrictFiles))*160 +
		(len(rec.LocalDirs)+len(rec.ExternalDirs))*140 +
		len(rec.WatchedMiss)*80
	w := preloadBinWriter{buf: make([]byte, 0, est)}
	w.buf = append(w.buf, preloadGraphMagic...)
	w.uvarint(uint64(rec.Version))
	w.str(rec.Key)
	w.str(rec.ExcludeOutputPath)
	w.strSlice(rec.PatchImports)
	w.dirStats(rec.LocalDirs)
	w.dirStats(rec.ExternalDirs)
	w.strSlice(rec.WatchedMiss)
	w.fileHashes(rec.LocalStrictFiles)
	w.fileHashes(rec.ExternalStrictFiles)
	w.goFiles(rec.LocalGoFiles)
	w.goFiles(rec.ExternalGoFiles)
	w.testFiles(rec.LocalTestFiles)
	w.testFiles(rec.ExternalTestFiles)
	w.bytes(rec.GraphJSON)
	return w.buf
}

func unmarshalCachedPkgGraph(raw []byte, rec *cachedPkgGraph) error {
	if len(raw) < len(preloadGraphMagic) || string(raw[:len(preloadGraphMagic)]) != preloadGraphMagic {
		return errInvalidPreloadCodec
	}
	r := preloadBinReader{buf: raw, pos: len(preloadGraphMagic)}
	ver, err := r.uvarint()
	if err != nil {
		return err
	}
	rec.Version = int(ver)
	if rec.Key, err = r.str(); err != nil {
		return err
	}
	if rec.ExcludeOutputPath, err = r.str(); err != nil {
		return err
	}
	if rec.PatchImports, err = r.strSlice(); err != nil {
		return err
	}
	if rec.LocalDirs, err = r.dirStats(); err != nil {
		return err
	}
	if rec.ExternalDirs, err = r.dirStats(); err != nil {
		return err
	}
	if rec.WatchedMiss, err = r.strSlice(); err != nil {
		return err
	}
	if rec.LocalStrictFiles, err = r.fileHashes(); err != nil {
		return err
	}
	if rec.ExternalStrictFiles, err = r.fileHashes(); err != nil {
		return err
	}
	if rec.LocalGoFiles, err = r.goFiles(); err != nil {
		return err
	}
	if rec.ExternalGoFiles, err = r.goFiles(); err != nil {
		return err
	}
	if rec.LocalTestFiles, err = r.testFiles(); err != nil {
		return err
	}
	if rec.ExternalTestFiles, err = r.testFiles(); err != nil {
		return err
	}
	if rec.GraphJSON, err = r.bytesCopy(); err != nil {
		return err
	}
	if r.remaining() != 0 {
		return errInvalidPreloadCodec
	}
	return nil
}
