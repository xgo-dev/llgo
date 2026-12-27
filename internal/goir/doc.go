// Package goir defines LLGo's Go-semantic SSA intermediate representation,
// AST/go/types frontend builder, IR verifier, and intra-package analyses.
//
// Internal architecture:
//   - Core IR model (op.go, type.go, type_composite.go, typemap.go, value.go,
//     block.go, func.go, func_builder.go, func_ops.go, pkg.go, debug_loc.go,
//     coro_meta.go, print.go): flat-arena Go-semantic SSA types, blocks,
//     values, and immutable value handles with frozen copy-on-derive Packages.
//   - Verifier (check.go): structural, CFG edge cross-link, SSA dominance,
//     call-signature, and single-live-memory-token linearity checks.
//   - Frontend builder (build*.go): lowers type-checked Go ASTs into canonical
//     SSA GoIR with generics instantiation, defer/rangefunc/async lowering,
//     static initializers, and embedded files.
//   - Intra-package analyses & serialization (build_summary.go, build_escape.go,
//     preempt_bounds.go, preempt_loop.go, helpers.go, summary*.go, export_*.go):
//     computes per-package IPA summaries, local escape masks, loop preemption
//     facts, semantic body hashes, and cross-package exported IR snapshots.
//   - Leaf summary schema & codec (internal/goir/summary): pure-data metadata
//     types, canonical SHA-256 Digest, binary codec, and reflect symbol
//     classifiers with zero SSA or go/types dependencies (re-exported here via
//     type aliases and wrappers for callers).
package goir
