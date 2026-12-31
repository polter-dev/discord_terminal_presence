//go:build windows

package service

import (
	"context"
	"testing"
	"time"
)

// Killing cmd alone would leave the program behind and holding the output (#1063).
func TestUTF8CommandTimesOutWithItsProgram(t *testing.T) {
	allowRealCommands(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	cmd := utf8Command(ctx, "ping", "-n", "60", "127.0.0.1")
	cmd.WaitDelay = 30 * time.Second
	start := time.Now()
	out, err := cmd.CombinedOutput()
	if elapsed := time.Since(start); err == nil || len(out) == 0 || elapsed > 20*time.Second {
		t.Fatalf("ended after %s with error %v and output %q, want ping started, then stopped at 3s", elapsed, err, out)
	}
}
