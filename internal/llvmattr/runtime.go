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

package llvmattr

import (
	"strings"

	"github.com/xgo-dev/llvm"
)

// runtimeFunctionModel is the single source of audited runtime contracts.
// Indices describe the logical LLVM signature before C ABI lowering: result
// is index 0, parameters start at 1. Never put pointer properties of a string
// or slice's data field on the aggregate itself (or on its later byval/sret
// storage). internal/cabi transports attributes when it rewrites this signature.
// Argument-dependent guarantees belong on individual calls, not in this table.
type runtimeFunctionModel struct {
	function []runtimeAttribute
	result   []runtimeAttribute
	params   map[int][]runtimeAttribute
	// Compiler-maintained root chains add writes and publish argument pointers.
	// These contracts are only used when that instrumentation is disabled.
	uninstrumented bool
}

type runtimeAttribute struct {
	name  string
	value uint64
}

var runtimeFunctionModels = func() map[string]runtimeFunctionModel {
	attr := func(names ...string) []runtimeAttribute {
		a := make([]runtimeAttribute, len(names))
		for i, name := range names {
			a[i].name = name
		}
		return a
	}
	models := make(map[string]runtimeFunctionModel)
	add := func(names []string, model runtimeFunctionModel) {
		for _, name := range names {
			models[name] = model
		}
	}
	add([]string{"New", "newobject", "newarray", "makemap"}, runtimeFunctionModel{result: attr("nonnull", "noundef")})
	// These helpers always allocate a nonzero object, even for empty strings,
	// maps, and unbuffered channels. makemap itself may reuse a supplied header
	// and must not inherit the stronger contract of MakeMap's nil-header call.
	add([]string{"CStrDup", "NewStringIter", "NewMapIter", "MakeSmallMap", "MakeMap", "makemap_small", "NewChan", "NewChan64", "NewChanAligned", "NewChan64Aligned"},
		runtimeFunctionModel{result: attr("noalias", "nonnull", "noundef")})
	// A nil input must still enter the recoverable panic path. Only the returned
	// pointer is nonnull; putting nonnull on the parameter would erase the check.
	models["AssertNilDerefPtr"] = runtimeFunctionModel{
		result: attr("nonnull", "noundef"), params: map[int][]runtimeAttribute{1: attr("returned")},
	}
	// Conditional checks such as PanicWrapNilPointerText can return normally.
	add([]string{"Panic", "Goexit", "PanicErrorString", "PanicIndex", "PanicIndexU",
		"PanicExtendIndex", "PanicExtendIndexU", "PanicSliceConvert", "PanicTypeAssert",
		"PanicTypeAssertionError", "PanicSIMDImmediate", "PanicSIMDUnimplemented", "PanicSIMDX86Feature",
		"PanicSignal", "PanicSignalAddr", "panicBounds", "panicMakeChanSize", "panicSendOnClosedChan",
		"throw", "fatal", "exitPanic", "chanBlockForever", "panicStringConcatLength",
		"panicmakeslicelen", "panicmakeslicecap", "panicgrowslicelen"},
		runtimeFunctionModel{function: attr("noreturn")})
	// These operations neither allocate nor invoke user code. In contrast,
	// ChanLen locks a mutex, interface equality can panic/call user code, and
	// floating-point hashing calls the random-number generator for NaNs.
	// memory(read) covers all locations, including hashkey and nested string data.
	read := runtimeFunctionModel{
		function:       append(attr("nofree", "nosync", "nounwind", "willreturn"), runtimeAttribute{"memory", MemoryRead}),
		uninstrumented: true,
	}
	add([]string{"StringEqual", "StringLess", "Complex128Div", "SIMDHasAVX"}, read)
	readOne := read
	readOne.params = map[int][]runtimeAttribute{1: attr("readonly")}
	add([]string{"ChanCap", "MapLen", "memhash", "Memhash", "memhash32", "Memhash32", "memhash64", "Memhash64",
		"memhash8", "memhash16", "memhash128", "strhash"}, readOne)
	readTwo := read
	readTwo.params = map[int][]runtimeAttribute{1: attr("readonly"), 2: attr("readonly")}
	add([]string{"memequal", "memequalptr", "memequal8", "memequal16", "memequal32", "memequal64", "memequal128",
		"f32equal", "f64equal", "c64equal", "c128equal", "strequal"}, readTwo)
	add([]string{"memequal0", "memhash0"}, runtimeFunctionModel{
		function:       append(attr("nofree", "nosync", "nounwind", "willreturn"), runtimeAttribute{"memory", MemoryNone}),
		uninstrumented: true,
	})
	// The destination escapes through the return value, so no captures(none).
	// Its pointee is written, while the String parameter is an aggregate value.
	models["CStrCopy"] = runtimeFunctionModel{params: map[int][]runtimeAttribute{1: attr("returned", "writeonly")}, uninstrumented: true}
	// The bytealg shim passes a type descriptor; the callee reads its size.
	models["equalityTypeSize"] = runtimeFunctionModel{params: map[int][]runtimeAttribute{1: attr("readonly")}, uninstrumented: true}
	models["MemclrNoHeapPointers"] = runtimeFunctionModel{params: map[int][]runtimeAttribute{1: attr("writeonly")}, uninstrumented: true}
	models["StringFrom"] = runtimeFunctionModel{params: map[int][]runtimeAttribute{1: attr("readonly")}, uninstrumented: true}
	return models
}()

// ApplyRuntimeFunction attaches unconditional contracts to a logical runtime entry.
// Entries with compiler-owned environment parameters must not use this mapping.
func ApplyRuntimeFunction(ctx llvm.Context, fn llvm.Value, gcRoots bool) {
	name, ok := strings.CutPrefix(fn.Name(), runtimePrefix)
	if !ok {
		return
	}
	ApplyAllocatorFunction(ctx, fn)
	model, ok := runtimeFunctionModels[name]
	if !ok || model.uninstrumented && gcRoots {
		return
	}
	apply := func(index int, attrs []runtimeAttribute) {
		for _, attr := range attrs {
			fn.AddAttributeAtIndex(index, ctx.CreateEnumAttribute(llvm.AttributeKindID(attr.name), attr.value))
		}
	}
	apply(-1, model.function)
	apply(0, model.result)
	for i, attrs := range model.params {
		apply(i, attrs)
	}
}
