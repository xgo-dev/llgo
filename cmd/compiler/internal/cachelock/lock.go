// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

// Package cachelock coordinates immutable cache producers across processes.
package cachelock

import (
	"fmt"
	"os"
	"path/filepath"
)

// Acquire waits for exclusive ownership of the file at lockPath.
func Acquire(lockPath string) (*os.File, error) {
	return acquireLockWith(lockPath, lockFileHandle)
}

func acquireLockWith(lockPath string, lock func(*os.File) error) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0755); err != nil {
		return nil, fmt.Errorf("failed to create lock directory: %w", err)
	}

	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return nil, fmt.Errorf("failed to create lock file: %w", err)
	}
	if err := lock(lockFile); err != nil {
		_ = lockFile.Close()
		return nil, fmt.Errorf("failed to acquire lock: %w", err)
	}
	return lockFile, nil
}

// Release unlocks and closes the lock file. The file must remain in place:
// removing it could let a new caller lock a different file while another caller
// still holds the original one.
func Release(lockFile *os.File) error {
	if lockFile == nil {
		return nil
	}
	unlockErr := unlockFileHandle(lockFile)
	closeErr := lockFile.Close()
	return lockReleaseError(unlockErr, closeErr)
}

func lockReleaseError(unlockErr, closeErr error) error {
	if unlockErr != nil {
		return fmt.Errorf("failed to release lock: %w", unlockErr)
	}
	if closeErr != nil {
		return fmt.Errorf("failed to close lock file: %w", closeErr)
	}
	return nil
}
