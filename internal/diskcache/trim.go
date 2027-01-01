package diskcache

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// TrimStats summarizes the result of a DiskCache.Trim invocation.
type TrimStats struct {
	Skipped       bool
	RemovedFiles  int
	RemovedBytes  int64
	RetainedFiles int
}

// Trim expires stale cache entries safely in the presence of concurrent builds.
// Following cmd/go/internal/cache:
//  1. Coordinates via `trim.lock` and checks `trim.txt` against TrimInterval
//     (treating timestamps more than MtimeInterval in the future as corrupt so
//     clock skew cannot disable trimming indefinitely).
//  2. Publishes the updated `trim.txt` timestamp BEFORE scanning shards so
//     sibling processes skip redundant directory walks.
//  3. Deletes only entries older than `now - TrimLimit - MtimeInterval`,
//     including stale `.llgo-pub-*` files, `tmp/put-*` files, and crashed
//     `work/build-*` directories, preserving all actively used files.
func (c *DiskCache) Trim() (TrimStats, error) {
	if c == nil {
		return TrimStats{Skipped: true}, nil
	}
	now := c.now()
	trimFile := filepath.Join(c.dir, "trim.txt")
	trimLock := filepath.Join(c.dir, "locks", "trim.lock")

	unlock, err := lockFile(trimLock)
	if err != nil {
		return TrimStats{}, fmt.Errorf("diskcache: lock trim state: %w", err)
	}
	shouldTrim := true
	if raw, rerr := readFileResilient(trimFile); rerr == nil {
		if sec, perr := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); perr == nil {
			d := now.Sub(time.Unix(sec, 0))
			if d < c.trimInterval && d > -c.mtimeInterval {
				shouldTrim = false
			}
		}
	}
	if shouldTrim {
		ts := fmt.Appendf(nil, "%d\n", now.Unix())
		if werr := PublishFile(trimFile, ts, cacheFilePerm); werr != nil {
			_ = unlock()
			return TrimStats{}, fmt.Errorf("diskcache: update trim.txt: %w", werr)
		}
	}
	if uerr := unlock(); uerr != nil {
		return TrimStats{}, uerr
	}
	if !shouldTrim {
		return TrimStats{Skipped: true}, nil
	}

	cutoff := now.Add(-(c.trimLimit + c.mtimeInterval))
	var stats TrimStats
	for i := range 256 {
		shardDir := filepath.Join(c.dir, fmt.Sprintf("%02x", i))
		entries, err := os.ReadDir(shardDir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			info, err := ent.Info()
			if err != nil {
				continue
			}
			name := ent.Name()
			isCacheEntry := strings.HasSuffix(name, "-a") || strings.HasSuffix(name, "-d")
			isPublishTmp := strings.HasPrefix(name, ".llgo-pub-")
			if !isCacheEntry && !isPublishTmp {
				continue
			}
			if info.ModTime().Before(cutoff) {
				if os.Remove(filepath.Join(shardDir, name)) == nil {
					stats.RemovedFiles++
					stats.RemovedBytes += info.Size()
				}
			} else if isCacheEntry {
				stats.RetainedFiles++
			}
		}
	}

	// Clean up orphaned `.llgo-pub-*` files in the cache root, stale `tmp/put-*`
	// temp files, and crashed `work/build-*` directories using the same
	// conservative cutoff so slow active builds are never unlinked.
	if entries, err := os.ReadDir(c.dir); err == nil {
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasPrefix(ent.Name(), ".llgo-pub-") {
				continue
			}
			if info, err := ent.Info(); err == nil && info.ModTime().Before(cutoff) {
				if os.Remove(filepath.Join(c.dir, ent.Name())) == nil {
					stats.RemovedFiles++
					stats.RemovedBytes += info.Size()
				}
			}
		}
	}
	if entries, err := os.ReadDir(filepath.Join(c.dir, "tmp")); err == nil {
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasPrefix(ent.Name(), "put-") {
				continue
			}
			if info, err := ent.Info(); err == nil && info.ModTime().Before(cutoff) {
				if os.Remove(filepath.Join(c.dir, "tmp", ent.Name())) == nil {
					stats.RemovedFiles++
					stats.RemovedBytes += info.Size()
				}
			}
		}
	}
	if entries, err := os.ReadDir(filepath.Join(c.dir, "work")); err == nil {
		for _, ent := range entries {
			if !ent.IsDir() || !strings.HasPrefix(ent.Name(), "build-") {
				continue
			}
			if info, err := ent.Info(); err == nil && info.ModTime().Before(cutoff) {
				if os.RemoveAll(filepath.Join(c.dir, "work", ent.Name())) == nil {
					stats.RemovedFiles++
				}
			}
		}
	}
	return stats, nil
}
