package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const hostileLogPath = "/Users/alice/a\x1b]0;x\a\x1b[31mb\u009b1mc\x7fd\u202ee\r\n2026/01/02 03:04:05 termp: forged"

// TestDaemonLogFileIsSanitized logs through the writer start installs for a daemon that
// owns its log (#907). It runs in a child, because start also points the process's stderr
// at the log, and start stops there: the PID folder is below a file, so no daemon runs.
func TestDaemonLogFileIsSanitized(t *testing.T) {
	const childEnv = "TERMP_TEST_LOG_FILE_CHILD"
	if os.Getenv(childEnv) == "" {
		command := exec.Command(os.Args[0], "-test.run=^TestDaemonLogFileIsSanitized$")
		command.Env = append(os.Environ(), childEnv+"=1")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("child: %v\n%s", err, output)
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
