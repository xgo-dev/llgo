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

package debugabi

import (
	_ "embed"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

type fixtureManifest struct {
	SchemaVersion uint8    `json:"schema_version"`
	Source        string   `json:"source"`
	Categories    []string `json:"categories"`
	Breakpoints   []struct {
		Name   string                     `json:"name"`
		Marker string                     `json:"marker"`
		Values map[string]json.RawMessage `json:"values"`
	} `json:"breakpoints"`
}

//go:embed testdata/fixture/manifest_v1.json
var fixtureManifestV1 []byte

func TestSharedFixtureManifest(t *testing.T) {
	var manifest fixtureManifest
	if err := json.Unmarshal(fixtureManifestV1, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.SchemaVersion != SchemaVersion || manifest.Source != "main.go" {
		t.Fatalf("fixture manifest identity = v%d %q", manifest.SchemaVersion, manifest.Source)
	}
	wantCategories := []string{
		"primitives", "aliases", "named_types", "recursive_types", "aggregates",
		"strings", "slices", "maps", "channels", "interfaces",
		"functions", "closures", "bound_methods", "goroutines",
	}
	if strings.Join(manifest.Categories, ",") != strings.Join(wantCategories, ",") {
		t.Fatalf("fixture categories = %v", manifest.Categories)
	}
	source, err := os.ReadFile("testdata/fixture/" + manifest.Source)
	if err != nil {
		t.Fatal(err)
	}
	for _, breakpoint := range manifest.Breakpoints {
		if breakpoint.Name == "" || len(breakpoint.Values) == 0 {
			t.Fatalf("incomplete fixture breakpoint: %+v", breakpoint)
		}
		if count := strings.Count(string(source), breakpoint.Marker); count != 1 {
			t.Errorf("fixture marker %q occurs %d times", breakpoint.Marker, count)
		}
	}
}
