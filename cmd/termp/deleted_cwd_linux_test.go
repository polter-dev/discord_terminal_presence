package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/detector"
	"github.com/polter-dev/discord_terminal_presence/internal/presence"
)

// scanCounter is the real lister, with the owner and terminal a fake /proc cannot give.
type scanCounter struct {
	real  *detector.GopsutilLister
	scans atomic.Int64
}

func (l *scanCounter) List() ([]detector.Process, error) { return l.real.List() }

func (l *scanCounter) ListIdentities() ([]detector.Process, error) {
	l.scans.Add(1)
	return l.real.ListIdentities()
}

func (l *scanCounter) Enrich(process detector.Process) detector.Process {
	process = l.real.Enrich(process)
	process.Owned = true
	process.TTY = detector.TTYInfo{State: detector.TTYResolved, Path: "/dev/pts/1"}
	return process
}

type sentActivities chan presence.Activity

func (sentActivities) Login(string) error                      { return nil }
func (sentActivities) Logout() error                           { return nil }
func (c sentActivities) SetActivity(a presence.Activity) error { c <- a; return nil }

// TestDeletedWorkingDirectoryKeepsPresence deletes the working directory of a running
// tool between two scans, and follows it from /proc to the Discord client (#1023).
func TestDeletedWorkingDirectoryKeepsPresence(t *testing.T) {
	home := mkdir(t, physicalTempDir(t), "me") // exists: a deleted home folder was made again
	setHome(t, home)
	proj := home + "/proj"
	for _, tt := range []struct {
		name, cwd string
		privacy   config.Privacy
		want      string
	}{
		{"home", home, config.Privacy{ShowDirectory: true, DirectoryBasenameOnly: true}, "📁 ~"},
		{"in home", proj, config.Privacy{ShowDirectory: true, DirectoryBasenameOnly: true}, "📁 proj"},
		{"in home, two parts", proj, config.Privacy{ShowDirectory: true}, "📁 ~/proj"},
		{"outside home", "/no-such-1023/api", config.Privacy{ShowDirectory: true}, "📁 no-such-1023/api"},
		{"allowed", proj, config.Privacy{ShowDirectory: true, DirectoryAllowlist: []string{proj}}, "📁 ~/proj"},
		{"not allowed", "/no-such-1023/api", config.Privacy{ShowDirectory: true, DirectoryAllowlist: []string{home}}, ""},
		{"directory off", proj, config.Privacy{}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proc := t.TempDir()
			t.Setenv("HOST_PROC", proc)
			dir := mkdir(t, proc, fmt.Sprint(os.Getpid())) // gopsutil signals the pid to see that it exists
			for file, content := range map[string]string{
				"status":  "Name:\tnvim\n",
				"cmdline": "nvim\x00",
				"stat":    "1 (nvim) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 170000000000 0\n",
			} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			link := symlink(t, tt.cwd, filepath.Join(dir, "cwd"))

			cfg := config.Default()
			cfg.DetailsFormat = "{tool}"
			cfg.Privacy = tt.privacy
			current, err := newDetectionRuntime(cfg)
			if err != nil {
				t.Fatal(err)
			}
			current.detectorConfig.ScanInterval = time.Millisecond
			current.detectorConfig.DebounceCycles = 1
			lister := &scanCounter{real: detector.NewGopsutilLister()}
			det, err := detector.New(current.registry, lister, current.detectorConfig)
			if err != nil {
				t.Fatal(err)
			}
			client := make(sentActivities)
			writer, err := presence.NewWriter(client, "", presence.WithMinWriteInterval(0))
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			detections := det.RunReadOnly(ctx)
			activities := make(chan *presence.Activity)
			go writer.RunActivities(context.Background(), activities)
			var sent []presence.Activity
			var logged []string
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer close(activities)
				for detection := range detections {
					activity := buildActivity(cfg, detection, "fallback")
					if activity == nil {
						continue
					}
					logged = append(logged, debugDetectionDirectory(cfg, detection))
					activities <- activity
					sent = append(sent, <-client)
				}
			}()
			waitScans := func(n int64) {
				for target := lister.scans.Load() + n; lister.scans.Load() < target; time.Sleep(time.Millisecond) {
					if ctx.Err() != nil {
						t.Fatal("the detector stopped scanning")
					}
				}
			}
			waitScans(2)
			// Renamed over the old link, so no scan finds it missing.
			if err := os.Rename(symlink(t, tt.cwd+" (deleted)", link+".new"), link); err != nil {
				t.Fatal(err)
			}
			waitScans(3)
			cancel()
			<-done

			var states []string
			for _, activity := range sent {
				states = append(states, activity.State)
			}
			if len(sent) != 1 || states[0] != tt.want {
				t.Errorf("sent %d activities with directories %q, want one with %q", len(sent), states, tt.want)
			}
			if log := strings.Join(logged, " "); strings.Contains(log, "(deleted)") {
				t.Errorf("logged directories %q", log)
			}
		})
	}
}
