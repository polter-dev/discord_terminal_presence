package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	psprocess "github.com/shirou/gopsutil/v4/process"
)

// logFileChildEnv marks the child of TestDaemonLogFileIsSanitized; "stall" makes it wait.
const logFileChildEnv = "TERMP_TEST_LOG_FILE_CHILD"

const hostileLogPath = "/Users/alice/a\x1b]0;x\a\x1b[31mb\u009b1mc\x7fd\u202ee\r\n2026/01/02 03:04:05 termp: forged"

// TestDaemonLogFileIsSanitized logs through the writer start installs for a daemon that
// owns its log (#907). It runs in a child, because start also points the process's stderr
// at the log, and start stops there: the PID folder is below a file, so no daemon runs.
func TestDaemonLogFileIsSanitized(t *testing.T) {
	mode := os.Getenv(logFileChildEnv)
	if mode == "" {
		if err := runLogFileChild(t, childTimeout, "1"); err != nil {
			t.Fatalf("child: %v", err)
		}
		return
	}

	notAFolder := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notAFolder, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(notAFolder, "run"))
	path, err := detachedLogPath()
	if err != nil {
		t.Fatal(err)
	}
	if !pathWithinTree(testSignalRoot, path) {
		t.Fatalf("log path %q is outside the test tree", path)
	}
	log.SetFlags(log.Lmsgprefix) // no timestamp, so the bytes can be compared
	log.SetPrefix("termp: ")
	if err := start([]string{"--foreground", "--" + daemonLogFlag}); err == nil {
		t.Fatal("start() succeeded without a PID folder")
	}
	if mode == "stall" {
		fmt.Fprintf(os.Stderr, "\x1b[31mstalled pid=%d\n", os.Getpid())
		time.Sleep(time.Minute) // bounded, so it ends even if every deadline is broken
		t.Fatal("nothing stopped the stalled child")
	}
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	const ordinary = `daemon started: naïve 漢字 👩‍👩‍👧  "C:\Users\alice\termp.exe" trailing `
	const safePath = "/Users/alice/ab1mcde ; 2026/01/02 03:04:05 termp: forged"
	log.Print(ordinary)
	log.Printf("remove %s: no", hostileLogPath)
	log.Print(ordinary)
	want := "termp: " + ordinary + "\ntermp: remove " + safePath + ": no\ntermp: " + ordinary + "\n"
	if got := read(path); got != want {
		t.Errorf("log file = %q\nwant %q", got, want)
	}

	// Windows refuses to create the name, and the watch then fails quoting it all the same.
	configDir := filepath.Join(t.TempDir(), "a\x1b]0;x\a\x1b[31mb\u009b1mc\x7fd\u202ee\r\nforged")
	_ = os.WriteFile(configDir, nil, 0o600)
	before := len(read(path))
	tryStartConfigWatch(context.Background(), nil, filepath.Join(configDir, "config.toml"), log.Printf)
	record := read(path)[before:]
	assertTerminalSafe(t, record)
	if !strings.HasPrefix(record, "termp: config watch disabled: ") || strings.Count(record, "\n") != 1 {
		t.Errorf("config watch record = %q, want one line", record)
	}

	// Across a rotation: every record once, whole and in order, and the rotation happens
	// when the sanitized bytes reach the cap.
	expected := read(path)
	const raw, safe = "\x1b[31mx", "x"
	for i := range 1500 {
		log.Printf("record %d %s %s", i, strings.Repeat(raw, 1000), hostileLogPath)
		expected += fmt.Sprintf("termp: record %d %s %s\n", i, strings.Repeat(safe, 1000), safePath)
	}
	rotated, current := read(path+".1"), read(path)
	if rotated+current != expected {
		t.Errorf("records changed across the rotation: %d + %d bytes, want %d", len(rotated), len(current), len(expected))
	}
	next := strings.Index(current, "\n") + 1
	if len(rotated) > detachedLogMaxBytes || len(rotated)+next <= detachedLogMaxBytes {
		t.Errorf("rotated at %d bytes with a %d byte record to write, cap %d", len(rotated), next, detachedLogMaxBytes)
	}
}

// runLogFileChild runs the child of TestDaemonLogFileIsSanitized with its files in a
// folder of its own, where runChild finds the log.
func runLogFileChild(t *testing.T, limit time.Duration, mode string, args ...string) error {
	t.Helper()
	root := t.TempDir()
	_, _, err := runChild(limit, root, append(os.Environ(), logFileChildEnv+"="+mode, "TERMP_TEST_ROOT="+root),
		os.Args[0], append([]string{"-test.run=^TestDaemonLogFileIsSanitized$"}, args...)...)
	return err
}

// TestDaemonLogStalledChildLeavesEvidence stalls that child, which starts no process of its
// own, and checks that it is stopped and that the error shows where it was (#972).
func TestDaemonLogStalledChildLeavesEvidence(t *testing.T) {
	// The deadline is real, but the kill waits until the child has stalled, however long that
	// took (#1042). A child that never stalls leaves its goroutines first, by its own timeout.
	kill := killChild
	t.Cleanup(func() { killChild = kill })
	killChild = func(command *exec.Cmd) error {
		root := strings.TrimPrefix(command.Env[len(command.Env)-1], "TERMP_TEST_ROOT=")
		for deadline := time.Now().Add(15 * time.Second); !strings.Contains(daemonLogsUnder(root), "stalled pid="); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Error("timed out waiting for the child to write \"stalled pid=\" to its log before the kill")
				break
			}
		}
		return kill(command)
	}
	for _, tt := range []struct {
		name  string
		limit time.Duration
		args  []string
		want  []string
	}{
		{"own timeout", childTimeout, []string{"-test.timeout=4s"}, []string{"exit status 2", "panic: test timed out after 4s", "time.Sleep(", "TestDaemonLogFileIsSanitized("}},
		{"killed", 2 * time.Second, []string{"-test.timeout=12s"}, []string{"kill sent after 3s: context deadline exceeded"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			started := time.Now()
			err := runLogFileChild(t, tt.limit, "stall", tt.args...)
			if err == nil {
				t.Fatal("the stalled child succeeded")
			}
			if elapsed := time.Since(started); elapsed > 20*time.Second {
				t.Errorf("returned after %v", elapsed)
			}
			text := err.Error()
			t.Log(text)
			assertTerminalSafe(t, text)
			for _, want := range tt.want {
				if !strings.Contains(text, want) {
					t.Errorf("error does not contain %q", want)
				}
			}
			if tt.name == "killed" && strings.Contains(text, "panic: test timed out") {
				t.Error("the kill did not end the child: its own test timeout did")
			}
			// Both children printed this, but only one ended by itself.
			if err := failedByItself(err, text, "stalled pid="); (err == nil) != (tt.name == "own timeout") {
				t.Errorf("failedByItself() = %v", err)
			}
			match := regexp.MustCompile(`stalled pid=(\d+)`).FindStringSubmatch(text)
			if match == nil {
				t.Fatal("error does not contain the child's last output")
			}
			pid, err := strconv.ParseInt(match[1], 10, 32)
			if err != nil {
				t.Fatal(err)
			}
			// The path tells the child from a process that was given its id since.
			if process, err := psprocess.NewProcess(int32(pid)); err == nil {
				if path, _ := process.Exe(); filepath.Base(path) == filepath.Base(os.Args[0]) {
					t.Errorf("child %d is still running", pid)
				}
			}
		})
	}
}

func TestTerminalLogOnRotatingWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termp.log")
	rotating, err := newRotatingLogWriter(path, 32, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer rotating.Close()
	writer := terminalLog{rotating}

	for _, tt := range []struct{ name, record, want string }{
		{"raw size over the cap", strings.Repeat("\x1b[31mx", 20) + "\n", strings.Repeat("x", 20) + "\n"},
		{"sanitized size over the cap", strings.Repeat("\x1b[31mx", 40) + "\n", strings.Repeat("x", 31) + "\n"},
		{"no line break at the end", "partial\x1b[31m", "partial\n"},
	} {
		if n, err := writer.Write([]byte(tt.record)); n != len(tt.record) || err != nil {
			t.Errorf("%s: Write() = %d, %v; want %d, nil", tt.name, n, err, len(tt.record))
		}
		requireLogFiles(t, map[string]string{path: tt.want})
		if err := os.Truncate(path, 0); err != nil {
			t.Fatal(err)
		}
	}

	if err := rotating.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := writer.Write([]byte("lost\n")); n != 0 || err == nil {
		t.Errorf("Write() on a closed log = %d, %v; want 0 and the error", n, err)
	}
}
