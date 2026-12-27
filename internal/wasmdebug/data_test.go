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

package wasmdebug

import (
	"bytes"
	"testing"
)

func TestReplaceDataSlot(t *testing.T) {
	slot := PCLNIdentityPlaceholder()
	value := bytes.Repeat([]byte{0x42}, len(slot))
	for _, flags := range []byte{0, 1, 2} {
		payload := []byte{1, flags}
		if flags == 2 {
			payload = append(payload, 0)
		}
		if flags != 1 {
			payload = append(payload, 0x41, 0x00, 0x0b)
		}
		payload = appendULEB32(payload, uint32(len(slot)+2))
		payload = append(payload, 0x12)
		payload = append(payload, slot[:]...)
		payload = append(payload, 0x34)
		module := append([]byte(nil), wasmHeader...)
		module = append(module, 11)
		module = appendULEB32(module, uint32(len(payload)))
		module = append(module, payload...)
		before := bytes.Clone(module)
		got, err := ReplaceData(module, "identity", slot[:], value)
		if err != nil {
			t.Fatal(err)
		}
		want := bytes.Replace(before, slot[:], value, 1)
		if !bytes.Equal(got, want) || !bytes.Equal(module, before) {
			t.Fatal("changed bytes outside the reserved slot or modified input")
		}
		if _, err := ReplaceData(got, "identity", slot[:], value); err == nil {
			t.Fatal("rewrote a slot without its expected content")
		}
		duplicate := append([]byte(nil), module...)
		duplicate = append(duplicate, module[len(wasmHeader):]...)
		if _, err := ReplaceData(duplicate, "identity", slot[:], value); err == nil {
			t.Fatal("accepted ambiguous slots")
		}
		for n := 0; n < len(module); n++ {
			if _, err := ReplaceData(module[:n], "identity", slot[:], value); err == nil {
				t.Fatalf("accepted truncated module at %d", n)
			}
		}
	}
}

func TestReplaceDataRejectsMalformedSegments(t *testing.T) {
	slot := PCLNIdentityPlaceholder()
	for _, payload := range [][]byte{
		nil, {0x80}, {1}, {1, 3}, {1, 2, 0x80},
		{1, 0}, {1, 0, 0x23}, {1, 0, 0x41},
		{1, 0, 0x41, 0x80}, {1, 0, 0x41, 0, 0},
		{1, 0, 0x41, 0, 0x0b}, {1, 1, 0x80}, {1, 1, 0xff, 0},
		append([]byte{1, 0, 0x42}, bytes.Repeat([]byte{0x80}, 10)...),
	} {
		module := append([]byte(nil), wasmHeader...)
		module = append(module, 11)
		module = appendULEB32(module, uint32(len(payload)))
		module = append(module, payload...)
		if _, err := ReplaceData(module, "identity", slot[:], slot[:]); err == nil {
			t.Fatalf("accepted malformed data segment %x", payload)
		}
	}
	module := append([]byte(nil), wasmHeader...)
	for _, replacement := range [][]byte{nil, {1}} {
		if _, err := ReplaceData(module, "identity", slot[:], replacement); err == nil {
			t.Fatal("accepted an invalid replacement width")
		}
	}
	if _, err := ReplaceData(module, "identity", nil, nil); err == nil {
		t.Fatal("accepted an empty slot")
	}
	// The scanner must ignore identical bytes in custom sections.
	custom := append([]byte{0}, slot[:]...)
	module = append(module, 0)
	module = appendULEB32(module, uint32(len(custom)))
	module = append(module, custom...)
	if _, err := ReplaceData(module, "identity", slot[:], slot[:]); err == nil {
		t.Fatal("accepted a slot outside a data segment")
	}
}

func TestPCLNModuleIdentity(t *testing.T) {
	if _, err := PCLNModuleIdentity(nil); err == nil {
		t.Fatal("accepted invalid module")
	}
	module := append(bytes.Clone(wasmHeader), 5, 3, 1, 0, 1)
	identity, err := PCLNModuleIdentity(module)
	if err != nil {
		t.Fatal(err)
	}
	withCustom := append(bytes.Clone(module), 0, 5, 4, 'n', 'a', 'm', 'e')
	if got, err := PCLNModuleIdentity(withCustom); err != nil || got != identity {
		t.Fatalf("custom section changed identity: %x, %v", got, err)
	}
	if err := MatchPCLNIdentity(module, identity); err == nil {
		t.Fatal("accepted module without the matching identity slot")
	}
}
