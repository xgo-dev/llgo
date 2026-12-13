// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/pprof/profile"
)

func TestLoadPGOProfile(t *testing.T) {
	dir := t.TempDir()
	filename := "default.pgo"
	path := filepath.Join(dir, filename)

	auto := &Config{PGOProfile: "auto"}
	if err := auto.loadPGOProfile(dir); err != nil || auto.PGO != nil {
		t.Fatalf("auto with missing profile: loaded=%t, err=%v", auto.PGO != nil, err)
	}
	explicit := &Config{PGOProfile: filename}
	if err := explicit.loadPGOProfile(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("explicit missing profile: %v", err)
	}

	if err := os.WriteFile(path, []byte("corrupt profile"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := auto.loadPGOProfile(dir); err == nil {
		t.Fatal("auto accepted an invalid default.pgo")
	}

	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := auto.loadPGOProfile(dir); err != nil || auto.PGO != nil {
		t.Fatalf("empty profile: loaded=%t, err=%v", auto.PGO != nil, err)
	}
	for _, mode := range []string{"", "off"} {
		conf := &Config{PGOProfile: mode}
		if err := conf.loadPGOProfile(dir); err != nil || conf.PGO != nil {
			t.Fatalf("mode %q: loaded=%t, err=%v", mode, conf.PGO != nil, err)
		}
	}
	fn := &profile.Function{ID: 1, Name: "main.main"}
	loc := &profile.Location{ID: 1, Line: []profile.Line{{Function: fn}}}
	source := &profile.Profile{
		SampleType: []*profile.ValueType{{Type: "cpu", Unit: "nanoseconds"}},
		Sample:     []*profile.Sample{{Location: []*profile.Location{loc}, Value: []int64{1}}},
		Function:   []*profile.Function{fn}, Location: []*profile.Location{loc},
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writeErr := source.Write(f)
	closeErr := f.Close()
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}

	for _, conf := range []*Config{auto, explicit, {PGOProfile: path, Verbose: true}} {
		if err := conf.loadPGOProfile(dir); err != nil || conf.PGO == nil {
			t.Fatalf("profile %q: loaded=%t, err=%v", conf.PGOProfile, conf.PGO != nil, err)
		}
		if conf.PGO.Digest() != auto.PGO.Digest() {
			t.Errorf("profile %q has a different digest from the auto-selected file", conf.PGOProfile)
		}
	}
	fingerprint := func(conf *Config) string {
		ctx := &context{buildConf: conf}
		manifest := newManifestBuilder()
		ctx.collectCommonInputs(manifest)
		return manifest.Fingerprint()
	}
	if fingerprint(auto) == fingerprint(&Config{}) || fingerprint(auto) != fingerprint(explicit) {
		t.Fatal("the cache key must depend on profile contents, independently of its path")
	}
	source.Sample[0].Value[0]++
	var data bytes.Buffer
	if err := source.Write(&data); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	changed := &Config{PGOProfile: path}
	if err := changed.loadPGOProfile(dir); err != nil || fingerprint(changed) == fingerprint(auto) {
		t.Fatalf("changing the profile contents must invalidate the cache key: %v", err)
	}

}
