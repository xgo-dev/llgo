// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/xgo-dev/llgo/cmd/compiler/packages"
)

// preloadFSWorkers caps filesystem metadata/hash concurrency to avoid kernel
// VFS lock contention (notably APFS open/stat/readdir on Darwin).
func preloadFSWorkers(workers int) int {
	w := max(1, workers)
	if runtime.GOOS == "darwin" {
		return min(w, 4)
	}
	return min(w, 8)
}

// preloadScanCache deduplicates filesystem reads across a single build's
// pre-load checks (executable receipt check, runtime altgraph check, and app
// pkggraph check) and carries T1-verified file/directory digests into
// capturePreLoadExecutable. It is NEVER used by publish() /
// verifyUnchangedOnDisk(), which always re-reads directly from disk.
type preloadScanCache struct {
	fileHash             sync.Map // cleanPath -> func() (string, error)
	dirEntries           sync.Map // cleanDir  -> func() ([]os.DirEntry, error)
	verifiedFiles        sync.Map // cleanPath -> string (SHA-256 verified at T1)
	verifiedDirs         sync.Map // verifiedDirKey -> depfileDirStat
	verifiedDirTestFiles sync.Map // cleanDir -> []cachedTestFileMeta
	verifiedPkgs         sync.Map // *packages.Package -> struct{}
}

type verifiedDirKey struct {
	dir         string
	excludeName string
}

func newPreloadScanCache() *preloadScanCache {
	return &preloadScanCache{}
}

func (sc *preloadScanCache) digestFile(path string) (string, error) {
	if sc == nil {
		return digestFile(path)
	}
	clean := filepath.Clean(path)
	if v, ok := sc.fileHash.Load(clean); ok {
		return v.(func() (string, error))()
	}
	fn := sync.OnceValues(func() (string, error) {
		return digestFile(clean)
	})
	actual, _ := sc.fileHash.LoadOrStore(clean, fn)
	return actual.(func() (string, error))()
}

func (sc *preloadScanCache) readDir(dir string) ([]os.DirEntry, error) {
	if sc == nil {
		return os.ReadDir(dir)
	}
	clean := filepath.Clean(dir)
	if v, ok := sc.dirEntries.Load(clean); ok {
		return v.(func() ([]os.DirEntry, error))()
	}
	fn := sync.OnceValues(func() ([]os.DirEntry, error) {
		return os.ReadDir(clean)
	})
	actual, _ := sc.dirEntries.LoadOrStore(clean, fn)
	return actual.(func() ([]os.DirEntry, error))()
}

func (sc *preloadScanCache) recordVerifiedFile(path, sum string) {
	if sc == nil || path == "" || sum == "" {
		return
	}
	sc.verifiedFiles.Store(filepath.Clean(path), sum)
}

func (sc *preloadScanCache) verifiedFile(path string) (string, bool) {
	if sc == nil || path == "" {
		return "", false
	}
	v, ok := sc.verifiedFiles.Load(filepath.Clean(path))
	if !ok {
		return "", false
	}
	return v.(string), true
}

func (sc *preloadScanCache) recordVerifiedDir(stat depfileDirStat, excludeName string) {
	if sc == nil || stat.Path == "" {
		return
	}
	sc.verifiedDirs.Store(verifiedDirKey{dir: filepath.Clean(stat.Path), excludeName: excludeName}, stat)
}

func (sc *preloadScanCache) verifiedDir(dir, excludeName string) (depfileDirStat, bool) {
	if sc == nil || dir == "" {
		return depfileDirStat{}, false
	}
	v, ok := sc.verifiedDirs.Load(verifiedDirKey{dir: filepath.Clean(dir), excludeName: excludeName})
	if !ok {
		return depfileDirStat{}, false
	}
	return v.(depfileDirStat), true
}

func (sc *preloadScanCache) recordVerifiedDirTestFiles(dir string, files []cachedTestFileMeta) {
	if sc == nil || dir == "" {
		return
	}
	sc.verifiedDirTestFiles.Store(filepath.Clean(dir), files)
}

func (sc *preloadScanCache) dirTestFiles(dir string) ([]cachedTestFileMeta, bool) {
	if sc == nil || dir == "" {
		return nil, false
	}
	v, ok := sc.verifiedDirTestFiles.Load(filepath.Clean(dir))
	if !ok {
		return nil, false
	}
	return v.([]cachedTestFileMeta), true
}

func (sc *preloadScanCache) markVerifiedPackages(roots []*packages.Package) {
	if sc == nil || len(roots) == 0 {
		return
	}
	packages.Visit(roots, func(p *packages.Package) bool {
		if p == nil {
			return false
		}
		sc.verifiedPkgs.Store(p, struct{}{})
		return true
	}, nil)
}

func (sc *preloadScanCache) isVerifiedPkg(p *packages.Package) bool {
	if sc == nil || p == nil {
		return false
	}
	_, ok := sc.verifiedPkgs.Load(p)
	return ok
}

func (sc *preloadScanCache) seedSourceDigests(sd *sourceDigests, files []preloadFileHash) {
	if sd == nil {
		return
	}
	for _, f := range files {
		sd.verifyOrRecord(f.Path, f.Hash)
	}
}

func parallelCheck(n, workers int, fn func(i int) bool) bool {
	if n <= 0 {
		return true
	}
	if workers <= 1 || n < 8 {
		for i := range n {
			if !fn(i) {
				return false
			}
		}
		return true
	}
	var next atomic.Int64
	var failed atomic.Bool
	nw := min(workers, n)
	var wg sync.WaitGroup
	wg.Add(nw)
	for range nw {
		go func() {
			defer wg.Done()
			for {
				if failed.Load() {
					return
				}
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				if !fn(i) {
					failed.Store(true)
					return
				}
			}
		}()
	}
	wg.Wait()
	return !failed.Load()
}

func verifyWatchedDirsWithCache(dirs []depfileDirStat, excludeDir, excludeName string, workers int, cache *preloadScanCache) bool {
	return parallelCheck(len(dirs), workers, func(i int) bool {
		d := dirs[i]
		entries, err := cache.readDir(d.Path)
		if err != nil {
			return os.IsNotExist(err) && !d.Exists
		}
		skip := ""
		if d.Path == excludeDir {
			skip = excludeName
		}
		return d.Exists && hashDirEntriesExcluding(entries, skip) == d.Hash
	})
}

func verifyWatchedFileListWithCache(files []preloadFileHash, workers int, cache *preloadScanCache) bool {
	return parallelCheck(len(files), workers, func(i int) bool {
		f := files[i]
		got, err := cache.digestFile(f.Path)
		return err == nil && got == f.Hash
	})
}

func verifyMissingPathsParallel(paths []string, workers int) bool {
	return parallelCheck(len(paths), workers, func(i int) bool {
		_, err := os.Stat(paths[i])
		return os.IsNotExist(err)
	})
}
