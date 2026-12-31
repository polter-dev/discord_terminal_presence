package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

const (
	backupTestRecord        = 16 << 10
	backupTestPerGeneration = detachedLogMaxBytes / backupTestRecord
	backupTestRecords       = 6*backupTestPerGeneration + 1
)

// backupState puts something at a backup path. Its victim folder lies outside
// the log folder; links lead into it.
type backupState struct {
	name  string
	plant func(t *testing.T, slot, victim string)
}

func portableBackupStates() []backupState {
	link := func(target string) func(*testing.T, string, string) {
		return func(t *testing.T, slot, victim string) {
			symlinkOrSkip(t, filepath.Join(victim, target), slot)
		}
	}
	return []backupState{
		{"empty folder", func(t *testing.T, slot, _ string) {
			if err := os.Mkdir(slot, 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{"folder with a file", func(t *testing.T, slot, _ string) {
			if err := os.Mkdir(slot, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(slot, "notes.txt"), []byte("user notes\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"link to a file", link("file.txt")},
		{"link to a folder", link("folder")},
		{"dangling link", link("missing")},
		{"link loop", func(t *testing.T, slot, _ string) { symlinkOrSkip(t, slot, slot) }},
	}
}

// snapshotTree describes every entry at and below root without following links.
func snapshotTree(t *testing.T, root string) string {
	t.Helper()
	var out bytes.Buffer
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		fmt.Fprintf(&out, "%s %v %v", path, info.Mode(), info.ModTime())
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(&out, " %q", data)
		} else if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(&out, " -> %s", target)
		}
		fmt.Fprintln(&out)
		return nil
	})
	if err != nil {
		return "gone: " + err.Error()
	}
	return out.String()
}

// writeBackupTestRecords writes records first to end-1 through writer and returns the
// largest size the live log reached and the first write error.
func writeBackupTestRecords(t *testing.T, writer *rotatingLogWriter, path string, first, end int) (int64, error) {
	t.Helper()
	var largest int64
	var firstErr error
	for number := first; number < end; number++ {
		record := fmt.Appendf(nil, "%06d%s\n", number, bytes.Repeat([]byte("x"), backupTestRecord-7))
		if _, err := writer.Write(record); err != nil && firstErr == nil {
			firstErr = err
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		largest = max(largest, info.Size())
	}
	return largest, firstErr
}

// readBackupTestRecords returns the record numbers in files, in order, and the
// files' total size. A missing file is empty; a torn record is a failure.
func readBackupTestRecords(t *testing.T, files []string) ([]int, int64) {
	t.Helper()
	var numbers []int
	var total int64
	for _, file := range files {
		if info, err := os.Lstat(file); err != nil || !info.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		total += int64(len(data))
		for len(data) > 0 {
			var number int
			if len(data) < backupTestRecord || data[backupTestRecord-1] != '\n' {
				t.Fatalf("%s holds a torn record", file)
			}
			if _, err := fmt.Sscanf(string(data[:6]), "%06d", &number); err != nil {
				t.Fatal(err)
			}
			numbers = append(numbers, number)
			data = data[backupTestRecord:]
		}
	}
	return numbers, total
}

// checkBlockedBackups writes six caps of records with state planted at the
// blocked generations, then requires the caps, the planted entries and the
// newest records to have survived.
func checkBlockedBackups(t *testing.T, state backupState, blocked ...int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "logs", "termp.log")
	victim := t.TempDir()
	if err := os.WriteFile(filepath.Join(victim, "file.txt"), []byte("owner data\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(victim, "folder"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	isBlocked := map[int]bool{}
	before := map[string]string{}
	for _, generation := range blocked {
		slot := fmt.Sprintf("%s.%d", path, generation)
		state.plant(t, slot, victim)
		isBlocked[generation] = true
		before[slot] = snapshotTree(t, slot)
	}
	before[victim] = snapshotTree(t, victim)

	writer, err := newRotatingLogWriter(path, detachedLogMaxBytes, detachedLogRetained)
	if err != nil {
		t.Fatal(err)
	}
	largest, writeErr := writeBackupTestRecords(t, writer, path, 0, backupTestRecords)
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	untouched := true
	for root, want := range before {
		if got := snapshotTree(t, root); got != want {
			untouched = false
			t.Errorf("%s changed:\nbefore %safter  %s", filepath.Base(root), want, got)
		}
	}
	free := detachedLogRetained - len(blocked)
	var files []string
	for generation := detachedLogRetained; generation >= 1; generation-- {
		if !isBlocked[generation] || !untouched {
			files = append(files, fmt.Sprintf("%s.%d", path, generation))
		}
	}
	kept, total := readBackupTestRecords(t, append(files, path))
	t.Logf("largest live log %d, total %d, records kept %d of %d, planted entry and victim untouched %v, first write error: %v",
		largest, total, len(kept), backupTestRecords, untouched, writeErr)
	if writeErr != nil {
		t.Errorf("Write() error = %v", writeErr)
	}
	if largest > detachedLogMaxBytes {
		t.Errorf("live log reached %d bytes, cap is %d", largest, detachedLogMaxBytes)
	}
	if limit := int64(free+1) * detachedLogMaxBytes; total > limit {
		t.Errorf("logs use %d bytes, limit is %d", total, limit)
	}
	want := free*backupTestPerGeneration + 1
	if len(kept) != want {
		t.Errorf("kept %d records, want the newest %d", len(kept), want)
	}
	for i, number := range kept {
		if number != backupTestRecords-len(kept)+i {
			t.Errorf("record %d of the kept ones is number %d: not the newest records in order", i, number)
			break
		}
	}

	// A daemon whose log is at the cap rotates when it starts.
	if err := os.WriteFile(path, make([]byte, detachedLogMaxBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	writer, err = newRotatingLogWriter(path, detachedLogMaxBytes, detachedLogRetained)
	if err != nil {
		t.Fatalf("restart with a full log: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Size() != 0 {
		t.Errorf("full log was not rotated at start: %v, %v", info, err)
	}
}

func checkBlockedBackupStates(t *testing.T, states []backupState) {
	for _, state := range states {
		for _, blocked := range [][]int{{1}, {2}, {3}, {1, 2, 3}} {
			t.Run(fmt.Sprintf("%s at %v", state.name, blocked), func(t *testing.T) {
				checkBlockedBackups(t, state, blocked...)
			})
		}
	}
}

// Issue #881: an entry at a backup path that is not termp's own regular file
// is left alone, and neither the caps nor the newest records depend on it.
func TestLogRotationLeavesForeignBackupEntriesAlone(t *testing.T) {
	checkBlockedBackupStates(t, portableBackupStates())
}

// With nothing in the way every generation is used.
func TestLogRotationOrdinaryFolder(t *testing.T) {
	checkBlockedBackups(t, backupState{})
}

// checkLogHeldInPlace writes four full generations, makes the live log
// impossible to rename for some writes, then writes three more records. The
// caps must hold and every generation must survive as if nothing was held.
func checkLogHeldInPlace(t *testing.T, hold func(t *testing.T, path string) (release func())) {
	for _, held := range []int{1, 400} {
		t.Run(fmt.Sprintf("held for %d writes", held), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "termp.log")
			writer, err := newRotatingLogWriter(path, detachedLogMaxBytes, detachedLogRetained)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			start := 4 * backupTestPerGeneration
			end := start + held + 3
			if _, err := writeBackupTestRecords(t, writer, path, 0, start); err != nil {
				t.Fatal(err)
			}
			release := hold(t, path)
			largest, writeErr := writeBackupTestRecords(t, writer, path, start, start+held)
			release()
			if _, err := writeBackupTestRecords(t, writer, path, start+held, end); err != nil {
				t.Error(err)
			}
			kept, total := readBackupTestRecords(t, []string{path + ".3", path + ".2", path + ".1", path})
			inARow := 0
			for inARow < len(kept) && kept[len(kept)-1-inARow] == end-1-inARow {
				inARow++
			}
			t.Logf("largest live log %d, total %d, newest records in a row %d of %d, first write error: %v", largest, total, inARow, end, writeErr)
			if writeErr != nil {
				t.Errorf("Write() error = %v", writeErr)
			}
			if largest > detachedLogMaxBytes {
				t.Errorf("live log reached %d bytes, cap is %d", largest, detachedLogMaxBytes)
			}
			if want := detachedLogRetained*backupTestPerGeneration + (end-1)%backupTestPerGeneration + 1; inARow != want || len(kept) != want {
				t.Errorf("kept %d records, the newest %d in a row, want %d", len(kept), inARow, want)
			}
		})
	}
}

// The copy that stands in for a rename never writes into something at the slot,
// and leaves nothing behind when it cannot finish.
func TestLogRotationCopyIsExclusiveAndWhole(t *testing.T) {
	dir := t.TempDir()
	path, slot, victim := filepath.Join(dir, "termp.log"), filepath.Join(dir, "termp.log.1"), filepath.Join(dir, "missing")
	if err := os.WriteFile(path, []byte("live\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unreadable, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unreadable.Close()
	if err := copyLogToSlot(unreadable, slot); err == nil {
		t.Error("copy from an unreadable handle succeeded")
	}
	if _, err := os.Lstat(slot); !os.IsNotExist(err) {
		t.Errorf("incomplete copy was left behind: %v", err)
	}

	symlinkOrSkip(t, victim, slot)
	live, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if err := copyLogToSlot(live, slot); err == nil {
		t.Error("copy to a link succeeded")
	}
	if _, err := os.Lstat(victim); !os.IsNotExist(err) {
		t.Errorf("copy went through the link: %v", err)
	}
	if target, err := os.Readlink(slot); err != nil || target != victim {
		t.Errorf("link is now %q, %v", target, err)
	}
}
