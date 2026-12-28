//go:build llgo

package gotest

import "testing"

// TestSpecRangeTrailingBlankDoesNotEvalArrayExpr verifies the Go specification
// rule that a trailing blank second iteration variable (`for i, _ := range x`)
// is equivalent to a single-variable range clause and therefore does not
// evaluate x when len(x) is constant.
func TestSpecRangeTrailingBlankDoesNotEvalArrayExpr(t *testing.T) {
	var nilArr *[2]int
	sum := 0
	for i, _ := range *nilArr {
		sum += i
	}
	if sum != 1 {
		t.Fatalf("for i, _ := range *nilArr sum = %d, want 1", sum)
	}

	var nilNested *[2][3]int
	sum = 0
	for i, _ := range nilNested[len("x")] {
		sum += i
	}
	if sum != 3 {
		t.Fatalf("for i, _ := range nilNested[len(\"x\")] sum = %d, want 3", sum)
	}

	var nilArrPtr *[2]*[3]int
	sum = 0
	for i, _ := range nilArrPtr[0] {
		sum += i
	}
	if sum != 3 {
		t.Fatalf("for i, _ := range nilArrPtr[0] sum = %d, want 3", sum)
	}
}
