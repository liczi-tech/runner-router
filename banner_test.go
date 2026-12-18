package main

import (
	"os"
	"strings"
	"testing"
)

// The logo at the top of README.md must be the banner the binary prints on startup. The
// container build copies only the Go files, so there the test skips.
func TestReadmeBanner(t *testing.T) {
	b, err := os.ReadFile("README.md")
	if os.IsNotExist(err) {
		t.Skip("no README.md in this tree")
	}
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "```text\n"+banner+"\n```") {
		t.Fatal("README.md logo differs from banner in main.go")
	}
}
