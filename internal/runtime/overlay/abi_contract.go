package overlay

// ABISymbol describes one callable runtime.* symbol emitted by Stage 5
// (internal/coro) or Stage 6 (internal/lower).
type ABISymbol struct {
	Name     string // Unqualified symbol name inside package runtime (e.g. "gcAlloc")
	Category string // Subsystem category
}

// CompilerABISymbols returns the complete canonical list of runtime.* callable
// symbols emitted by LLGo NewGen Stage 5 (internal/coro) and Stage 6
// (internal/lower). Every resolved runtime overlay (native and freestanding)
// must provide all symbols in this list.
func CompilerABISymbols() []ABISymbol {
	return []ABISymbol{
		// TLS, Coroutine Frame & Scheduler
		{Name: "tlsPtr", Category: "coro_tls"},
		{Name: "coroAllocFrame", Category: "coro_tls"},
		{Name: "coroFreeFrame", Category: "coro_tls"},
		{Name: "coroSuspend", Category: "coro_tls"},
		{Name: "newproc", Category: "coro_tls"},
		{Name: "preemptCheck", Category: "coro_tls"},
		{Name: "exitsyscall", Category: "coro_tls"},
		{Name: "Goexit", Category: "coro_tls"},

		// Precise GC & Shadow Stack
		{Name: "gcAlloc", Category: "gc"},
		{Name: "gcAllocNoScan", Category: "gc"},
		{Name: "gcPush", Category: "gc"},
		{Name: "gcPush1", Category: "gc"},
		{Name: "gcPush2", Category: "gc"},
		{Name: "gcPush3", Category: "gc"},
		{Name: "gcPush4", Category: "gc"},
		{Name: "gcPushN", Category: "gc"},
		{Name: "gcPop", Category: "gc"},
		{Name: "gcWriteBarrier", Category: "gc"},
		{Name: "gcWriteBarrierRange", Category: "gc"},
		{Name: "keepAlive", Category: "gc"},

		// Exception Handling, Panic/Recover & Runtime Checks
		{Name: "gopanic", Category: "eh_checks"},
		{Name: "gorecover", Category: "eh_checks"},
		{Name: "ehPayloadData", Category: "eh_checks"},
		{Name: "panicAssert", Category: "eh_checks"},
		{Name: "checkBounds", Category: "eh_checks"},
		{Name: "checkNil", Category: "eh_checks"},
		{Name: "checkSliceBounds", Category: "eh_checks"},
		{Name: "panicdivide", Category: "eh_checks"},

		// Interfaces, Equality, Hashing & Closures
		{Name: "convT", Category: "iface_closure"},
		{Name: "assertI2ITab", Category: "iface_closure"},
		{Name: "assertI2TCheck", Category: "iface_closure"},
		{Name: "itabType", Category: "iface_closure"},
		{Name: "memequal", Category: "iface_closure"},
		{Name: "strequal", Category: "iface_closure"},
		{Name: "interequal", Category: "iface_closure"},
		{Name: "nilinterequal", Category: "iface_closure"},
		{Name: "interequalVal", Category: "iface_closure"},
		{Name: "nilinterequalVal", Category: "iface_closure"},
		{Name: "f32hash", Category: "iface_closure"},
		{Name: "f64hash", Category: "iface_closure"},
		{Name: "c64hash", Category: "iface_closure"},
		{Name: "c128hash", Category: "iface_closure"},
		{Name: "interhash", Category: "iface_closure"},
		{Name: "nilinterhash", Category: "iface_closure"},
		{Name: "makeClosure", Category: "iface_closure"},
		{Name: "getClosureCtx", Category: "iface_closure"},
		{Name: "setClosureCtx", Category: "iface_closure"},

		// Slices & Strings
		{Name: "makeslice", Category: "slice_str"},
		{Name: "growslice", Category: "slice_str"},
		{Name: "slicecopy", Category: "slice_str"},
		{Name: "concatstrings", Category: "slice_str"},
		{Name: "cmpstring", Category: "slice_str"},
		{Name: "stringtoslicebyte", Category: "slice_str"},
		{Name: "slicebytetostring", Category: "slice_str"},
		{Name: "stringtoslicerune", Category: "slice_str"},
		{Name: "slicerunetostring", Category: "slice_str"},
		{Name: "intstring", Category: "slice_str"},
		{Name: "strequalVal", Category: "slice_str"},
		{Name: "decoderuneAt", Category: "slice_str"},
		{Name: "writeStdout", Category: "slice_str"},

		// SwissMap Bridge (delegating to unmodified GOROOT internal/runtime/maps)
		{Name: "makemap", Category: "map"},
		{Name: "mapaccess", Category: "map"},
		{Name: "mapassign", Category: "map"},
		{Name: "mapdelete", Category: "map"},
		{Name: "mapclear", Category: "map"},
		{Name: "maplen", Category: "map"},
		{Name: "mapiterinit", Category: "map"},
		{Name: "mapiternext", Category: "map"},

		// Channels & Select
		{Name: "makechan", Category: "chan_select"},
		{Name: "chansend", Category: "chan_select"},
		{Name: "chanrecv", Category: "chan_select"},
		{Name: "closechan", Category: "chan_select"},
		{Name: "chanlen", Category: "chan_select"},
		{Name: "chancap", Category: "chan_select"},
		{Name: "selectgo", Category: "chan_select"},

		// Print Builtins
		{Name: "printbool", Category: "print"},
		{Name: "printeface", Category: "print"},
		{Name: "printfloat", Category: "print"},
		{Name: "printint", Category: "print"},
		{Name: "printnl", Category: "print"},
		{Name: "printpointer", Category: "print"},
		{Name: "printslice", Category: "print"},
		{Name: "printsp", Category: "print"},
		{Name: "printstring", Category: "print"},
		{Name: "printuint", Category: "print"},
	}
}

// CoreStdlibPushes returns the baseline set of cross-package //go:linkname
// hooks that the native Go 1.24+ runtime overlay pushes into unmodified GOROOT
// stdlib packages so fmt, os, sync, time, reflect, encoding/json, net/http,
// testing, maps, weak, unique, and crypto/fips140 compile without GOROOT patches.
func CoreStdlibPushes() []string {
	return []string{
		// internal/runtime/maps (Go 1.24+ SwissMap)
		"internal/runtime/maps.errNilAssign",
		"internal/runtime/maps.fatal",
		"internal/runtime/maps.rand",
		"internal/runtime/maps.newobject",
		"internal/runtime/maps.newarray",
		"internal/runtime/maps.typedmemmove",
		"internal/runtime/maps.typedmemclr",
		"internal/runtime/maps.typeString",
		"maps.clone",

		// sync & internal/sync
		"internal/sync.fatal",
		"internal/sync.throw",
		"internal/sync.runtime_SemacquireMutex",
		"internal/sync.runtime_Semrelease",
		"internal/sync.runtime_canSpin",
		"internal/sync.runtime_doSpin",
		"internal/sync.runtime_nanotime",
		"sync.fatal",
		"sync.throw",
		"sync.runtime_Semacquire",
		"sync.runtime_SemacquireMutex",
		"sync.runtime_SemacquireWaitGroup",
		"sync.runtime_SemacquireRWMutex",
		"sync.runtime_SemacquireRWMutexR",
		"sync.runtime_Semrelease",
		"sync.runtime_canSpin",
		"sync.runtime_doSpin",
		"sync.runtime_nanotime",
		"sync.runtime_notifyListAdd",
		"sync.runtime_notifyListWait",
		"sync.runtime_notifyListNotifyAll",
		"sync.runtime_notifyListNotifyOne",
		"sync.runtime_notifyListCheck",
		"sync.runtime_procPin",
		"sync.runtime_procUnpin",
		"sync.runtime_registerPoolCleanup",

		// time & internal/poll
		"time.runtimeNow",
		"time.runtimeNano",
		"time.runtimeIsBubbled",
		"time.newTimer",
		"time.stopTimer",
		"time.resetTimer",
		"time.Sleep",
		"internal/poll.runtime_Semacquire",
		"internal/poll.runtime_Semrelease",
		"internal/poll.runtime_pollServerInit",
		"internal/poll.runtime_pollOpen",
		"internal/poll.runtime_pollClose",
		"internal/poll.runtime_pollReset",
		"internal/poll.runtime_pollWait",
		"internal/poll.runtime_pollWaitCanceled",
		"internal/poll.runtime_pollSetDeadline",
		"internal/poll.runtime_pollUnblock",
		"internal/poll.runtime_isPollServerDescriptor",

		// os, syscall, internal/godebug
		"os.runtime_args",
		"os.runtime_beforeExit",
		"os.sigpipe",
		"syscall.runtime_envs",
		"syscall.Exit",
		"syscall.Getpagesize",
		"internal/godebug.setUpdate",
		"internal/godebug.setNewIncNonDefault",
		"internal/godebug.registerMetric",

		// internal/reflectlite & reflect
		"internal/reflectlite.resolveNameOff",
		"internal/reflectlite.resolveTypeOff",
		"internal/reflectlite.chanlen",
		"internal/reflectlite.maplen",
		"internal/reflectlite.unsafe_New",
		"internal/reflectlite.typedmemmove",
		"internal/reflectlite.ifaceE2I",
		"reflect.resolveNameOff",
		"reflect.resolveTypeOff",
		"reflect.resolveTextOff",
		"reflect.addReflectOff",
		"reflect.typelinks",
		"reflect.compiledTypelinks",
		"reflect.unsafe_New",
		"reflect.unsafe_NewArray",
		"reflect.typedmemmove",
		"reflect.typedmemclr",
		"reflect.typedmemclrpartial",
		"reflect.typedarrayclear",
		"reflect.typedslicecopy",
		"reflect.growslice",
		"reflect.ifaceE2I",
		"reflect.makechan",
		"reflect.chancap",
		"reflect.chanlen",
		"reflect.chanclose",
		"reflect.chanrecv",
		"reflect.chansend0",
		"reflect.rselect",
		"reflect.makemap",
		"reflect.maplen",
		"reflect.mapaccess",
		"reflect.mapaccess_faststr",
		"reflect.mapassign0",
		"reflect.mapassign_faststr0",
		"reflect.mapdelete",
		"reflect.mapdelete_faststr",
		"reflect.mapclear",
		"reflect.mapiterinit",
		"reflect.mapiternext",
		"reflect.mapiterkey",
		"reflect.mapiterelem",

		// crypto/fips140, weak, unique, internal/synctest, internal/bytealg
		"crypto/fips140.isBypassed",
		"crypto/fips140.setBypass",
		"crypto/fips140.unsetBypass",
		"crypto/internal/fips140.fatal",
		"crypto/internal/fips140.getIndicator",
		"crypto/internal/fips140.setIndicator",
		"crypto/internal/fips140deps/time.monoTime",
		"crypto/internal/sysrand.fatal",
		"crypto/rand.fatal",
		"crypto/subtle.setDITEnabled",
		"crypto/subtle.setDITDisabled",
		"weak.runtime_registerWeakPointer",
		"weak.runtime_makeStrongFromWeak",
		"unique.runtime_blockUntilEmptyCleanupQueue",
		"internal/synctest.acquire",
		"internal/synctest.release",
		"internal/synctest.inBubble",
		"internal/bytealg.MakeNoZero",
	}
}
