// Package cwrap hosts the host-side coverage harness for the C glue files
// under pkg/esp. The C sources in src/ include a target file directly so the
// tests can drive its static functions, and cov_test.go compiles each one
// with clang source-based coverage, runs it, and asserts line coverage.
package cwrap
