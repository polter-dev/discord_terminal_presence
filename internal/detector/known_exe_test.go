package detector

import (
	"context"
	"math/rand"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"testing"
	"time"
)

// ampProcess is Amp as npm installs it, with the executable path of one scan.
func ampProcess(exe string) Process {
	proc := scannedProcess("amp", exe, "amp", "--jetbrains")
	proc.Pid, proc.CreateTime = 5230, time.UnixMilli(1798734852180)
	return proc
}

func TestKnownExecutablesKeep(t *testing.T) {
	const (
		started = "/n/@ampcode/cli/bin/amp"
		retired = "/n/@ampcode/.cli-kGEO4K7y/bin/amp"
		shim    = "/home/me/.shims/launcher"
	)
	with := func(exe string, change func(*Process)) Process {
		proc := ampProcess(exe)
		change(&proc)
		return proc
	}
	for _, tt := range []struct {
		name  string
		scans []Process
		want  string // executable of the last scan
	}{
		{"unchanged", []Process{ampProcess(started), ampProcess(started)}, started},
		{"retired", []Process{ampProcess(started), ampProcess(retired)}, started},
		{"empty", []Process{ampProcess(started), ampProcess("")}, started},
		{"empty for a moment", []Process{ampProcess(started), ampProcess(""), ampProcess(started)}, started},
		{"many scans", []Process{ampProcess(started), ampProcess(retired), ampProcess(retired), ampProcess(""), ampProcess("")}, started},
		{"below a dotted folder", []Process{ampProcess("/h/.apps-12345678/cli/amp"), ampProcess("/h/.apps-12345678/.cli-abcdEFGH/amp")}, "/h/.apps-12345678/cli/amp"},

		{"first seen empty", []Process{ampProcess(""), ampProcess("")}, ""},
		{"first seen retired", []Process{ampProcess(retired), ampProcess("")}, retired},
		{"npm puts the folder back", []Process{ampProcess(retired), ampProcess(started)}, started},
		{"another folder", []Process{ampProcess(started), ampProcess("/n/@ampcode/.cmd-kGEO4K7y/bin/amp")}, "/n/@ampcode/.cmd-kGEO4K7y/bin/amp"},
		{"not npm's name", []Process{ampProcess(started), ampProcess("/n/@ampcode/.cli-old/bin/amp")}, "/n/@ampcode/.cli-old/bin/amp"},

		// A launcher that execs the tool under the same name and arguments, as rustup's do.
		{"launcher", []Process{ampProcess(shim), ampProcess(started)}, started},
		{"launcher, then empty", []Process{ampProcess(shim), ampProcess(started), ampProcess("")}, started},

		// Exec keeps the pid and the creation time.
		{"other name", []Process{ampProcess(started), with("", func(p *Process) { p.Name = "sh" })}, ""},
		{"other argv0", []Process{ampProcess(started), with("", func(p *Process) { p.Argv0 = "sh" })}, ""},
		{"other argument", []Process{ampProcess(started), with("", func(p *Process) { p.Argv = []string{"amp", "x"} })}, ""},
		{"other command line", []Process{ampProcess(started), with("", func(p *Process) { p.Cmdline = "x" })}, ""},
		{"other name, retired", []Process{ampProcess(started), with(retired, func(p *Process) { p.Name = "sh" })}, retired},
		{"and back", []Process{ampProcess(started), with("", func(p *Process) { p.Name = "sh" }), ampProcess("")}, ""},

		{"reused pid", []Process{ampProcess(started), with("", func(p *Process) { p.CreateTime = p.CreateTime.Add(time.Millisecond) })}, ""},
		{"other pid", []Process{ampProcess(started), with("", func(p *Process) { p.Pid++ })}, ""},
		{"unknown creation time", []Process{
			with(started, func(p *Process) { p.CreateTime = time.Time{} }),
			with("", func(p *Process) { p.CreateTime = time.Time{} }),
		}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			known := newKnownExecutables()
			for i, proc := range tt.scans {
				scan := []Process{proc}
				known.keep(scan)
				if i < len(tt.scans)-1 {
					continue
				}
				if scan[0].Exe != tt.want {
					t.Errorf("exe = %q, want %q", scan[0].Exe, tt.want)
				}
				scan[0].Exe = proc.Exe
				if !reflect.DeepEqual(scan[0], proc) {
					t.Errorf("more than the executable changed: %+v, want %+v", scan[0], proc)
				}
			}
		})
	}
}

func TestKnownExecutablesForgetsEndedProcesses(t *testing.T) {
	known := newKnownExecutables()
	pid := int32(1)
	for range 500 {
		scan := make([]Process, 20)
		for i := range scan {
			scan[i] = ampProcess("/bin/amp")
			scan[i].Pid = pid
			pid++
		}
		known.keep(scan)
		if len(known.programs) != len(scan) {
			t.Fatalf("%d programs remembered after pid %d, want the %d that run", len(known.programs), pid, len(scan))
		}
	}
	known.keep(nil)
	if len(known.programs) != 0 {
		t.Errorf("%d programs remembered when none runs", len(known.programs))
	}
}

// TestKnownExecutablesLeavesOtherProcessesAlone: over scans in which no path is
// retired or lost, records pass through as they are, also when pids are reused.
func TestKnownExecutablesLeavesOtherProcessesAlone(t *testing.T) {
	random := rand.New(rand.NewSource(1033))
	pick := func(from ...string) string { return from[random.Intn(len(from))] }
	known := newKnownExecutables()
	records := 0
	var previous []Process
	for range 60 {
		scan := make([]Process, 0, 500)
		for pid := range int32(500) {
			name := pick("amp", "grok", "crush", "fresh", "claude", "node", "sh", "worker")
			proc := scannedProcess(name, pick("/usr/bin/", "/n/@ampcode/cli/bin/", "/h/.cargo/bin/", `C:\apps\`, "/n/.x-12345678/")+name,
				pick(name, "/bin/"+name, "node"), pick("", "daemon", "--flag", "/w/claude"))
			proc.Pid = pid
			if random.Intn(10) > 0 {
				proc.CreateTime = time.UnixMilli(1798734852180 + int64(random.Intn(3)))
			}
			if previous != nil && random.Intn(2) == 0 {
				proc = previous[pid] // still running
			} else if random.Intn(10) == 0 {
				proc.Exe, proc.CreateTime = "", time.UnixMilli(1798734852180+int64(records)) // new, and never had a path
			}
			scan = append(scan, proc)
			records++
		}
		got := slices.Clone(scan)
		known.keep(got)
		if !reflect.DeepEqual(got, scan) {
			t.Fatal("a record changed")
		}
		previous = scan
	}
	if records < 20_000 {
		t.Errorf("only %d records", records)
	}
}

// TestRunFollowsExec: exec keeps the pid and creation time, and the first scan
// after it has to see the new program (#1033).
func TestRunFollowsExec(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable paths are not remembered on Windows (#1033)")
	}
	amp := scannedProcess("amp", "/n/@ampcode/cli/bin/amp", "amp")
	shell := scannedProcess("zsh", "/bin/zsh", "-zsh")
	other := scannedProcess("less", "/usr/bin/less", "less", "notes")
	hidden := scannedProcess("less", "", "less", "notes")
	launcher := scannedProcess("amp", "/home/me/.shims/launcher", "amp")
	lost := scannedProcess("amp", "", "amp")
	for _, tt := range []struct {
		name  string
		scans []Process
		want  []string
	}{
		{"shell execs amp", []Process{shell, shell, amp, lost}, []string{"", "", "amp", "amp"}},
		{"launcher execs amp", []Process{launcher, amp, lost}, []string{"", "amp", "amp"}},
		{"amp execs less", []Process{amp, lost, other}, []string{"amp", "amp", ""}},
		{"amp execs less without a path", []Process{amp, lost, hidden}, []string{"amp", "amp", ""}},
		{"path of another tool", []Process{amp, scannedProcess("amp", "/n/@xai-official/grok/bin/grok-native", "amp")}, []string{"amp", "grok-build"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			snapshots := make([][]Process, len(tt.scans))
			for i, proc := range tt.scans {
				proc.Pid, proc.CreateTime = 5230, time.UnixMilli(1798734852180)
				proc.TTY = TTYInfo{State: TTYResolved, Path: "/dev/pts/1"}
				snapshots[i] = []Process{proc}
			}
			reg := testRegistry(t)
			// Only a reload scans, and it always emits.
			config := Config{ScanInterval: time.Hour, DebounceCycles: 1}
			det, err := New(reg, newChannelLister(snapshots...), config)
			if err != nil {
				t.Fatal(err)
			}
			det.presenceStatePath = filepath.Join(t.TempDir(), "presence.json")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			out := det.RunReadOnly(ctx)
			for i, want := range tt.want {
				if i > 0 {
					if err := det.Reconfigure(ctx, reg, config); err != nil {
						t.Fatal(err)
					}
				}
				if got := <-out; got.Tool.ID != want {
					t.Errorf("scan %d = %q, want %q", i+1, got.Tool.ID, want)
				}
			}
		})
	}
}
