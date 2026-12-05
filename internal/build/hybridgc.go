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

package build

import (
	"errors"
	"fmt"
	"slices"
)

const hybridGCTag = "hybridgc"

// isHybridGCSupportedTarget reports whether GOOS/GOARCH matches the runtime
// build constraints for the opt-in concurrent hybrid GC.
func isHybridGCSupportedTarget(goos, goarch string) bool {
	return (goos == "darwin" || goos == "linux") && (goarch == "amd64" || goarch == "arm64")
}

func collectHybridGCBuildTags(conf *Config, extraTags ...[]string) []string {
	var tags []string
	if conf != nil {
		flags := conf.LoaderBuildFlags
		if flags == nil {
			flags = conf.GoBuildFlags
		}
		tags = splitSourcePatchBuildTags(conf.Tags)
		if raw, ok := lastPackageTags(flags); ok {
			tags = splitSourcePatchBuildTags(raw)
		}
	}
	for _, extra := range extraTags {
		tags = append(tags, extra...)
	}
	return tags
}

// configureHybridGC validates -tags hybridgc against the resolved target and
// build tags, returning whether the compiler and runtime should enable HybridGC.
func configureHybridGC(conf *Config, extraTags ...[]string) (bool, error) {
	if conf == nil {
		return false, nil
	}
	return validateHybridGCTags(conf, collectHybridGCBuildTags(conf, extraTags...))
}

func validateHybridGCTags(conf *Config, tags []string) (bool, error) {
	if !slices.Contains(tags, hybridGCTag) {
		return false, nil
	}
	if slices.Contains(tags, "nogc") {
		return false, errors.New("build tag hybridgc cannot be combined with nogc")
	}
	if slices.Contains(tags, "baremetal") {
		return false, errors.New("build tag hybridgc cannot be combined with baremetal")
	}
	if !isHybridGCSupportedTarget(conf.Goos, conf.Goarch) {
		return false, fmt.Errorf("build tag hybridgc is only supported on darwin/linux amd64/arm64 (got %s/%s)", conf.Goos, conf.Goarch)
	}
	return true, nil
}
