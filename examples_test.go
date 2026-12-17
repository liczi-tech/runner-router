package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The shipped pool lists (examples/, deploy/) must load with at least one pool usable as the
// fail-safe pool. The container build copies only the Go files, so there the test skips.
func TestShippedPoolLists(t *testing.T) {
	var files []string
	for _, pattern := range []string{"examples/pools/*.json", "deploy/*/pools.json"} {
		m, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	if len(files) == 0 {
		t.Skip("no pool lists in this tree")
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var entries []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(b, &entries); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		var lastErr error
		ok := false
		for _, e := range entries {
			if _, _, err := parsePools(string(b), e.Name); err == nil {
				ok = true
				break
			} else {
				lastErr = err
			}
		}
		if !ok {
			t.Errorf("%s: does not load with any pool as the fail-safe pool: %v", f, lastErr)
		}
	}
}
