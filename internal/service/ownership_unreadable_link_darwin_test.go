package service

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// macOS follows a symlink that nobody may read, so launchd runs termp through it although
// filepath.EvalSymlinks fails. Only os.SameFile can then see that it is termp's own (#1040).
func TestDarwinPlistThroughUnreadableLinkStaysOwned(t *testing.T) {
	folder := t.TempDir()
	current, link := filepath.Join(folder, "termp"), filepath.Join(folder, "link")
	if err := os.WriteFile(current, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	umask := syscall.Umask(0o777)
	err := os.Symlink(current, link)
	syscall.Umask(umask)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Readlink(link); err == nil {
		t.Skip("this user can read every symlink")
	}
	path := writeDefinition(t, "darwin", plistWith(`<key>Program</key><string>`+link+`</string>`))
	requireOwned(t, Manager{GOOS: "darwin", Runner: &recordingRunner{}, Executable: current}, path)
}
