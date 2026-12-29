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

package gotest

import (
	"runtime"
	"strings"
	"testing"
)

type outlinerCallSite struct {
	file string
	line int
}

var (
	outlinerLineSink  int
	outlinerCallSites []outlinerCallSite
)

//go:noinline
func outlinerRecordCallerLine(a, b, c int) {
	outlinerLineSink += a + b + c
	_, file, line, ok := runtime.Caller(1)
	if !ok {
		outlinerCallSites = append(outlinerCallSites, outlinerCallSite{})
		return
	}
	outlinerCallSites = append(outlinerCallSites, outlinerCallSite{file: file, line: line})
}

func checkOutlinerRecorded(t *testing.T, name, wantFile string, wantLines []int) {
	t.Helper()
	if len(outlinerCallSites) != len(wantLines) {
		t.Fatalf("%s: recorded %d call sites, want %d", name, len(outlinerCallSites), len(wantLines))
	}
	for i, got := range outlinerCallSites {
		if !strings.HasSuffix(got.file, wantFile) || got.line != wantLines[i] {
			t.Fatalf("%s: call %d = %s:%d, want %s:%d (all=%+v)", name, i+1, got.file, got.line, wantFile, wantLines[i], outlinerCallSites)
		}
	}
}

func TestCallerOutlinerRepeatedCallLines(t *testing.T) {
	t.Run("direct", func(t *testing.T) {
		outlinerCallSites = nil
		outlinerRepeatedDirect()
		checkOutlinerRecorded(t, "outlinerRepeatedDirect", "outliner_direct.go", []int{101, 102, 103, 104, 105, 106, 107})
	})
	t.Run("indirect", func(t *testing.T) {
		outlinerCallSites = nil
		outlinerRepeatedIndirect(outlinerRecordCallerLine)
		checkOutlinerRecorded(t, "outlinerRepeatedIndirect", "outliner_indirect.go", []int{204, 205, 206, 207, 208, 209, 210})
	})
}

//go:noinline
//line outliner_direct.go:100
func outlinerRepeatedDirect() {
	outlinerRecordCallerLine(10, 20, 30)
	outlinerRecordCallerLine(100, 200, 300)
	outlinerRecordCallerLine(101, 201, 301)
	outlinerRecordCallerLine(20, 30, 40)
	outlinerRecordCallerLine(100, 200, 300)
	outlinerRecordCallerLine(101, 201, 301)
	outlinerRecordCallerLine(30, 40, 50)
}

//go:noinline
//line outliner_indirect.go:200
func outlinerRepeatedIndirect(fn func(int, int, int)) {
	if fn == nil {
		return
	}
	fn(10, 20, 30)
	fn(100, 200, 300)
	fn(101, 201, 301)
	fn(20, 30, 40)
	fn(100, 200, 300)
	fn(101, 201, 301)
	fn(30, 40, 50)
}
