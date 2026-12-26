package dag

import (
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"sync"
)

var (
	compilerDigestOnce sync.Once
	compilerDigestVal  [32]byte

	// compilerDigestFunc allows unit tests to simulate distinct compiler binaries
	// without spawning a second executable.
	compilerDigestFunc = processCompilerDigest
)

func processCompilerDigest() [32]byte {
	compilerDigestOnce.Do(func() {
		compilerDigestVal = computeExecutableDigest()
	})
	return compilerDigestVal
}

func computeExecutableDigest() [32]byte {
	fallback := sha256.Sum256([]byte("llgo-compiler-fallback:" + driverConfigRevision))
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return fallback
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		exe = resolved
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
