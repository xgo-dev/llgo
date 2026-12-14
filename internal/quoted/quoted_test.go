package quoted

import (
	"reflect"
	"strings"
	"testing"
)

func TestSplitMatchesGoCommandQuoting(t *testing.T) {
	for _, test := range []struct {
		name    string
		value   string
		want    []string
		wantErr string
	}{
		{name: "empty", value: "", want: nil},
		{name: "space", value: " ", want: nil},
		{name: "two", value: "a  b", want: []string{"a", "b"}},
		{name: "single quote", value: `'a b'`, want: []string{"a b"}},
		{name: "double quote", value: `"a b"`, want: []string{"a b"}},
		{name: "adjacent quotes", value: `'a '"b "`, want: []string{"a ", "b "}},
		{name: "no unescaping", value: `\'`, want: []string{`\'`}},
		{name: "unterminated", value: `'a`, wantErr: "unterminated ' string"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := Split(test.value)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("Split(%q) error = %v, want %q", test.value, err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("Split(%q) = %#v, want %#v", test.value, got, test.want)
			}
		})
	}
}

func TestFilterPreservesQuotedFields(t *testing.T) {
	keep := func(field string) bool { return field != "omit this" }
	for _, tc := range []struct {
		name, input, want string
		wantError         bool
	}{
		{"original whitespace", "\t'keep one'  two ", "\t'keep one'  two ", false},
		{"drop decoded field", `"omit this" 'keep "A B"' "keep 'C D'"`, `'keep "A B"' "keep 'C D'"`, false},
		{"drop all", `'omit this' "omit this"`, "", false},
		{"invalid input", `"omit this" 'incomplete`, `"omit this" 'incomplete`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Filter(tc.input, keep)
			if got != tc.want || (err != nil) != tc.wantError {
				t.Fatalf("Filter(%q) = %q, %v; want %q, error=%v", tc.input, got, err, tc.want, tc.wantError)
			}
		})
	}
}
