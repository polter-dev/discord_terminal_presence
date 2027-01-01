package main

import (
	"os"
	"strings"
	"testing"
)

func TestWriteTable(t *testing.T) {
	var b strings.Builder
	for _, tt := range completionTable {
		b.WriteString(strings.TrimSpace("termp "+tt.before) + "\n")
	}
	if err := os.WriteFile("/tmp/w/table", []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}
