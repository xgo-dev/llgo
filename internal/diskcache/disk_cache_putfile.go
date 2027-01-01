package diskcache

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// PutFileWithDigest stores srcPath under actionID using a caller-verified
// SHA-256 outputID and byte size, avoiding a redundant full-file re-hash when
// the caller (e.g. linker.LinkWithPlan) just hashed the artifact. In Verify
// mode it falls back to streaming Put so content is independently re-hashed.
func (c *DiskCache) PutFileWithDigest(actionID, outputID [32]byte, srcPath string, size int64) (ArtifactRef, error) {
	if c == nil {
		return ArtifactRef{}, errors.New("diskcache: nil DiskCache")
	}
	if c.verify || size < 0 {
		f, err := os.Open(srcPath)
		if err != nil {
			return ArtifactRef{}, err
		}
		defer f.Close()
		return c.Put(actionID, f)
	}
	dPath := c.dataPath(outputID)
	now := c.now()
	if existingInfo, serr := lstatResilient(dPath); serr == nil && existingInfo.Mode().IsRegular() && existingInfo.Size() == size {
		if c.customNow {
			_ = touchFileTime(dPath, now)
		} else {
			c.markUsed(dPath, existingInfo)
		}
		aPath := c.actionPath(actionID)
		if err := c.publishActionEntry(actionID, outputID, size, now); err != nil {
			return ArtifactRef{}, fmt.Errorf("diskcache: publish action entry %q: %w", aPath, err)
		}
		if c.customNow {
			_ = touchFileTime(aPath, now)
		}
		c.remoteMisses.Delete(actionID)
		if c.uploader != nil {
			c.enqueueRemotePut(actionID, outputID, size, dPath)
		}
		return ArtifactRef{Path: dPath, Digest: outputID, Size: size}, nil
	}
	srcFile, err := os.Open(srcPath)
	if err != nil {
		return ArtifactRef{}, err
	}
	defer srcFile.Close()

	tmpDir := filepath.Join(c.dir, "tmp")
	if !c.tmpCreated.Load() {
		if err := os.MkdirAll(tmpDir, 0o700); err != nil {
			return ArtifactRef{}, fmt.Errorf("diskcache: create cache tmp dir: %w", err)
		}
		c.tmpCreated.Store(true)
	}
	tmp, err := os.CreateTemp(tmpDir, "put-*")
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("diskcache: create cache temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	written, copyErr := io.Copy(tmp, srcFile)
	chmodErr := tmp.Chmod(cacheFilePerm)
	closeErr := tmp.Close()
	if copyErr != nil {
		return ArtifactRef{}, copyErr
	}
	if chmodErr != nil {
		return ArtifactRef{}, fmt.Errorf("diskcache: chmod cache payload: %w", chmodErr)
	}
	if closeErr != nil {
		return ArtifactRef{}, fmt.Errorf("diskcache: close cache payload: %w", closeErr)
	}
	if written != size {
		if _, serr := srcFile.Seek(0, io.SeekStart); serr != nil {
			return ArtifactRef{}, serr
		}
		return c.Put(actionID, srcFile)
	}
	dShard := filepath.Dir(dPath)
	if !c.shardCreated[outputID[0]].Load() {
		if err := os.MkdirAll(dShard, 0o700); err != nil {
			return ArtifactRef{}, fmt.Errorf("diskcache: create data shard dir: %w", err)
		}
		c.shardCreated[outputID[0]].Store(true)
	}
	if err := renameIfAbsent(tmpPath, dPath); err != nil {
		if info, lerr := lstatResilient(dPath); lerr != nil || !info.Mode().IsRegular() || info.Size() != size {
			if repErr := renameAtomic(tmpPath, dPath); repErr != nil {
				return ArtifactRef{}, fmt.Errorf("diskcache: publish payload %q: %w", dPath, repErr)
			}
			cleanupTmp = false
		}
	} else {
		cleanupTmp = false
	}
	if c.customNow {
		_ = touchFileTime(dPath, now)
	}
	aPath := c.actionPath(actionID)
	if err := c.publishActionEntry(actionID, outputID, size, now); err != nil {
		return ArtifactRef{}, fmt.Errorf("diskcache: publish action entry %q: %w", aPath, err)
	}
	if c.customNow {
		_ = touchFileTime(aPath, now)
	}
	c.remoteMisses.Delete(actionID)
	if c.uploader != nil {
		c.enqueueRemotePut(actionID, outputID, size, dPath)
	}
	return ArtifactRef{Path: dPath, Digest: outputID, Size: size}, nil
}
