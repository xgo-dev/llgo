// Package dyncall exposes LLGo's runtime RTTI offset and dynamic interface
// method registration primitives for reflection-based interpreters and dynamic
// type builders (such as ixgo and reflectx) without requiring //go:linkname.
//
// # RTTI Offset Contract
//
// AddReflectOff registers an arbitrary pointer (for example a synthesized
// abi.Type, abi.Name, or compiled method entry) in the runtime dynamic offset
// table and returns a non-zero tagged int32 offset suitable for abi.NameOff,
// abi.TypeOff, and abi.TextOff fields. ResolveReflectOff resolves both static
// module-relative offsets and dynamically registered offsets against base.
//
// AddDynamicMethodOff registers a non-nil Go function closure (such as one
// produced by reflect.MakeFunc) and returns a dedicated tagged abi.TextOff.
// When buildItab encounters any method carrying that tag, the runtime
// constructs a dynamic itab carrying per-method closure contexts so compiled
// interface calls and reflect.Value.Method.Call propagate tls.closureCtx
// transparently to the closure entry point.
//
// # Unbounded Growth and GC Rooting
//
// Both the general offset table and the dynamic method closure table grow
// dynamically with no fixed entry ceiling. Every pointer and closure stored
// via AddReflectOff or AddDynamicMethodOff is traced by the LLGo garbage
// collector across runtime.GC cycles.
//
// # Portability and Zero-Overhead Opt-In
//
// Under the LLGo toolchain (build tag llgo), Supported is true across 64-bit
// native, 32-bit native, and WebAssembly (wasip1/wasm and js/wasm) targets.
// Under the standard Go toolchain (!llgo), Supported is false and each entry
// point panics with ErrUnsupported so packages importing dyncall build and
// pass go list / go test cleanly.
//
// Whole-program IPA tracks reachability of AddDynamicMethodOff via the
// UsesDynamicIfaceMethod gate. Programs that never call AddDynamicMethodOff
// (including programs that only inspect Supported or call AddReflectOff)
// incur zero extra instructions on interface calls and preserve unchanged
// shared standard-library build hashes.
package dyncall
