package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polter-dev/discord_terminal_presence/internal/detector"
)

// TestToolStaysAfterNpmDeletesRetiredFolder takes the records from the real lister
// over a fake /proc, whose link has the " (deleted)" marker at the end (#1033).
func TestToolStaysAfterNpmDeletesRetiredFolder(t *testing.T) {
	for _, tt := range []struct{ id, name, exe, retired string }{
		{"amp", "amp", npmMods + "@ampcode/cli/bin/amp", npmMods + "@ampcode/.cli-kGEO4K7y/bin/amp"},
		{"grok-build", "grok", npmMods + "@xai-official/grok/bin/grok-native", npmMods + "@xai-official/.grok-LK21Dv0g/bin/grok-native"},
	} {
		t.Run(tt.id, func(t *testing.T) {
			proc := t.TempDir()
			t.Setenv("HOST_PROC", proc)
			dir := mkdir(t, proc, fmt.Sprint(os.Getpid())) // gopsutil signals the pid to see that it exists
			for file, content := range map[string]string{
				"status":  "Name:\t" + tt.name + "\n",
				"cmdline": tt.name + "\x00",
			} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			world := &fakeDaemonWorld{}
			read := func(link string) {
				t.Helper()
				defer os.Remove(symlink(t, link, filepath.Join(dir, "exe")))
				processes, err := detector.NewGopsutilLister().ListIdentities()
				if err != nil || len(processes) != 1 || processes[0].Name != tt.name {
					t.Fatalf("ListIdentities = %+v, %v; want the fake process", processes, err)
				}
				world.runProgram(processes[0].Name, processes[0].Argv0, processes[0].Exe)
			}
			read(tt.exe)
			startRunLoop(t, world, upgradeConfig, nil)
			eventually(t, "the push to be logged", func() bool { return strings.Contains(world.log(), "presence push") })
			mark := len(world.log())
			for _, link := range []string{tt.retired, tt.retired + " (deleted)"} {
				read(link)
				world.waitScans(t, 10)
			}
			if logged := world.log()[mark:]; strings.Contains(logged, "scan result") || strings.Contains(logged, "presence ") {
				t.Errorf("%s changed on Discord:\n%s", tt.id, logged)
			}
		})
	}
}
