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

package rohelper

type Box struct {
	P *int
	S *string
}

//go:noinline
func MutateBox(b *Box, n int, s string) {
	*b.P = n
	if b.S != nil {
		*b.S = s
	}
}

//go:noinline
func ReadBox(b *Box) int {
	return *b.P
}

//go:noinline
func SetInt(dst *int, n int) {
	*dst = n
}

//go:noinline
func ReadInt(src *int) int {
	return *src
}

//go:noinline
func ReturnField(b *Box) *int {
	return b.P
}

//go:noinline
func IdentityPtr(x *int) *int {
	return x
}
