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
	killChild      = func(command *exec.Cmd) error { return command.Process.Kill() }
	giveUpAfter    = time.After
)

// runChild runs a child process and waits for it at most 1.5 times limit plus twice
// childWaitDelay, whatever the child does (#972, #982). A copy of this test binary gets
// limit as its own test timeout, so that it prints its goroutines. Any child still running
// after 1.5 times limit is killed, and childWaitDelay later its pipes are closed. Another
// childWaitDelay later runChild stops waiting: a process that outlives the kill, or a start
// that never returns, is then left behind, and the error says so. If that start returns
// after all, its child is killed because the deadline has passed. A nil env is inherited.
//
// The error holds the end of what the child left: its output and every termp.log under
// logRoot, which is where the goroutines are once a child points its stderr at its log.
// It wraps an *exec.ExitError only if the child ended by itself. It also has what the kill
// returned, but not what the second kill, by os/exec after childWaitDelay, returned: only
// a Wait that returns would tell.
func runChild(limit time.Duration, logRoot string, env []string, name string, args ...string) (stdout, stderr string, err error) {
	if name == os.Args[0] {
		args = append([]string{"-test.timeout=" + limit.String()}, args...)
	}
	killAfter := limit * 3 / 2
	giveUp := giveUpAfter(killAfter + 2*childWaitDelay)
	ctx, cancel := context.WithTimeout(context.Background(), killAfter)
	defer cancel()
	command := exec.CommandContext(ctx, name, args...)
	command.Env = env
	command.WaitDelay = childWaitDelay
	var out, errOut childOutput
	command.Stdout, command.Stderr = &out, &errOut

	kill, killed := killChild, make(chan error, 1)
	command.Cancel = func() error {
		err := kill(command)
		killed <- err
		return err
	}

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
		select {
		case killErr := <-killed:
			if err != nil && killErr != nil {
				err = fmt.Errorf("kill sent after %v, the kill returned: %v; the child: %v", killAfter, killErr, err)
			} else if err != nil {
				err = fmt.Errorf("kill sent after %v: %w", killAfter, ctx.Err())
			}
		default: // no kill was sent
		}
	case <-giveUp:
		select {
		case pid := <-started:
			result := fmt.Sprintf("the kill due after %v has not returned", killAfter)
			select {
			case killErr := <-killed:
				result = fmt.Sprintf("kill sent after %v, the kill reported success", killAfter)
				if killErr != nil {
					result = fmt.Sprintf("kill sent after %v, the kill returned: %v", killAfter, killErr)
				}
			default:
			}
			err = fmt.Errorf("gave up waiting for the child after %v: %s; process %d may be left behind", killAfter+2*childWaitDelay, result, pid)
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
// while the log is being rotated is in termp.log.1. A folder that cannot be read is named,
// since it may hold a log. An empty root means no log is expected.
func daemonLogsUnder(root string) string {
	if root == "" {
		return ""
	}
	var logs strings.Builder
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				fmt.Fprintf(&logs, "  (unreadable: %q)\n", err)
			}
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

// stubChild replaces one of the functions runChild uses, and shortens its wait delay.
func stubChild[F any](t *testing.T, function *F, stub F) {
	t.Helper()
	oldFunction, oldDelay := *function, childWaitDelay
	*function, childWaitDelay = stub, 50*time.Millisecond
	t.Cleanup(func() { *function, childWaitDelay = oldFunction, oldDelay })
}

// awaitReaped waits until a test's own wait for its child has returned.
func awaitReaped(t *testing.T, reaped <-chan struct{}) {
	t.Helper()
	select {
	case <-reaped:
	case <-time.After(20 * time.Second):
		t.Error("the child was not reaped")
	}
}

// TestDaemonLogKillResultIsReported replaces the kill, and the wait with one that the kill
// does not end (#982, #988). The child itself is an ordinary one that fails at once because
// its test pattern is invalid. The test decides when the deadlines pass, so that a slow
// process start cannot use them up.
func TestDaemonLogKillResultIsReported(t *testing.T) {
	refused := errors.New("kill refused")
	for _, tt := range []struct {
		name           string
		sent, waitEnds bool
		killErr        error
		want           string
	}{
		{"refused", true, false, refused, "gave up waiting for the child after 1m30.1s: kill sent after 1m30s, the kill returned: kill refused; process %d may be left behind\n"},
		{"no effect", true, false, nil, "gave up waiting for the child after 1m30.1s: kill sent after 1m30s, the kill reported success; process %d may be left behind\n"},
		{"kill does not return", false, false, nil, "gave up waiting for the child after 1m30.1s: the kill due after 1m30s has not returned; process %d may be left behind\n"},
		{"refused, then the child ends", true, true, refused, "kill sent after 1m30s, the kill returned: kill refused; the child: exit status 1\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "termp.log"), []byte("last\x1b[31m words\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			pid, release, reaped, giveUp := make(chan int, 1), make(chan struct{}), make(chan struct{}), make(chan time.Time)
			stubChild(t, &killChild, func(*exec.Cmd) error { return tt.killErr })
			stubChild(t, &giveUpAfter, func(limit time.Duration) <-chan time.Time {
				if limit != 90*time.Second+2*childWaitDelay {
					t.Errorf("gives up after %v, want the kill at 1m30s plus twice the wait delay", limit)
				}
				return giveUp
			})
			stubChild(t, &waitForChild, func(command *exec.Cmd) error {
				defer close(reaped)
				if command.WaitDelay != childWaitDelay {
					t.Errorf("WaitDelay = %v, want %v: a pipe held open would look like a child that will not die", command.WaitDelay, childWaitDelay)
				}
				if command.Args[1] != "-test.timeout=1m0s" {
					t.Errorf("first argument = %q, want the limit as the child's own test timeout", command.Args[1])
				}
				pid <- command.Process.Pid
				_, _ = io.WriteString(command.Stdout, "last output\n")
				if tt.sent {
					_ = command.Cancel() // as os/exec does at the deadline
				}
				if !tt.waitEnds {
					close(giveUp)
					<-release
				}
				return command.Wait()
			})
			t.Cleanup(func() {
				close(release)
				awaitReaped(t, reaped)
			})

			_, _, err := runChild(time.Minute, root, append(os.Environ(), "TERMP_TEST_ROOT="+root), os.Args[0], "-test.run=[")
			if err == nil {
				t.Fatal("no error")
			}
			t.Log(err)
			assertTerminalSafe(t, err.Error())
			want := tt.want
			if !tt.waitEnds {
				want = fmt.Sprintf(want, <-pid)
			}
			if !strings.HasPrefix(err.Error(), want) {
				t.Errorf("error does not start with %q", want)
			}
			for _, want := range []string{`"last output\n"`, `"last\x1b[31m words\n"`} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error does not contain %q", want)
				}
			}
			if failedByItself(err, "last output", "last output") == nil {
				t.Error("a child that was sent a kill counts as one that failed by itself")
			}
		})
	}
}

// TestDaemonLogChildThatStartsLate holds back the return of the start of an ordinary child
// until runChild has given up. The child still has to be waited for.
func TestDaemonLogChildThatStartsLate(t *testing.T) {
	giveUp, release, reaped := make(chan time.Time), make(chan struct{}), make(chan struct{})
	stubChild(t, &giveUpAfter, func(time.Duration) <-chan time.Time { return giveUp })
	stubChild(t, &startChild, func(command *exec.Cmd) error {
		err := command.Start()
		close(giveUp)
		<-release
		return err
	})
	stubChild(t, &waitForChild, func(command *exec.Cmd) error {
		defer close(reaped)
		return command.Wait()
	})
	_, _, err := runChild(time.Minute, "", nil, os.Args[0], "-test.run=^$")
	close(release)
	awaitReaped(t, reaped)
	if err == nil || !strings.Contains(err.Error(), "did not finish starting") {
		t.Errorf("error = %v, want a start that did not finish", err)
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

// TestDaemonLogStateIsNamed covers what is shown in place of a log that has no text.
func TestDaemonLogStateIsNamed(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "termp.log"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, want := daemonLogsUnder(root), "  (empty)\n"; got != want {
		t.Errorf("empty log: %q, want %q", got, want)
	}

	// A folder in place of the log cannot be read on any OS, whatever the file modes do.
	root = t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "termp.log"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := daemonLogsUnder(root); !strings.HasPrefix(got, "  (unreadable: ") || !strings.Contains(got, "termp.log") {
		t.Errorf("unreadable log: %q", got)
	}

	if got, want := daemonLogsUnder(filepath.Join(root, "none")), "  (missing: the child left no log)\n"; got != want {
		t.Errorf("no folder: %q, want %q", got, want)
	}

	if runtime.GOOS == "windows" {
		return // a file mode cannot make a folder unreadable there
	}
	root = t.TempDir()
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if _, err := os.ReadDir(locked); err == nil {
		t.Skip("this user can read every folder")
	}
	if got := daemonLogsUnder(root); !strings.HasPrefix(got, "  (unreadable: ") || !strings.Contains(got, "locked") {
		t.Errorf("unreadable folder: %q", got)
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
