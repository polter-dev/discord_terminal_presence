package detector

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeTmux prints one detached pane the way tmux does: it fills in the format
// it was given and, without a UTF-8 locale, replaces a tab by "_". It records
// its arguments, one line for each run.
const fakeTmux = `#!/bin/sh
echo "$*" >> "%[1]s.args"
out="${4%%%%'#{pane_tty}'*}%[2]s${4#*'#{pane_tty}'}"
out="${out%%%%'#{session_attached}'*}0${out#*'#{session_attached}'}"
case "$LC_ALL$LC_CTYPE$LANG" in
*UTF-8*) ;;
*) case "$out" in *"	"*) out="${out%%%%"	"*}_${out#*"	"}" ;; esac ;;
esac
echo "$out"
`

// installFakeTmux writes a tmux whose only pane is on tty and returns its path.
func installFakeTmux(t *testing.T, folder, tty string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell stub")
	}
	path := filepath.Join(folder, "tmux")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(fakeTmux, path, tty)), 0o755); err != nil {
		t.Fatal(err)
	}
	// macOS checks a new executable on its first run, which can take longer than
	// the query's deadline.
	if err := exec.Command(path).Run(); err != nil {
		t.Fatal(err)
	}
	return path
}

func setTmuxFolders(t *testing.T, folders ...string) {
	previous := tmuxFolders
	tmuxFolders = folders
	t.Cleanup(func() { tmuxFolders = previous })
}

// scanDetached asks one new scan of lister about tty.
func scanDetached(lister *GopsutilLister, tty string) (bool, bool) {
	return lister.NewScanProcessEnricher().(*presenceProcessEnricher).tmux.Detached(tty)
}

// requireDetached allows a few scans, because a loaded machine can miss the
// query's deadline.
func requireDetached(t *testing.T, lister *GopsutilLister, tty string) {
	t.Helper()
	for range 5 {
		if detached, matched := scanDetached(lister, tty); detached && matched {
			return
		}
	}
	t.Fatalf("pane %s of a detached session is not reported detached", tty)
}

func TestTmuxQueryDoesNotDependOnLocale(t *testing.T) {
	for _, locale := range []string{"", "en_US.UTF-8"} {
		t.Run("LANG="+locale, func(t *testing.T) {
			folder := t.TempDir()
			path := installFakeTmux(t, folder, "/dev/ttys006")
			t.Setenv("PATH", folder)
			t.Setenv("LC_ALL", "")
			t.Setenv("LC_CTYPE", "")
			t.Setenv("LANG", locale)

			requireDetached(t, NewGopsutilLister(), "/dev/ttys006")

			args, err := os.ReadFile(path + ".args")
			if err != nil {
				t.Fatal(err)
			}
			// list-panes is a command that cannot start a tmux server.
			if !strings.Contains(string(args), "\nlist-panes -a -F ") {
				t.Fatalf("tmux arguments = %q, want list-panes -a -F", args)
			}
		})
	}
}

func TestTmuxQueryFindsTmuxOutsidePATH(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	t.Setenv("PATH", t.TempDir())
	t.Setenv("LANG", "en_US.UTF-8")
	setTmuxFolders(t, first, second)
	lister := NewGopsutilLister()

	if detached, matched := scanDetached(lister, "/dev/ttys006"); detached || matched {
		t.Fatalf("without tmux = (%t, %t), want unknown (false, false)", detached, matched)
	}
	// The same lister finds a tmux that is installed later, and one that moves.
	path := installFakeTmux(t, second, "/dev/ttys006")
	requireDetached(t, lister, "/dev/ttys006")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	installFakeTmux(t, first, "/dev/ttys007")
	requireDetached(t, lister, "/dev/ttys007")
}

func TestTmuxOnPATHIsPreferred(t *testing.T) {
	onPATH, folder := t.TempDir(), t.TempDir()
	installFakeTmux(t, onPATH, "/dev/ttys006")
	other := installFakeTmux(t, folder, "/dev/ttys007")
	t.Setenv("PATH", onPATH)
	t.Setenv("LANG", "en_US.UTF-8")
	setTmuxFolders(t, folder)

	requireDetached(t, NewGopsutilLister(), "/dev/ttys006")
	args, err := os.ReadFile(other + ".args")
	if err != nil {
		t.Fatal(err)
	}
	if runs := strings.Count(string(args), "\n"); runs != 1 {
		t.Fatalf("the tmux outside PATH ran %d times, want only the test's own run", runs)
	}
}
