package detector

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

// TestScoutSample prints what termp's own lister, matcher and detector loop see of the
// processes that run from SCOUT_PREFIX, each time something changes. Processes that start
// after the file SCOUT_GO exists (the installer) are not followed.
func TestScoutSample(t *testing.T) {
	prefix, goFile, stopFile := os.Getenv("SCOUT_PREFIX"), os.Getenv("SCOUT_GO"), os.Getenv("SCOUT_STOP")
	if prefix == "" {
		t.Skip("scout only")
	}
	reg, err := registry.New()
	if err != nil {
		t.Fatal(err)
	}
	say := func(format string, args ...any) {
		fmt.Printf("%s "+format+"\n", append([]any{time.Now().Format("15:04:05.000")}, args...)...)
	}
	exists := func(path string) bool { _, err := os.Stat(path); return err == nil }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	det, err := New(reg, NewGopsutilLister(), Config{ScanInterval: 500 * time.Millisecond, ActivitySwitching: true})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for d := range det.RunReadOnly(ctx) {
			if d.None {
				say("LOOP emits: none (presence cleared)")
			} else {
				say("LOOP emits: %s started=%s others=%d", d.Tool.ID, d.StartedAt.Format("15:04:05.000"), len(d.Others))
			}
		}
	}()

	lister := NewGopsutilLister()
	tracked := map[int32]string{}
	for deadline := time.Now().Add(6 * time.Minute); time.Now().Before(deadline) && !exists(stopFile); time.Sleep(50 * time.Millisecond) {
		processes, err := lister.ListIdentities()
		if err != nil {
			say("list error: %v", err)
			continue
		}
		installing := exists(goFile)
		seen := map[int32]bool{}
		for _, p := range processes {
			_, known := tracked[p.Pid]
			if !known && (installing || int(p.Pid) == os.Getpid() ||
				!strings.Contains(p.Exe+" "+strings.Join(p.Argv, " "), prefix)) {
				continue
			}
			seen[p.Pid] = true
			tool, _ := reg.MatchProcess(registry.ProcessInfo{Name: p.Name, Exe: p.Exe, Cmdline: p.Cmdline, Argv0: p.Argv0, Argv: p.Argv})
			argv := p.Argv
			if len(argv) > 6 {
				argv = argv[:6]
			}
			row, _ := json.Marshal(map[string]any{"name": p.Name, "argv": argv, "exe": p.Exe, "tool": tool.ID, "created": p.CreateTime.UnixMilli()})
			if line := string(row); tracked[p.Pid] != line {
				tracked[p.Pid] = line
				say("SEES pid=%d %s", p.Pid, line)
			}
		}
		for pid := range tracked {
			if !seen[pid] {
				say("SEES pid=%d gone", pid)
				delete(tracked, pid)
			}
		}
	}
}
