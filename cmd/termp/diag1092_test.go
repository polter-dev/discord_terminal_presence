package main

// Temporary diagnostic for #1092. Throwaway branch only, Linux only (/proc).

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type diag1092 struct {
	t         *testing.T
	home, pid string
	at        time.Time
}

// startDiag1092 must run before the test's first t.TempDir, so its cleanup runs after RemoveAll.
func startDiag1092(t *testing.T) *diag1092 {
	d := &diag1092{t: t}
	t.Cleanup(func() {
		removed := time.Since(d.at)
		left := homeNames(d.home)
		for procState(d.pid) != "" && time.Since(d.at) < 20*time.Second {
			time.Sleep(200 * time.Microsecond)
		}
		if os.Getenv("TERMP_DIAG1092") == "linger" {
			procs := homeProcs(d.home)
			time.Sleep(300 * time.Millisecond)
			t.Logf("DIAG1092 linger procs=%q still=%q", procs, homeProcs(d.home))
		}
		t.Logf("DIAG1092 cleanup left=%q removed_after=%v shell_gone_after=%v late=%q", left, removed, time.Since(d.at), homeNames(d.home))
	})
	return d
}

// returned runs as soon as the driver has exited.
func (d *diag1092) returned() {
	d.at = time.Now()
	pid, _ := os.ReadFile(filepath.Join(d.home, "pid"))
	d.pid = strings.TrimSpace(string(pid))
	state := procState(d.pid)
	if os.Getenv("TERMP_DIAG1092") != "settle" {
		d.t.Logf("DIAG1092 return alive=%v state=%q", state != "" && !strings.HasPrefix(state, "Z"), state)
		return
	}
	before, procs := homeNames(d.home), homeProcs(d.home)
	for len(homeProcs(d.home)) > 0 && time.Since(d.at) < 30*time.Second {
		time.Sleep(time.Millisecond)
	}
	waited := time.Since(d.at)
	var late []string
	for _, name := range homeNames(d.home) {
		if !slices.Contains(before, name) {
			late = append(late, name)
		}
	}
	d.t.Logf("DIAG1092 settle alive=%v state=%q procs=%q gone_after=%v late=%q still=%q",
		state != "" && !strings.HasPrefix(state, "Z"), state, procs, waited, late, homeProcs(d.home))
}

// procState is "state parent-id", or empty when there is no such process.
func procState(pid string) string {
	if pid == "" {
		return ""
	}
	stat, err := os.ReadFile("/proc/" + pid + "/stat")
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(stat[strings.LastIndex(string(stat), ")")+1:]))
	return fields[0] + " " + fields[1]
}

// homeProcs names every process whose HOME is this test's folder.
func homeProcs(home string) (names []string) {
	environs, _ := filepath.Glob("/proc/[0-9]*/environ")
	for _, path := range environs {
		environ, _ := os.ReadFile(path)
		if strings.Contains(string(environ), "HOME="+home+"\x00") {
			name, _ := os.ReadFile(filepath.Join(filepath.Dir(path), "comm"))
			names = append(names, strings.TrimSpace(string(name)))
		}
	}
	return names
}

func homeNames(home string) (names []string) {
	_ = filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && path != home {
			name, _ := filepath.Rel(home, path)
			names = append(names, name)
		}
		return nil
	})
	return names
}
