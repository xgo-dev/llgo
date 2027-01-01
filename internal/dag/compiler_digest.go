package dag

import (
	"crypto/sha256"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
)

var (
	compilerDigestOnce sync.Once
	compilerDigestVal  [32]byte
	compilerStatIdxMu  sync.Mutex
	compilerStatIdx    *StatIndex

	// compilerDigestFunc allows unit tests to simulate distinct compiler binaries
	// without spawning a second executable.
	compilerDigestFunc = processCompilerDigest
)

// warmCompilerDigest binds statIdx to the process executable digest lookup so
// settled compiler binaries reuse their verified SHA-256 from StatIndex in one
// stat syscall instead of hashing the entire compiler executable on every CLI
// invocation, while still re-hashing immediately if the binary changes.
func warmCompilerDigest(statIdx *StatIndex) {
	if statIdx == nil {
		return
	}
	compilerStatIdxMu.Lock()
	if compilerStatIdx == nil {
		compilerStatIdx = statIdx
	}
	compilerStatIdxMu.Unlock()
	go func() {
		_ = processCompilerDigest()
	}()
}

func processCompilerDigest() [32]byte {
	compilerDigestOnce.Do(func() {
		compilerStatIdxMu.Lock()
		si := compilerStatIdx
		compilerStatIdxMu.Unlock()
		compilerDigestVal = computeExecutableDigest(si)
	})
	return compilerDigestVal
}

func computeExecutableDigest(statIdx *StatIndex) [32]byte {
	fallback := sha256.Sum256([]byte("llgo-compiler-fallback:" + driverConfigRevision))
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return fallback
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		exe = resolved
	}
	if statIdx != nil {
		if sum, _, err := statIdx.Digest(exe); err == nil {
			return sum
		}
	}
	f, err := os.Open(exe)
	if err != nil {
		return fallback
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fallback
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// writeCompilerRevision mixes both the explicit schema revision and the running
// compiler binary digest into cache keys (mirroring cmd/go's toolID) so codegen
// or lowering changes across commits can never reuse stale cached objects even
// when driverConfigRevision is unchanged.
func writeCompilerRevision(w io.Writer) {
	writeLenStr(w, driverConfigRevision)
	digest := compilerDigestFunc()
	_, _ = w.Write(digest[:])
}

// externalCompilerID isolates a separately installed compiler from the
// driver's caches. The CLI starts its own executable, which is already
// covered by writeCompilerRevision and shares keys with direct calls.
func externalCompilerID(path string) ([32]byte, error) {
	var id [32]byte
	name, err := exec.LookPath(path)
	if err != nil {
		return id, err
	}
	f, err := os.Open(name)
	if err != nil {
		return id, err
	}
	defer f.Close()
	if exe, err := os.Executable(); err == nil {
		self, err1 := os.Stat(exe)
		other, err2 := f.Stat()
		if err1 == nil && err2 == nil && os.SameFile(self, other) {
			return id, nil
		}
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return id, err
	}
	h.Sum(id[:0])
	return id, nil
}

func (d *Driver) compilerKey(key [32]byte) [32]byte {
	if d.externalCompiler == ([32]byte{}) {
		return key
	}
	h := sha256.New()
	h.Write(key[:])
	h.Write(d.externalCompiler[:])
	h.Sum(key[:0])
	return key
}
