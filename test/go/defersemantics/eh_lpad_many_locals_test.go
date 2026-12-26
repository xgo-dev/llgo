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

package defersemantics_test

import (
	"sync"
	"testing"
)

type ehLocalBox struct {
	mu sync.Mutex
	v  int
}

//go:noinline
func mkEHBox(x int) *ehLocalBox { return &ehLocalBox{v: x} }

//go:noinline
func mkEHBoxCoro(x int) *ehLocalBox {
	ch := make(chan int, 1)
	ch <- x
	return &ehLocalBox{v: <-ch}
}

//go:noinline
func ehTriggerPanic(fire bool) {
	if fire {
		panic("eh-lpad-sentinel")
	}
}

//go:noinline
func ehManyLocalsPlain(branch bool) (sum int, rec any) {
	b0 := mkEHBox(100)
	b1 := mkEHBox(101)
	b2 := mkEHBox(102)
	b3 := mkEHBox(103)
	b4 := mkEHBox(104)
	b5 := mkEHBox(105)
	b6 := mkEHBox(106)
	b7 := mkEHBox(107)
	b8 := mkEHBox(108)
	b9 := mkEHBox(109)
	b10 := mkEHBox(110)
	b11 := mkEHBox(111)
	b12 := mkEHBox(112)
	b13 := mkEHBox(113)
	b14 := mkEHBox(114)
	b15 := mkEHBox(115)
	defer func() {
		rec = recover()
		b9.mu.Lock()
		b9.mu.Unlock()
		b10.mu.Lock()
		b10.mu.Unlock()
		sum = b0.v + b1.v + b2.v + b3.v + b4.v + b5.v + b6.v + b7.v +
			b8.v + b9.v + b10.v + b11.v + b12.v + b13.v + b14.v + b15.v
	}()
	if branch {
		ehTriggerPanic(false)
		b0, b1, b2, b3 = mkEHBox(200), mkEHBox(201), mkEHBox(202), mkEHBox(203)
		b4, b5, b6, b7 = mkEHBox(204), mkEHBox(205), mkEHBox(206), mkEHBox(207)
		b8, b9, b10, b11 = mkEHBox(208), mkEHBox(209), mkEHBox(210), mkEHBox(211)
		b12, b13, b14, b15 = mkEHBox(212), mkEHBox(213), mkEHBox(214), mkEHBox(215)
		ehTriggerPanic(true)
	}
	ehTriggerPanic(true)
	return 0, nil
}

//go:noinline
func ehManyLocalsCoro(branch bool) (sum int, rec any) {
	b0 := mkEHBoxCoro(100)
	b1 := mkEHBoxCoro(101)
	b2 := mkEHBoxCoro(102)
	b3 := mkEHBoxCoro(103)
	b4 := mkEHBoxCoro(104)
	b5 := mkEHBoxCoro(105)
	b6 := mkEHBoxCoro(106)
	b7 := mkEHBoxCoro(107)
	b8 := mkEHBoxCoro(108)
	b9 := mkEHBoxCoro(109)
	b10 := mkEHBoxCoro(110)
	b11 := mkEHBoxCoro(111)
	b12 := mkEHBoxCoro(112)
	b13 := mkEHBoxCoro(113)
	b14 := mkEHBoxCoro(114)
	b15 := mkEHBoxCoro(115)
	defer func() {
		rec = recover()
		b9.mu.Lock()
		b9.mu.Unlock()
		b10.mu.Lock()
		b10.mu.Unlock()
		sum = b0.v + b1.v + b2.v + b3.v + b4.v + b5.v + b6.v + b7.v +
			b8.v + b9.v + b10.v + b11.v + b12.v + b13.v + b14.v + b15.v
	}()
	if branch {
		ehTriggerPanic(false)
		b0, b1, b2, b3 = mkEHBoxCoro(200), mkEHBoxCoro(201), mkEHBoxCoro(202), mkEHBoxCoro(203)
		b4, b5, b6, b7 = mkEHBoxCoro(204), mkEHBoxCoro(205), mkEHBoxCoro(206), mkEHBoxCoro(207)
		b8, b9, b10, b11 = mkEHBoxCoro(208), mkEHBoxCoro(209), mkEHBoxCoro(210), mkEHBoxCoro(211)
		b12, b13, b14, b15 = mkEHBoxCoro(212), mkEHBoxCoro(213), mkEHBoxCoro(214), mkEHBoxCoro(215)
		ehTriggerPanic(true)
	}
	ehTriggerPanic(true)
	return 0, nil
}

func TestDeferRecoverManyLiveLocals(t *testing.T) {
	if s, r := ehManyLocalsPlain(false); s != 1720 || r != "eh-lpad-sentinel" {
		t.Fatalf("plain(false) = (%d, %v), want (1720, eh-lpad-sentinel)", s, r)
	}
	if s, r := ehManyLocalsPlain(true); s != 3320 || r != "eh-lpad-sentinel" {
		t.Fatalf("plain(true) = (%d, %v), want (3320, eh-lpad-sentinel)", s, r)
	}
	if s, r := ehManyLocalsCoro(false); s != 1720 || r != "eh-lpad-sentinel" {
		t.Fatalf("coro(false) = (%d, %v), want (1720, eh-lpad-sentinel)", s, r)
	}
	if s, r := ehManyLocalsCoro(true); s != 3320 || r != "eh-lpad-sentinel" {
		t.Fatalf("coro(true) = (%d, %v), want (3320, eh-lpad-sentinel)", s, r)
	}
}
