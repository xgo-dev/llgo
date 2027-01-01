package packages

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xgo-dev/llgo/toolchain"
)

var stdScanCacheMagic = [8]byte{'L', 'L', 'G', 'P', 'S', 'C', '0', '1'}

const stdScanSettleAge = 60 * time.Second

type cachedStdScanEntry struct {
	mtimeNS int64
	size    int64
	sd      *scannedDir
}

type stdScanCache struct {
	mu      sync.RWMutex
	path    string
	goroot  string
	entries map[string]cachedStdScanEntry
	dirty   bool
}

var (
	memStdScanMu    sync.RWMutex
	memStdScanCache = make(map[string]*stdScanCache)
)

func stdScanCacheKey(goTC *toolchain.GoToolchain, bc *buildContext) string {
	h := sha256.New()
	writeScanStr := func(s string) {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(len(s)))
		h.Write(b[:])
		h.Write([]byte(s))
	}
	writeScanStr("llgo-std-scan-v1")
	fp := goTC.Fingerprint()
	h.Write(fp[:])
	writeScanStr(goTC.GOROOT)
	writeScanStr(bc.goos)
	writeScanStr(bc.goarch)
	tags := make([]string, 0, len(bc.tags))
	for t, on := range bc.tags {
		if on {
			tags = append(tags, t)
		}
	}
	slices.Sort(tags)
	for _, t := range tags {
		writeScanStr(t)
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:16])
}

func openStdScanCache(cacheDir string, goTC *toolchain.GoToolchain, bc *buildContext) *stdScanCache {
	if goTC == nil || goTC.GOROOT == "" || bc == nil {
		return nil
	}
	key := stdScanCacheKey(goTC, bc)
	memKey := key + "\x00" + filepath.Clean(cacheDir)

	memStdScanMu.RLock()
	if sc, ok := memStdScanCache[memKey]; ok {
		memStdScanMu.RUnlock()
		return sc
	}
	memStdScanMu.RUnlock()

	diskPath := ""
	if trimmed := strings.TrimSpace(cacheDir); trimmed != "" {
		diskPath = filepath.Join(filepath.Clean(trimmed), "toolchain", "pkgscan-"+key+".bin")
	}

	sc := &stdScanCache{
		path:    diskPath,
		goroot:  filepath.Clean(goTC.GOROOT),
		entries: make(map[string]cachedStdScanEntry, 256),
	}
	if diskPath != "" {
		sc.loadDisk()
	}

	memStdScanMu.Lock()
	if existing, ok := memStdScanCache[memKey]; ok {
		memStdScanMu.Unlock()
		return existing
	}
	memStdScanCache[memKey] = sc
	memStdScanMu.Unlock()
	return sc
}

func (c *stdScanCache) eligibleDir(dir string, bc *buildContext) (string, os.FileInfo, bool) {
	if c == nil || bc == nil {
		return "", nil, false
	}
	clean := filepath.Clean(dir)
	if bc.hasOverlayInDir(clean) || !isSubpath(c.goroot, clean) {
		return "", nil, false
	}
	info, err := os.Stat(clean)
	if err != nil || !info.IsDir() {
		return "", nil, false
	}
	// Require settled directory mtime so temporary test GOROOT fixtures
	// mutated in place never hit a stale scan entry.
	age := time.Since(info.ModTime())
	if age < stdScanSettleAge && age > -stdScanSettleAge {
		return "", nil, false
	}
	return clean, info, true
}

func (c *stdScanCache) lookup(dir string, bc *buildContext) (*scannedDir, bool) {
	clean, info, ok := c.eligibleDir(dir, bc)
	if !ok {
		return nil, false
	}
	c.mu.RLock()
	ent, hit := c.entries[clean]
	c.mu.RUnlock()
	if !hit || ent.sd == nil || ent.mtimeNS != info.ModTime().UnixNano() || ent.size != info.Size() {
		return nil, false
	}
	return ent.sd, true
}

func (c *stdScanCache) store(dir string, bc *buildContext, sd *scannedDir) {
	if sd == nil {
		return
	}
	clean, info, ok := c.eligibleDir(dir, bc)
	if !ok {
		return
	}
	mtimeNS := info.ModTime().UnixNano()
	sz := info.Size()
	c.mu.Lock()
	prev, exists := c.entries[clean]
	if !exists || prev.mtimeNS != mtimeNS || prev.size != sz {
		c.entries[clean] = cachedStdScanEntry{mtimeNS: mtimeNS, size: sz, sd: sd}
		c.dirty = true
	}
	c.mu.Unlock()
}

func (c *stdScanCache) flushDisk() {
	if c == nil || c.path == "" {
		return
	}
	c.mu.Lock()
	if !c.dirty {
		c.mu.Unlock()
		return
	}
	c.dirty = false
	dirs := make([]string, 0, len(c.entries))
	snap := make(map[string]cachedStdScanEntry, len(c.entries))
	for k, v := range c.entries {
		dirs = append(dirs, k)
		snap[k] = v
	}
	c.mu.Unlock()

	slices.Sort(dirs)
	buf := make([]byte, 0, len(dirs)*256+16)
	buf = append(buf, stdScanCacheMagic[:]...)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(dirs)))
	appendStr := func(s string) {
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(s)))
		buf = append(buf, s...)
	}
	appendSlice := func(xs []string) {
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(xs)))
		for _, x := range xs {
			appendStr(x)
		}
	}
	for _, dir := range dirs {
		ent := snap[dir]
		sd := ent.sd
		appendStr(dir)
		buf = binary.LittleEndian.AppendUint64(buf, uint64(ent.mtimeNS))
		buf = binary.LittleEndian.AppendUint64(buf, uint64(ent.size))
		appendStr(sd.pkgName)
		if sd.hasImportC {
			buf = append(buf, 1)
		} else {
			buf = append(buf, 0)
		}
		appendSlice(sd.goFiles)
		appendSlice(sd.asmFiles)
		appendSlice(sd.nativeFiles)
		appendSlice(sd.headerFiles)
		appendSlice(sd.embedFiles)
		appendSlice(sd.asmGlobalDefs)
		appendSlice(sd.darwinFwks)
		appendSlice(sd.imports)
	}

	parent := filepath.Dir(c.path)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(parent, ".pkgscan-*")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(buf); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, c.path); err != nil {
		_ = os.Remove(tmpPath)
	}
}

func (c *stdScanCache) loadDisk() {
	raw, err := os.ReadFile(c.path)
	if err != nil || len(raw) < len(stdScanCacheMagic)+4 {
		return
	}
	if !slices.Equal(raw[:len(stdScanCacheMagic)], stdScanCacheMagic[:]) {
		return
	}
	off := len(stdScanCacheMagic)
	readU32 := func() (uint32, bool) {
		if off+4 > len(raw) {
			return 0, false
		}
		v := binary.LittleEndian.Uint32(raw[off : off+4])
		off += 4
		return v, true
	}
	readU64 := func() (uint64, bool) {
		if off+8 > len(raw) {
			return 0, false
		}
		v := binary.LittleEndian.Uint64(raw[off : off+8])
		off += 8
		return v, true
	}
	readStr := func() (string, bool) {
		n, ok := readU32()
		if !ok || int(n) < 0 || off+int(n) > len(raw) {
			return "", false
		}
		s := string(raw[off : off+int(n)])
		off += int(n)
		return s, true
	}
	readSlice := func() ([]string, bool) {
		n, ok := readU32()
		if !ok || n > 1<<20 {
			return nil, false
		}
		if n == 0 {
			return nil, true
		}
		out := make([]string, n)
		for i := range out {
			s, sok := readStr()
			if !sok {
				return nil, false
			}
			out[i] = s
		}
		return out, true
	}

	count, ok := readU32()
	if !ok || count > 65536 {
		return
	}
	loaded := make(map[string]cachedStdScanEntry, count)
	for range count {
		dir, ok1 := readStr()
		mtimeNS, ok2 := readU64()
		sz, ok3 := readU64()
		pkgName, ok4 := readStr()
		if !ok1 || !ok2 || !ok3 || !ok4 || off >= len(raw) {
			return
		}
		hasC := raw[off] != 0
		off++
		goFiles, ok5 := readSlice()
		asmFiles, ok6 := readSlice()
		natFiles, ok7 := readSlice()
		hdrFiles, ok8 := readSlice()
		embFiles, ok9 := readSlice()
		asmDefs, ok10 := readSlice()
		fwks, ok11 := readSlice()
		imps, ok12 := readSlice()
		if !ok5 || !ok6 || !ok7 || !ok8 || !ok9 || !ok10 || !ok11 || !ok12 {
			return
		}
		loaded[dir] = cachedStdScanEntry{
			mtimeNS: int64(mtimeNS),
			size:    int64(sz),
			sd: &scannedDir{
				pkgName:       pkgName,
				hasImportC:    hasC,
				goFiles:       goFiles,
				asmFiles:      asmFiles,
				nativeFiles:   natFiles,
				headerFiles:   hdrFiles,
				embedFiles:    embFiles,
				asmGlobalDefs: asmDefs,
				darwinFwks:    fwks,
				imports:       imps,
			},
		}
	}
	if off != len(raw) {
		return
	}
	c.entries = loaded
}
