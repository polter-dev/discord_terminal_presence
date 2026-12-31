package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	// childTimeout is far above the slowest child of runChild: seconds, under -race.
	childTimeout = 2 * time.Minute
	// childTail is how much runChild shows of each output and each log.
	childTail = 64 << 10
)

// Only the tests of runChild replace these.
var (
	childWaitDelay = 10 * time.Second
	startChild     = (*exec.Cmd).Start
	waitForChild   = (*exec.Cmd).Wait
)

// runChild runs a child process and waits for it at most 1.5 times limit plus twice
// childWaitDelay, whatever the child does (#972, #982). A copy of this test binary gets
// limit as its own test timeout, so that it prints its goroutines. Any child still running
// after 1.5 times limit is killed, and childWaitDelay later its pipes are closed. Another
// childWaitDelay later runChild stops waiting: a process that outlives the kill, or a start
// that never returns, is then left behind, and the error says so. A nil env is inherited.
//
// The error holds the end of what the child left: its output and every termp.log under
// logRoot, which is where the goroutines are once a child points its stderr at its log.
// It wraps an *exec.ExitError only if the child ended by itself.
func runChild(limit time.Duration, logRoot string, env []string, name string, args ...string) (stdout, stderr string, err error) {
	if name == os.Args[0] {
		args = append([]string{"-test.timeout=" + limit.String()}, args...)
	}
	killAfter := limit * 3 / 2
	giveUp := time.After(killAfter + 2*childWaitDelay)
	ctx, cancel := context.WithTimeout(context.Background(), killAfter)
	defer cancel() // also kills a child whose start returns after runChild gave up
	command := exec.CommandContext(ctx, name, args...)
	command.Env = env
	command.WaitDelay = childWaitDelay
	var out, errOut childOutput
	command.Stdout, command.Stderr = &out, &errOut

	// Process.Wait has no deadline: on Windows it is WaitForSingleObject(INFINITE).
	started, done := make(chan int, 1), make(chan error, 1)
	start, wait := startChild, waitForChild
	go func() {
		err := start(command)
		if err == nil {
			started <- command.Process.Pid
			err = wait(command)
		}
		done <- err
	}()
	select {
	case err = <-done:
		if err != nil && ctx.Err() != nil {
			err = fmt.Errorf("killed after %v: %w", killAfter, ctx.Err())
		}
	case <-giveUp:
		select {
		case pid := <-started:
			err = fmt.Errorf("child would not die: killed after %v, still waiting %v later; process %d may be left behind", killAfter, 2*childWaitDelay, pid)
		default:
			err = fmt.Errorf("child did not finish starting within %v; a process may be left behind, PID unknown", killAfter+2*childWaitDelay)
		}
	}
	stdout, stderr = out.String(), errOut.String()
	if err != nil {
		err = fmt.Errorf("%w\nchild stdout:\n%schild stderr:\n%schild log:\n%s", err,
			quoteTail(stdout), quoteTail(stderr), daemonLogsUnder(logRoot))
	}
	return stdout, stderr, err
}

// childOutput can be read while a child that would not die may still write to it.
type childOutput struct {
	mu   sync.Mutex
	text strings.Builder
}

func (o *childOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.Write(p)
}

func (o *childOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}

// failedByItself returns nil if the child of runChild ended by itself with a failure and
// output has want. A child that was killed may have printed want too, so want is not enough.
func failedByItself(err error, output, want string) error {
	if !errors.As(err, new(*exec.ExitError)) || !strings.Contains(output, want) {
		return fmt.Errorf("child result %v; want a failure of its own with %q in:\n%s", err, want, quoteTail(output))
	}
	return nil
}

// quoteTail quotes each line of the end of text, which may hold hostile bytes.
func quoteTail(text string) string {
	var quoted strings.Builder
	for line := range strings.Lines(text[max(0, len(text)-childTail):]) {
		fmt.Fprintf(&quoted, "  %q\n", line)
	}
	return quoted.String()
}

// daemonLogsUnder quotes the end of every log the daemons under root write. A dump written
// while the log is being rotated is in termp.log.1. An empty root means no log is expected.
func daemonLogsUnder(root string) string {
	if root == "" {
		return ""
	}
	var logs strings.Builder
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		switch entry.Name() {
		case "termp.log.1":
			logs.WriteString("rotated child log:\n")
		case "termp.log", "stderr.log":
		default:
			return nil
		}
		tail, err := readTail(path)
		logs.WriteString(quoteTail(tail))
		if err != nil {
			fmt.Fprintf(&logs, "  (unreadable: %q)\n", err)
		} else if tail == "" {
			logs.WriteString("  (empty)\n")
		}
		return nil
	})
	if logs.Len() == 0 {
		return "  (missing: the child left no log)\n"
	}
	return logs.String()
}

// readTail reads only the end of a file, which may be large or still growing.
func readTail(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	data, err := io.ReadAll(io.NewSectionReader(file, max(0, info.Size()-childTail), childTail))
	return string(data), err
}

// stubChild replaces how runChild starts or waits for a child, with short limits.
func stubChild(t *testing.T, function *func(*exec.Cmd) error, stub func(*exec.Cmd) error) {
	t.Helper()
	oldFunction, oldDelay := *function, childWaitDelay
	*function, childWaitDelay = stub, 50*time.Millisecond
	t.Cleanup(func() { *function, childWaitDelay = oldFunction, oldDelay })
}

// TestDaemonLogChildThatWillNotDie replaces the wait with one that the kill does not end
// (#982). The child itself is an ordinary one that selects no test and does die.
func TestDaemonLogChildThatWillNotDie(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "termp.log"), []byte("last\x1b[31m words\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pid, release, reaped := make(chan int, 1), make(chan struct{}), make(chan struct{})
	stubChild(t, &waitForChild, func(command *exec.Cmd) error {
		defer close(reaped)
		if command.WaitDelay != childWaitDelay {
			t.Errorf("WaitDelay = %v, want %v: a pipe held open would look like a child that will not die", command.WaitDelay, childWaitDelay)
		}
		pid <- command.Process.Pid
		_, _ = io.WriteString(command.Stdout, "last output\n")
		<-release
		return command.Wait()
	})
	t.Cleanup(func() {
		close(release)
		select {
		case <-reaped:
		case <-time.After(20 * time.Second):
			t.Error("the child was not reaped")
		}
	})

	began := time.Now()
	_, _, err := runChild(300*time.Millisecond, root, append(os.Environ(), "TERMP_TEST_ROOT="+root), os.Args[0], "-test.run=^$")
	if elapsed := time.Since(began); elapsed < 550*time.Millisecond || elapsed > 10*time.Second {
		t.Errorf("returned after %v, want the kill at 450ms plus twice the wait delay", elapsed)
	}
	if err == nil || !strings.Contains(err.Error(), "child would not die: killed after 450ms") {
		t.Fatalf("error = %v, want a child that would not die", err)
	}
	t.Log(err)
	assertTerminalSafe(t, err.Error())
	for _, want := range []string{fmt.Sprintf("process %d may be left behind", <-pid), `"last output\n"`, `"last\x1b[31m words\n"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not contain %q", want)
		}
	}
	if failedByItself(err, "last output", "last output") == nil {
		t.Error("a child that would not die counts as one that failed by itself")
	}
}

// TestDaemonLogChildThatNeverStarts starts no process: its start returns an error at the end.
func TestDaemonLogChildThatNeverStarts(t *testing.T) {
	release := make(chan struct{})
	stubChild(t, &startChild, func(*exec.Cmd) error {
		<-release
		return errors.New("released")
	})
	t.Cleanup(func() { close(release) })
	_, _, err := runChild(20*time.Millisecond, t.TempDir(), nil, os.Args[0], "-test.run=^$")
	for _, want := range []string{"did not finish starting within 130ms", "PID unknown", "missing: the child left no log"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want %q", err, want)
		}
	}
}

// TestDaemonLogTailIsBounded reads large logs, as rotation leaves them.
func TestDaemonLogTailIsBounded(t *testing.T) {
	root := t.TempDir()
	filler := strings.Repeat("filler filler filler filler filler filler filler\n", 10<<20/49)
	for name, end := range map[string]string{"termp.log": "end of the log\n", "termp.log.1": "end of the rotated log\n"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("head\n"+filler+end), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	logs := daemonLogsUnder(root)
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("two logs of %d bytes: allocated %d, returned %d", len(filler), allocated, len(logs))
	if allocated > 4<<20 {
		t.Errorf("allocated %d bytes, want only the tails to be read", allocated)
	}
	if len(logs) > 4*childTail || strings.Contains(logs, `"head\n"`) {
		t.Errorf("returned %d bytes, want the ends only", len(logs))
	}
	for _, want := range []string{`"end of the log\n"`, "rotated child log:\n", `"end of the rotated log\n"`} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs do not contain %q", want)
		}
	}
	if got := quoteTail(filler); len(got) > 2*childTail {
		t.Errorf("quoteTail returned %d bytes", len(got))
	}
}

// TestDaemonLogChildThatWronglySucceeds covers a child that a test expects to fail.
func TestDaemonLogChildThatWronglySucceeds(t *testing.T) {
	err := failedByItself(nil, "marker and \x1b[31mmore\n", "marker")
	if err == nil || !strings.Contains(err.Error(), `"marker and \x1b[31mmore\n"`) {
		t.Errorf("failedByItself() = %v, want an error with the child's output", err)
	}
	if err := failedByItself(&exec.ExitError{}, "other", "marker"); err == nil {
		t.Error("a failure without the marker was accepted")
	}
	if err := failedByItself(&exec.ExitError{}, "marker", "marker"); err != nil {
		t.Errorf("a failure of its own was refused: %v", err)
	}
}
