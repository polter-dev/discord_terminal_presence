//go:build windows

package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/shirou/gopsutil/v4/process"
	"golang.org/x/sys/windows"
)

const revTask = `\rev1069\José 李明`

func short(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 150 {
		s = s[:150] + "..."
	}
	return s
}

func exitOf(err error) any {
	if err == nil {
		return 0
	}
	if e, ok := err.(*exec.ExitError); ok {
		return e.ExitCode()
	}
	return err
}

func revCreate(t *testing.T) {
	t.Helper()
	out, err := exec.Command("schtasks", "/Create", "/TN", revTask, "/TR", `C:\Users\José 李明\x.exe`, "/SC", "ONCE", "/ST", "00:00", "/F").CombinedOutput()
	t.Logf("create: exit %v %q", exitOf(err), short(out))
	t.Cleanup(func() { _ = exec.Command("schtasks", "/Delete", "/TN", revTask, "/F").Run() })
}

// A program planted beside the caller or early on PATH: which one runs?
func TestRevPlant(t *testing.T) {
	allowRealCommands(t)
	sys, _ := windows.GetSystemDirectory()
	whoami, err := os.ReadFile(filepath.Join(sys, "whoami.exe"))
	if err != nil {
		t.Fatal(err)
	}
	query := []string{"/Query", "/TN", `\rev1069\missing`, "/XML"}
	forms := []struct {
		name string
		make func() *exec.Cmd
	}{
		{"main plain ", func() *exec.Cmd { return exec.CommandContext(t.Context(), "schtasks", query...) }},
		{"PR wrapper ", func() *exec.Cmd { return serviceCommand(t.Context(), "schtasks", query...) }},
		{"PR no Dir  ", func() *exec.Cmd {
			c := serviceCommand(t.Context(), "schtasks", query...)
			c.Dir = ""
			return c
		}},
	}
	for _, plant := range []string{"schtasks.cmd", "schtasks.exe", "cmd.cmd", "cmd.exe", "chcp.cmd", "chcp.com"} {
		dir := t.TempDir()
		body := []byte("@echo PLANTED " + plant + "\r\n@exit /b 0\r\n")
		if !strings.HasSuffix(plant, ".cmd") {
			body = whoami
		}
		if err := os.WriteFile(filepath.Join(dir, plant), body, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, where := range []string{"working folder", "first on PATH", "COMSPEC", "first on PATH, NoDefaultCurrentDirectoryInExePath"} {
			t.Run(plant+" "+where, func(t *testing.T) {
				switch where {
				case "working folder":
					t.Chdir(dir)
				case "COMSPEC":
					if plant != "cmd.exe" {
						t.Skip()
					}
					t.Setenv("COMSPEC", filepath.Join(dir, plant))
				default:
					t.Setenv("PATH", dir+";"+os.Getenv("PATH"))
					if strings.Contains(where, "NoDefault") {
						t.Setenv("NoDefaultCurrentDirectoryInExePath", "1")
					}
				}
				for _, f := range forms {
					c := f.make()
					out, err := c.CombinedOutput()
					t.Logf("%s program %s exit %v output %q", f.name, c.Path, exitOf(err), short(out))
				}
			})
		}
	}
}

func TestRevExitAndOutput(t *testing.T) {
	allowRealCommands(t)
	revCreate(t)
	show := func(name string, c *exec.Cmd) {
		out, err := c.CombinedOutput()
		t.Logf("%-34s exit %v bytes %d utf8 %t has-name %t start %q", name, exitOf(err), len(out), utf8.Valid(out), strings.Contains(string(out), `José 李明`), short(out)[:min(60, len(short(out)))])
	}
	ctx := t.Context()
	show("plain, present", exec.CommandContext(ctx, "schtasks", "/Query", "/TN", revTask, "/XML"))
	show("wrapper, present", serviceCommand(ctx, "schtasks", "/Query", "/TN", revTask, "/XML"))
	show("plain, missing", exec.CommandContext(ctx, "schtasks", "/Query", "/TN", `\rev1069\no`, "/XML"))
	show("wrapper, missing", serviceCommand(ctx, "schtasks", "/Query", "/TN", `\rev1069\no`, "/XML"))
	show("plain, bad argument", exec.CommandContext(ctx, "schtasks", "/Query", "/NOPE", "/XML"))
	show("wrapper, bad argument", serviceCommand(ctx, "schtasks", "/Query", "/NOPE", "/XML"))
	bad := serviceCommand(ctx, "schtasks", "/Query", "/TN", revTask, "/XML")
	for i, a := range bad.Args {
		if a == "65001" {
			bad.Args[i] = "64999"
		}
	}
	show("wrapper, chcp refuses the page", bad)
	t.Run("chcp not found", func(t *testing.T) {
		t.Setenv("PATHEXT", ".EXE")
		show("wrapper, PATHEXT without .COM", serviceCommand(t.Context(), "schtasks", "/Query", "/TN", revTask, "/XML"))
	})
	t.Run("not in System32", func(t *testing.T) {
		t.Chdir(`\\localhost\c$\Windows`)
		c := serviceCommand(t.Context(), "schtasks", "/Query", "/TN", revTask, "/XML")
		show("wrapper from a network folder", c)
		c = serviceCommand(t.Context(), "schtasks", "/Query", "/TN", revTask, "/XML")
		c.Dir = ""
		show("no Dir from a network folder", c)
	})
}

func handles() uint32 {
	var n uint32
	h := windows.CurrentProcess()
	syscall.NewLazyDLL("kernel32.dll").NewProc("GetProcessHandleCount").Call(uintptr(h), uintptr(unsafe.Pointer(&n)))
	return n
}

func running(names ...string) (found []string) {
	all, _ := process.Processes()
	for _, p := range all {
		n, _ := p.Name()
		for _, want := range names {
			if strings.EqualFold(n, want) {
				found = append(found, n)
			}
		}
	}
	return found
}

func TestRevTimeouts(t *testing.T) {
	allowRealCommands(t)
	revCreate(t)
	time.Sleep(time.Second)
	runtime.GC()
	g, h := runtime.NumGoroutine(), handles()
	t.Logf("before: goroutines %d handles %d left %v", g, h, running("ping.exe", "schtasks.exe"))
	var worst time.Duration
	for i := range 25 {
		ctx, cancel := context.WithTimeout(t.Context(), time.Duration(100+20*i)*time.Millisecond)
		start := time.Now()
		cmd := utf8Command(ctx, "ping", "-n", "60", "127.0.0.1")
		cmd.WaitDelay = 2 * time.Second
		_, _ = cmd.CombinedOutput()
		if over := time.Since(start) - time.Duration(100+20*i)*time.Millisecond; over > worst {
			worst = over
		}
		cancel()
	}
	t.Logf("ping: worst time past the deadline %s, left %v", worst, running("ping.exe"))
	worst = 0
	ended, done := 0, 0
	for i := range 60 {
		limit := time.Duration(2*i) * time.Millisecond
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		start := time.Now()
		_, err := ExecRunner{}.RunContext(ctx, "schtasks", "/Query", "/TN", revTask, "/XML")
		if err != nil {
			ended++
		} else {
			done++
		}
		if over := time.Since(start) - limit; over > worst {
			worst = over
		}
		cancel()
	}
	time.Sleep(3 * time.Second)
	runtime.GC()
	time.Sleep(100 * time.Millisecond)
	t.Logf("schtasks: %d timed out, %d answered, worst time past the deadline %s", ended, done, worst)
	t.Logf("after: goroutines %d handles %d left %v", runtime.NumGoroutine(), handles(), running("ping.exe", "schtasks.exe"))
}

func TestRevQueryTime(t *testing.T) {
	allowRealCommands(t)
	revCreate(t)
	args := []string{"/Query", "/TN", revTask, "/XML"}
	for range 2 {
		for _, f := range []struct {
			name string
			make func() *exec.Cmd
		}{
			{"plain", func() *exec.Cmd { return exec.CommandContext(t.Context(), "schtasks", args...) }},
			{"wrapper", func() *exec.Cmd { return serviceCommand(t.Context(), "schtasks", args...) }},
		} {
			var d []time.Duration
			for range 31 {
				start := time.Now()
				if _, err := f.make().CombinedOutput(); err != nil {
					t.Fatal(err)
				}
				d = append(d, time.Since(start))
			}
			sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
			t.Logf("QUERY %s median %s min %s max %s", f.name, d[15], d[0], d[30])
		}
	}
}
