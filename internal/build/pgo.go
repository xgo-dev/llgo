// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"errors"
	"fmt"
	"os"

	"github.com/xgo-dev/llgo/internal/pgo"
)

func (c *Config) loadPGOProfile(dir string) error {
	if c.PGO != nil || c.PGOProfile == "" || c.PGOProfile == "off" {
		return nil
	}
	name := c.PGOProfile
	auto := name == "auto"
	if auto {
		name = "default.pgo"
	}
	path := resolvePath(dir, name)
	profile, err := pgo.Load(path)
	if auto && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if profile.Total() == 0 {
		return nil
	}
	c.PGO = profile
	if c.Verbose {
		fmt.Fprintf(os.Stderr, "llgo: loaded PGO profile %s\n", path)
	}
	return nil
}
