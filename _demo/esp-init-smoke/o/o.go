// Package o records the execution order of package init bodies. Each
// participating package's init appends its marker, and the smoke main
// asserts the recorded sequence against the Go-spec order (imports
// before importers, main last).
package o

var log []string

// Record appends one init marker.
func Record(marker string) { log = append(log, marker) }

// Log returns the markers recorded so far, in call order.
func Log() []string { return log }
