//go:build !llgo

/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package wasmdecoder

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestWriteAndEmbeddedAssets(t *testing.T) {
	if len(PluginJS()) == 0 || len(GoroutinesJS()) == 0 {
		t.Fatal("embedded decoder scripts must not be empty")
	}
	pCopy := PluginJS()
	pCopy[0] ^= 0xff
	if bytes.Equal(pCopy, PluginJS()) {
		t.Fatal("PluginJS returned aliased memory")
	}
	gCopy := GoroutinesJS()
	gCopy[0] ^= 0xff
	if bytes.Equal(gCopy, GoroutinesJS()) {
		t.Fatal("GoroutinesJS returned aliased memory")
	}

	dir := t.TempDir()
	if err := Write(dir, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]byte{
		"plugin.js":     PluginJS(),
		"goroutines.js": GoroutinesJS(),
	} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s contents differ from embedded asset", name)
		}
	}
}

func TestRuntimeDecoderJavaScript(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is unavailable")
	}
	command := exec.Command(node, "--test", "plugin_test.js", "goroutines_test.js")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("runtime decoder tests: %v\n%s", err, output)
	}
}
