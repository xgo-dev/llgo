package main

import (
	"encoding/json"
	"fmt"
	"os"
)

const editMarker = 1

type envelope struct {
	Version int            `json:"version"`
	Kind    string         `json:"kind"`
	Meta    map[string]int `json:"meta"`
	Items   []string       `json:"items"`
}

func main() {
	in := envelope{
		Version: editMarker,
		Kind:    "telemetry",
		Meta:    map[string]int{"count": 3, "rev": editMarker},
		Items:   []string{"alpha", "beta", "gamma"},
	}
	raw, err := json.Marshal(in)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var out envelope
	if err := json.Unmarshal(raw, &out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("ok:%d:%s:%d\n", out.Version, out.Kind, len(out.Items))
}
