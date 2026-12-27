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

package session

import (
	"fmt"
	"strings"
	"unicode"
)

// parseShellCommand splits a shell-style command line into argv tokens,
// supporting single- and double-quoted arguments with spaces and escapes.
func parseShellCommand(cmd string) ([]string, error) {
	args := make([]string, 0)
	var current strings.Builder
	var inQuotes bool
	var quoteChar rune
	var hasContent bool

	runes := []rune(cmd)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case !inQuotes && (r == '"' || r == '\''):
			inQuotes = true
			quoteChar = r
			hasContent = true
		case inQuotes && r == quoteChar:
			inQuotes = false
			quoteChar = 0
		case !inQuotes && unicode.IsSpace(r):
			if hasContent {
				args = append(args, current.String())
				current.Reset()
				hasContent = false
			}
		case inQuotes && r == '\\' && i+1 < len(runes):
			if quoteChar == '"' {
				next := runes[i+1]
				if next == quoteChar || next == '\\' {
					current.WriteRune(next)
					i++
				} else {
					current.WriteRune(r)
				}
			} else {
				current.WriteRune(r)
			}
		default:
			current.WriteRune(r)
			hasContent = true
		}
	}

	if inQuotes {
		return nil, fmt.Errorf("unterminated quote in command: %s", cmd)
	}
	if hasContent {
		args = append(args, current.String())
	}
	return args, nil
}
