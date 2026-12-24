package packages

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// parseEmbedLine parses space-separated (optionally double-quoted or backtick-quoted)
// patterns after //go:embed.
func parseEmbedLine(s string) ([]string, error) {
	var patterns []string
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r') {
			i++
		}
		if i >= len(s) {
			break
		}
		switch s[i] {
		case '"':
			end := i + 1
			for end < len(s) {
				if s[end] == '\\' && end+1 < len(s) {
					end += 2
					continue
				}
				if s[end] == '"' {
					break
				}
				end++
			}
			if end >= len(s) {
				return nil, fmt.Errorf("invalid //go:embed pattern: unterminated quote")
			}
			u, err := strconv.Unquote(s[i : end+1])
			if err != nil {
				return nil, fmt.Errorf("invalid //go:embed pattern: %w", err)
			}
			patterns = append(patterns, u)
			i = end + 1
		case '`':
			end := strings.IndexByte(s[i+1:], '`')
			if end < 0 {
				return nil, fmt.Errorf("invalid //go:embed pattern: unterminated raw quote")
			}
			patterns = append(patterns, s[i+1:i+1+end])
			i = i + 2 + end
		default:
			start := i
			for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' {
				i++
			}
			patterns = append(patterns, s[start:i])
		}
	}
	return patterns, nil
}

// expandEmbedPattern expands one //go:embed pattern relative to pkgDir following
// Go embed rules (supporting `all:` prefix, globs, directories, Config.Overlay
// virtual additions/deletions, and rejecting `..`).
func (bc *buildContext) expandEmbedPattern(pkgDir, pat string) ([]string, error) {
	all := false
	if strings.HasPrefix(pat, "all:") {
		all = true
		pat = strings.TrimPrefix(pat, "all:")
	}
	if pat == "" || strings.HasPrefix(pat, "/") || strings.Contains(pat, "\\") {
		return nil, fmt.Errorf("invalid //go:embed pattern %q", pat)
	}
	cleaned := path.Clean(pat)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return nil, fmt.Errorf("invalid //go:embed pattern %q", pat)
	}
	if _, err := path.Match(cleaned, ""); err != nil {
		return nil, fmt.Errorf("invalid //go:embed glob %q: %w", pat, err)
	}

	rootFS := bc.embedFS(pkgDir)
	matches, err := fs.Glob(rootFS, cleaned)
	if err != nil {
		return nil, fmt.Errorf("expand //go:embed %q: %w", pat, err)
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("pattern %s: no matching files found", pat)
	}

	var files []string
	for _, m := range matches {
		info, err := fs.Stat(rootFS, m)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			files = append(files, m)
			continue
		}
		err = fs.WalkDir(rootFS, m, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			if p == m {
				return nil
			}
			base := path.Base(p)
			if !all && (strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_")) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				// Skip nested modules inside embedded directories per Go embed spec.
				if _, merr := fs.Stat(rootFS, path.Join(p, "go.mod")); merr == nil {
					return fs.SkipDir
				}
				return nil
			}
			files = append(files, p)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("pattern %s: no matching files found", pat)
	}
	slices.Sort(files)
	return slices.Compact(files), nil
}

func (bc *buildContext) embedFS(pkgDir string) fs.FS {
	disk := os.DirFS(pkgDir)
	if bc == nil || len(bc.overlay) == 0 {
		return disk
	}
	return &overlayDirFS{
		root:    filepath.Clean(pkgDir),
		disk:    disk,
		overlay: bc.overlay,
	}
}

type overlayDirFS struct {
	root    string
	disk    fs.FS
	overlay map[string][]byte
}

func (o *overlayDirFS) absPath(name string) (string, error) {
	if !fs.ValidPath(name) {
		return "", &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if name == "." {
		return o.root, nil
	}
	return filepath.Join(o.root, filepath.FromSlash(name)), nil
}

func (o *overlayDirFS) hasVirtualDir(absDir string) bool {
	for k, data := range o.overlay {
		if data != nil && isSubpath(absDir, k) {
			return true
		}
	}
	return false
}

func (o *overlayDirFS) Stat(name string) (fs.FileInfo, error) {
	abs, err := o.absPath(name)
	if err != nil {
		return nil, err
	}
	if data, ok := o.overlay[abs]; ok {
		if data == nil {
			return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
		}
		return overlayFileInfo{name: path.Base(name), size: int64(len(data))}, nil
	}
	if o.hasVirtualDir(abs) {
		return overlayFileInfo{name: path.Base(name), dir: true}, nil
	}
	return fs.Stat(o.disk, name)
}

func (o *overlayDirFS) ReadDir(name string) ([]fs.DirEntry, error) {
	abs, err := o.absPath(name)
	if err != nil {
		return nil, err
	}
	if data, ok := o.overlay[abs]; ok {
		if data == nil {
			return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
		}
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}

	entries := make(map[string]fs.DirEntry)
	diskEntries, derr := fs.ReadDir(o.disk, name)
	if derr != nil && !o.hasVirtualDir(abs) {
		return nil, derr
	}
	for _, e := range diskEntries {
		childAbs := filepath.Join(abs, e.Name())
		if data, ok := o.overlay[childAbs]; ok && data == nil {
			continue
		}
		entries[e.Name()] = e
	}
	for k, data := range o.overlay {
		if data == nil || !isSubpath(abs, k) {
			continue
		}
		if filepath.Dir(k) == abs {
			base := filepath.Base(k)
			entries[base] = fs.FileInfoToDirEntry(overlayFileInfo{name: base, size: int64(len(data))})
			continue
		}
		rel, rerr := filepath.Rel(abs, k)
		if rerr != nil || rel == "." {
			continue
		}
		seg := strings.Split(filepath.ToSlash(rel), "/")[0]
		if seg != "" && seg != "." && seg != ".." {
			if _, exists := entries[seg]; !exists {
				entries[seg] = fs.FileInfoToDirEntry(overlayFileInfo{name: seg, dir: true})
			}
		}
	}
	out := make([]fs.DirEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b fs.DirEntry) int {
		return strings.Compare(a.Name(), b.Name())
	})
	return out, nil
}

func (o *overlayDirFS) Open(name string) (fs.File, error) {
	abs, err := o.absPath(name)
	if err != nil {
		return nil, err
	}
	if data, ok := o.overlay[abs]; ok {
		if data == nil {
			return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
		}
		return &overlayMemFile{
			r:    bytes.NewReader(data),
			info: overlayFileInfo{name: path.Base(name), size: int64(len(data))},
		}, nil
	}
	if info, serr := o.Stat(name); serr == nil && info.IsDir() {
		return &overlayMemDir{ofs: o, name: name, info: info}, nil
	}
	return o.disk.Open(name)
}

type overlayFileInfo struct {
	name string
	size int64
	dir  bool
}

func (fi overlayFileInfo) Name() string { return fi.name }
func (fi overlayFileInfo) Size() int64  { return fi.size }
func (fi overlayFileInfo) Mode() fs.FileMode {
	if fi.dir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}
func (fi overlayFileInfo) ModTime() time.Time { return time.Time{} }
func (fi overlayFileInfo) IsDir() bool        { return fi.dir }
func (fi overlayFileInfo) Sys() any           { return nil }

type overlayMemFile struct {
	r    *bytes.Reader
	info overlayFileInfo
}

func (f *overlayMemFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *overlayMemFile) Read(p []byte) (int, error) { return f.r.Read(p) }
func (f *overlayMemFile) Close() error               { return nil }

type overlayMemDir struct {
	ofs     *overlayDirFS
	name    string
	info    fs.FileInfo
	entries []fs.DirEntry
	offset  int
	loaded  bool
}

func (d *overlayMemDir) Stat() (fs.FileInfo, error) { return d.info, nil }
func (d *overlayMemDir) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.name, Err: fs.ErrInvalid}
}
func (d *overlayMemDir) Close() error { return nil }
func (d *overlayMemDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if !d.loaded {
		var err error
		d.entries, err = d.ofs.ReadDir(d.name)
		if err != nil {
			return nil, err
		}
		d.loaded = true
	}
	if n <= 0 {
		out := d.entries[d.offset:]
		d.offset = len(d.entries)
		return out, nil
	}
	if d.offset >= len(d.entries) {
		return nil, io.EOF
	}
	end := min(d.offset+n, len(d.entries))
	out := d.entries[d.offset:end]
	d.offset = end
	return out, nil
}

// nodeSourceOverlay extracts cloned overlay contents for any file paths in a
// GraphNode that are backed by Config.Overlay so downstream consumers can read
// virtual/overridden files directly from GraphNode.SourceOverlay.
func (bc *buildContext) nodeSourceOverlay(pkgDir string, fileSlices [][]string, embedRel []string) map[string][]byte {
	if bc == nil || len(bc.overlay) == 0 {
		return nil
	}
	var out map[string][]byte
	add := func(p string) {
		clean := filepath.Clean(p)
		if data, ok := bc.overlay[clean]; ok && data != nil {
			if out == nil {
				out = make(map[string][]byte)
			}
			out[p] = slices.Clone(data)
		}
	}
	for _, files := range fileSlices {
		for _, f := range files {
			add(f)
		}
	}
	for _, rel := range embedRel {
		add(filepath.Join(pkgDir, filepath.FromSlash(rel)))
	}
	return out
}
