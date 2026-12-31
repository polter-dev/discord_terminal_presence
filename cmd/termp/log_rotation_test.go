package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The parent of a detached start opens the log and the child inherits that
// handle as stderr, so the child opens the log a second time (issue #871).
func TestDaemonLogOpensWhileParentHandleIsOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termp.log")
	inherited, err := openLogFile(path, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer inherited.Close()
	child, err := openLogFile(path, 0o600)
	if err != nil {
		t.Fatalf("second open while the first handle is open: %v", err)
	}
	_ = child.Close()
}

// The inherited handle stays open through every rotation, including the one
// that deletes the oldest generation, and still names the file it was opened on.
func TestRotatingLogWriterRotatesWhileParentHandleIsOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termp.log")
	inherited, err := openLogFile(path, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer inherited.Close()
	if _, err := inherited.WriteString("from-the-parent\n"); err != nil {
		t.Fatal(err)
	}
	// The log is already at the cap, so opening the writer rotates.
	writer, err := newRotatingLogWriter(path, 16, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := inherited.WriteString("late-raw-stderr\n"); err != nil {
		t.Fatal(err)
	}
	requireLogFiles(t, map[string]string{path: "", path + ".1": "from-the-parent\nlate-raw-stderr\n"})

	for line := 1; line <= 4; line++ {
		if _, err := fmt.Fprintf(writer, "daemon-line-%03d\n", line); err != nil {
			t.Fatal(err)
		}
	}
	requireLogFiles(t, map[string]string{
		path:        "daemon-line-004\n",
		path + ".1": "daemon-line-003\n",
		path + ".2": "daemon-line-002\n",
	})
}

// Two writers with their own handles, as an old and a new daemon have during an
// update: the rotation lock alone must keep every line whole and present.
func TestRotatingLogWriterLosesNothingWithConcurrentWriters(t *testing.T) {
	const writers, lines, retained = 2, 100, 50
	path := filepath.Join(t.TempDir(), "termp.log")
	var open [writers]*rotatingLogWriter
	for id := range open {
		writer, err := newRotatingLogWriter(path, 160, retained)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		open[id] = writer
	}
	var wait sync.WaitGroup
	for id, writer := range open {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for line := range lines {
				if _, err := fmt.Fprintf(writer, "writer-%d-line-%03d\n", id, line); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wait.Wait()

	seen := map[string]int{}
	files, err := filepath.Glob(path + "*")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.SplitAfter(string(data), "\n") {
			if line != "" {
				seen[line]++
			}
		}
	}
	for id := range writers {
		for line := range lines {
			if want := fmt.Sprintf("writer-%d-line-%03d\n", id, line); seen[want] != 1 {
				t.Errorf("%q written %d times, want once", want, seen[want])
			}
		}
	}
	if len(seen) != writers*lines {
		t.Errorf("%d distinct lines, want %d: a line was torn", len(seen), writers*lines)
	}
}

func requireLogFiles(t *testing.T, want map[string]string) {
	t.Helper()
	for path, want := range want {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != want {
			t.Fatalf("%s = %q, want %q", filepath.Base(path), data, want)
		}
	}
}

func TestRotatingLogWriterKeepsWholeLinesAcrossOpenWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termp.log")
	first, err := newRotatingLogWriter(path, 24, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := newRotatingLogWriter(path, 24, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	for _, write := range []struct {
		writer *rotatingLogWriter
		line   string
	}{
		{writer: first, line: "writer-one-line\n"},
		{writer: second, line: "writer-two-line\n"},
		{writer: first, line: "writer-one-next\n"},
	} {
		if _, err := write.writer.Write([]byte(write.line)); err != nil {
			t.Fatal(err)
		}
	}

	requireLogFiles(t, map[string]string{
		path:        "writer-one-next\n",
		path + ".1": "writer-two-line\n",
		path + ".2": "writer-one-line\n",
	})
}

func TestRotatingLogWriterBoundsRetainedFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termp.log")
	writer, err := newRotatingLogWriter(path, 32, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	for line := 0; line < 12; line++ {
		if _, err := fmt.Fprintf(writer, "complete-line-%02d\n", line); err != nil {
			t.Fatal(err)
		}
	}
	for _, suffix := range []string{"", ".1", ".2", ".3"} {
		data, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatalf("read generation %q: %v", suffix, err)
		}
		if !strings.HasSuffix(string(data), "\n") {
			t.Fatalf("generation %q ends with a partial line: %q", suffix, data)
		}
	}
	if _, err := os.Stat(path + ".4"); !os.IsNotExist(err) {
		t.Fatalf("unexpected generation 4: %v", err)
	}
}

func TestRotatingLogWriterCapturesPanicOnRedirectedStderr(t *testing.T) {
	if os.Getenv("TERMP_TEST_PANIC_LOG") != "" {
		writer, err := newRotatingLogWriter(os.Getenv("TERMP_TEST_PANIC_LOG"), 1<<20, 3)
		if err != nil {
			panic(err)
		}
		if err := writer.RedirectStderr(); err != nil {
			panic(err)
		}
		panic("detached-child-panic-marker")
	}

	path := filepath.Join(t.TempDir(), "termp.log")
	_, _, err := runChild(childTimeout, filepath.Dir(path), append(os.Environ(), "TERMP_TEST_PANIC_LOG="+path),
		os.Args[0], "-test.run=^TestRotatingLogWriterCapturesPanicOnRedirectedStderr$")
	if !errors.As(err, new(*exec.ExitError)) {
		t.Fatalf("panic helper did not exit with a failure: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "panic: detached-child-panic-marker") ||
		!strings.Contains(string(data), "TestRotatingLogWriterCapturesPanicOnRedirectedStderr") {
		t.Fatalf("panic log does not contain panic and stack:\n%s", data)
	}
	t.Logf("captured detached child panic in %s:\n%s", path, data)
}
