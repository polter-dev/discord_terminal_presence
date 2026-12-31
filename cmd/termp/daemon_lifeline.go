//go:build termp_test_lifeline

package main

import (
	"fmt"
	"os"
)

// Only tests that run a real daemon build termp with this file, so no release
// contains it. The test binary holds the other end of the pipe on descriptor 3,
// which every child and every exec inherits. The kernel closes that end however
// the test binary dies, and then this process exits (#901).
func init() {
	lifeline := os.NewFile(3, "lifeline")
	if info, err := lifeline.Stat(); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		fmt.Fprintln(os.Stderr, "termp test build: no lifeline on descriptor 3")
		os.Exit(1)
	}
	go func() {
		_, _ = lifeline.Read(make([]byte, 1))
		os.Exit(1)
	}()
}
