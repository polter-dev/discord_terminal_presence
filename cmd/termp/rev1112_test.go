//go:build unix

package main

// Throwaway review diagnostic. Never merge.

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The driver text on main.
const mainDriver = `
zmodload zsh/zpty && zpty tab "$1" || exit 1
N=0
while IFS= read -r keys; do
  zpty -r tab out "*@$((N++))@" || exit 1
  zpty -w -n tab "$keys"
done < ~/keys
zpty -r tab out "*@$N@"
`

// revDriver picks the driver and what the shell's startup file adds, by REV1112.
func revDriver(shell string) (driver, extra string) {
	driver = driveTerminal
	if shell != "fish" {
		extra = "ps -o pid=,ppid=,pgid=,comm= -p $$,$PPID > ~/who\n"
	}
	switch os.Getenv("REV1112") {
	case "main":
		driver = mainDriver
	case "nohangup":
		driver = strings.Replace(driver, "zpty -d tab\n", "", 1)
	case "slowexit":
		extra += "trap 'sleep 200' EXIT\n"
	case "nopid":
		extra += "rm -f ~/pid\n"
	case "badpid":
		extra += "echo nonsense > ~/pid\n"
	case "crash":
		driver = strings.Replace(driver, "zpty -r tab out \"*@$N@\" || exit 1", "zpty -r tab out \"*@never@\" || exit 1", 1)
	}
	return driver, extra
}

type rev struct {
	t    *testing.T
	home string
	pid  int
}

func startRev(t *testing.T) *rev {
	r := &rev{t: t}
	t.Cleanup(func() { // runs after every t.TempDir of the test was removed
		var left []string
		_ = filepath.WalkDir(r.home, func(path string, _ fs.DirEntry, err error) error {
			if err == nil && path != r.home {
				left = append(left, filepath.Base(path))
			}
			return nil
		})
		for end := time.Now().Add(5 * time.Second); r.pid > 0 && syscall.Kill(r.pid, 0) == nil && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		t.Logf("REV cleanup left=%q shell_still_there_5s_later=%v", left, r.pid > 0 && syscall.Kill(r.pid, 0) == nil)
	})
	return r
}

func (r *rev) returned(took time.Duration) {
	content, _ := os.ReadFile(filepath.Join(r.home, "pid"))
	r.pid, _ = strconv.Atoi(strings.TrimSpace(string(content)))
	alive := r.pid > 0 && syscall.Kill(r.pid, 0) == nil
	_, err := os.Stat(filepath.Join(r.home, ".bash_history"))
	comm := ""
	if alive {
		out, _ := exec.Command("ps", "-o", "stat=,ppid=,comm=", "-p", strconv.Itoa(r.pid)).Output()
		comm = strings.Join(strings.Fields(string(out)), " ")
	}
	who, _ := os.ReadFile(filepath.Join(r.home, "who"))
	// A second count that does not use ~/pid: every process with this HOME (Linux only).
	var procs []string
	environs, _ := filepath.Glob("/proc/[0-9]*/environ")
	for _, path := range environs {
		environ, _ := os.ReadFile(path)
		if strings.Contains(string(environ), "HOME="+r.home+"\x00") {
			name, _ := os.ReadFile(filepath.Join(filepath.Dir(path), "comm"))
			procs = append(procs, strings.TrimSpace(string(name)))
		}
	}
	r.t.Logf("REV return alive=%v history=%v took=%v ps=%q procs=%q who=%q",
		alive, err == nil, took.Round(time.Millisecond), comm, procs, strings.Join(strings.Fields(string(who)), " "))
}
