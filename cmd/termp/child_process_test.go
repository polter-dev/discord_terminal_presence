package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// childTimeout is far above the slowest child of runChild: seconds, under -race.
const childTimeout = 2 * time.Minute

// runChild runs a child process that cannot use up the package timeout (#972). A copy of
// this test binary gets limit as its own test timeout, so that it prints its goroutines;
// any child still running after 1.5 times limit is killed. A nil env is inherited.
//
// The error holds the end of what the child left: its output and every termp.log under
// logRoot, which is where the goroutines are once a child points its stderr at its log.
// It wraps an *exec.ExitError only if the child ended by itself.
func runChild(limit time.Duration, logRoot string, env []string, name string, args ...string) (stdout, stderr string, err error) {
	if name == os.Args[0] {
		args = append([]string{"-test.timeout=" + limit.String()}, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit*3/2)
	defer cancel()
	command := exec.CommandContext(ctx, name, args...)
	command.Env = env
	command.WaitDelay = 10 * time.Second
	var out, errOut strings.Builder
	command.Stdout, command.Stderr = &out, &errOut
	if err = command.Run(); err != nil {
		if ctx.Err() != nil {
			err = fmt.Errorf("killed after %v: %w", limit*3/2, ctx.Err())
		}
		err = fmt.Errorf("%w\nchild stdout:\n%schild stderr:\n%schild log:\n%s", err,
			quoteTail(out.String()), quoteTail(errOut.String()), quoteTail(daemonLogsUnder(logRoot)))
	}
	return out.String(), errOut.String(), err
}

// quoteTail quotes each line of the last 64 KB of text, which may hold hostile bytes.
func quoteTail(text string) string {
	var quoted strings.Builder
	for line := range strings.Lines(text[max(0, len(text)-64<<10):]) {
		fmt.Fprintf(&quoted, "  %q\n", line)
	}
	return quoted.String()
}

// daemonLogsUnder returns every log the daemons under root write.
func daemonLogsUnder(root string) string {
	var logs strings.Builder
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && (entry.Name() == "termp.log" || entry.Name() == "stderr.log") {
			data, _ := os.ReadFile(path)
			logs.Write(data)
		}
		return nil
	})
	return logs.String()
}
